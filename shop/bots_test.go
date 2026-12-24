package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

type account struct {
	buyer, network string
	bot            bool
}

// crowd returns people, each from an own network, and bots spread over a number of networks.
func crowd(people, bots, botNetworks int) (all []account) {
	for i := range people {
		all = append(all, account{fmt.Sprintf("person-%d", i), fmt.Sprintf("home-%d", i), false})
	}
	for i := range bots {
		all = append(all, account{fmt.Sprintf("bot-%d", i), fmt.Sprintf("farm-%d", i%botNetworks), true})
	}
	return all
}

// each runs f for all accounts, 30 at a time.
func each(all []account, f func(account)) {
	work := make(chan account)
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			for a := range work {
				f(a)
			}
		})
	}
	for _, a := range all {
		work <- a
	}
	close(work)
	wg.Wait()
}

// sale returns the share of seats that went to bots. Bots always act before all people.
func sale(t *testing.T, s *Store, all []account, seats int) float64 {
	t.Helper()
	ctx := context.Background()
	event, err := s.CreateEvent(ctx, Event{Name: t.Name(), SaleStartsAt: time.Now().Add(time.Hour), StartsAt: time.Now().Add(2 * time.Hour)}, seats)
	if err != nil {
		t.Fatal(err)
	}
	var bots, people []account
	for _, a := range all {
		if a.bot {
			bots = append(bots, a)
		} else {
			people = append(people, a)
		}
	}
	if !s.unprotected {
		for _, group := range [][]account{bots, people} {
			each(group, func(a account) {
				if err := s.Join(ctx, event, a.buyer, a.network); err != nil {
					t.Error(err)
				}
			})
		}
	}
	if _, err := s.db.Exec(ctx, `UPDATE events SET draw_at = now(), sale_starts_at = now() WHERE id = $1`, event); err != nil {
		t.Fatal(err)
	}
	buy := func(a account) {
		quantity := 2
		if a.bot {
			quantity = maxSeatsPerBuyer
		}
		id := newID()
		_, err := s.Hold(ctx, a.buyer, id, event, quantity)
		if err == nil {
			_, _, err = s.Pay(ctx, a.buyer, id)
		}
		if err != nil && !errors.Is(err, errSoldOut) && !errors.Is(err, errBusy) && !errors.Is(err, errWait) && !errors.Is(err, errLimit) {
			t.Error(err)
		}
	}
	for free := seats; free > 0; {
		if !s.unprotected {
			// One step of the queue without waiting for the clock.
			if _, err := s.db.Exec(ctx, `UPDATE events SET counted_at = now() - interval '1 second' WHERE id = $1`, event); err != nil {
				t.Fatal(err)
			}
			if err := s.Advance(ctx); err != nil {
				t.Fatal(err)
			}
		}
		before := free
		each(bots, buy)
		each(people, buy)
		if err := s.db.QueryRow(ctx, `SELECT count(*) FROM seats WHERE event_id = $1 AND NOT sold`, event).Scan(&free); err != nil {
			t.Fatal(err)
		}
		if free == before {
			break // the rest cannot be sold in these quantities
		}
	}
	var sold, toBots int
	if err := s.db.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE o.buyer LIKE 'bot-%')
		FROM seats s JOIN orders o ON o.id = s.order_id WHERE s.event_id = $1 AND s.sold`, event).Scan(&sold, &toBots); err != nil {
		t.Fatal(err)
	}
	if sold < seats*9/10 {
		t.Errorf("only %d of %d seats sold", sold, seats)
	}
	if !s.unprotected {
		// The accounts of a farm that are not sent back must be spread evenly, not lucky.
		var average float64
		if err := s.db.QueryRow(ctx, `SELECT coalesce(avg(rank), 0) / $2 FROM queue WHERE event_id = $1 AND buyer LIKE 'bot-%' AND rank <= $2`,
			event, len(people)).Scan(&average); err != nil || average < 0.3 || average > 0.7 {
			t.Errorf("average place of the bots in front: %.2f of the queue, error %v", average, err)
		}
	}
	return float64(toBots) / float64(sold)
}

func TestBots(t *testing.T) {
	const people, bots, seats = 1000, 250, 600
	for _, test := range []struct {
		name        string
		unprotected bool
		networks    int
		min, max    float64
	}{
		{"no protection", true, 2, 0.95, 1},
		{"bots from two networks", false, 2, 0, 0.25},
		// The limit of this protection: with an address and an account each, bots are just more buyers.
		{"bots from 250 home networks", false, 250, 0.25, 0.60},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := testStore(t, time.Minute)
			s.unprotected, s.admitPerSecond = test.unprotected, 60
			share := sale(t, s, crowd(people, bots, test.networks), seats)
			t.Logf("bots are %d%% of the buyers and got %.0f%% of the seats", 100*bots/(people+bots), 100*share)
			if share < test.min || share > test.max {
				t.Errorf("expected %.0f%% to %.0f%%", 100*test.min, 100*test.max)
			}
		})
	}
}

func TestBuyerLimits(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, 30*time.Millisecond)
	event := testEvent(t, s, 100)
	if err := s.Join(ctx, event, "ann", "home"); err != nil {
		t.Fatal(err)
	}
	if err := s.Advance(ctx); err != nil {
		t.Fatal(err)
	}
	// Many small orders at once: together they must stay within the limit.
	var wg sync.WaitGroup
	s.hold = time.Minute
	for range 12 {
		wg.Go(func() {
			if _, err := s.Hold(ctx, "ann", newID(), event, 2); err != nil && !errors.Is(err, errLimit) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	var held int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM seats WHERE event_id = $1 AND order_id IS NOT NULL`, event).Scan(&held); err != nil || held != maxSeatsPerBuyer {
		t.Errorf("one buyer holds %d seats, error %v", held, err)
	}

	// Holding without paying, again and again.
	s.hold = time.Millisecond
	if err := s.Join(ctx, event, "bob", "home"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE events SET counted_at = now() - interval '1 second' WHERE id = $1`, event); err != nil {
		t.Fatal(err)
	}
	if err := s.Advance(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range maxOrdersPerBuyer + 1 {
		_, err := s.Hold(ctx, "bob", newID(), event, 6)
		if want := i == maxOrdersPerBuyer; errors.Is(err, errLimit) != want {
			t.Errorf("hold %d: %v", i+1, err)
		}
		time.Sleep(3 * time.Millisecond)
	}
}

func TestQueueOrder(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, time.Minute)
	s.admitPerSecond = 10
	event, err := s.CreateEvent(ctx, Event{Name: "queue", SaleStartsAt: time.Now().Add(time.Hour), StartsAt: time.Now().Add(2 * time.Hour)}, 50)
	if err != nil {
		t.Fatal(err)
	}
	early := crowd(100, 0, 1)
	for _, a := range early {
		if err := s.Join(ctx, event, a.buyer, a.network); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Advance(ctx); err != nil {
		t.Fatal(err)
	}
	if rank, err := s.Rank(ctx, event, "person-0"); err != nil || rank != nil {
		t.Errorf("place known before the draw: %v %v", rank, err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE events SET draw_at = now(), sale_starts_at = now(), counted_at = now() - interval '1 second' WHERE id = $1`, event); err != nil {
		t.Fatal(err)
	}
	if err := s.Join(ctx, event, "late", "home"); err != nil {
		t.Fatal(err)
	}
	// Several replicas at once let in no more than one.
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := s.Advance(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	var through, sameAsArrival int
	if err := s.db.QueryRow(ctx, `SELECT admitted_through, (SELECT count(*) FROM queue WHERE event_id = $1
		AND rank = substr(buyer, 8)::int + 1 AND buyer <> 'late') FROM events WHERE id = $1`, event).Scan(&through, &sameAsArrival); err != nil {
		t.Fatal(err)
	}
	if through < 10 || through > 11 {
		t.Errorf("%d let in, expected 10", through)
	}
	if sameAsArrival > 10 {
		t.Errorf("%d of 100 kept their order of arrival, the draw is not random", sameAsArrival)
	}
	if rank, err := s.Rank(ctx, event, "late"); err != nil || rank == nil || *rank != 101 {
		t.Errorf("latecomer is not last: %v %v", rank, err)
	}
	// Joining again must not give a second draw.
	if err := s.Join(ctx, event, "late", "elsewhere"); err != nil {
		t.Fatal(err)
	}
	var rank *int64
	if err := s.db.QueryRow(ctx, `SELECT rank FROM queue WHERE event_id = $1 AND buyer = 'late'`, event).Scan(&rank); err != nil || rank == nil || *rank != 101 {
		t.Errorf("rank after joining again: %v %v", rank, err)
	}
}

// The draw may take place before the opening. It fixes the places, but lets nobody in.
func TestDrawBeforeOpening(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, time.Minute)
	now := time.Now()
	event, err := s.CreateEvent(ctx, Event{Name: "draw", DrawAt: now, SaleStartsAt: now.Add(time.Hour), StartsAt: now.Add(2 * time.Hour)}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Join(ctx, event, "ann", "home"); err != nil {
		t.Fatal(err)
	}
	step := func(change string) (through int) {
		t.Helper()
		if _, err := s.db.Exec(ctx, `UPDATE events SET counted_at = now() - interval '1 second'`+change+` WHERE id = $1`, event); err != nil {
			t.Fatal(err)
		}
		if err := s.Advance(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.db.QueryRow(ctx, `SELECT admitted_through FROM events WHERE id = $1`, event).Scan(&through); err != nil {
			t.Fatal(err)
		}
		return through
	}
	if through := step(""); through != 0 {
		t.Errorf("%d let in before the opening", through)
	}
	if rank, err := s.Rank(ctx, event, "ann"); err != nil || rank == nil || *rank != 1 {
		t.Errorf("no place after the draw: %v %v", rank, err)
	}
	if _, err := s.Hold(ctx, "ann", newID(), event, 1); !errors.Is(err, errNotOnSale) {
		t.Errorf("hold before the opening: %v", err)
	}
	for i := range 20 {
		if err := s.Join(ctx, event, fmt.Sprint("late-", i), "home"); err != nil {
			t.Fatal(err)
		}
	}
	// 5 free seats let in no more than 5 buyers, and none while others hold all of them.
	if through := step(", sale_starts_at = now()"); through != 5 {
		t.Errorf("5 free seats let in %d buyers", through)
	}
	id := newID()
	if _, err := s.Hold(ctx, "ann", id, event, 5); err != nil {
		t.Fatal(err)
	}
	if through := step(""); through != 5 {
		t.Errorf("no free seat, but %d let in", through)
	}
	if err := s.Cancel(ctx, "ann", id); err != nil {
		t.Fatal(err)
	}
	if through := step(""); through != 10 {
		t.Errorf("5 seats came back, %d let in instead of 10", through)
	}
}
