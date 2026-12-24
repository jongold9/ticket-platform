package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func newID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// The guarantees come from PostgreSQL, so the tests need a real one: see "make test".
func testStore(t *testing.T, hold time.Duration, plannerOff ...string) *Store {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Fatal("TEST_DATABASE_URL is not set, use: make test")
	}
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	config.MaxConns = 40
	for _, setting := range plannerOff {
		config.ConnConfig.RuntimeParams[setting] = "off"
	}
	db, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	s := &Store{db: db, hold: hold, admitPerSecond: 1000, networkLimit: 20}
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

func testEvent(t *testing.T, s *Store, seats int) int64 {
	t.Helper()
	id, err := s.CreateEvent(context.Background(), Event{Name: t.Name(), PriceCents: 1000,
		SaleStartsAt: time.Now().Add(-time.Hour), StartsAt: time.Now().Add(time.Hour)}, seats)
	if err != nil {
		t.Fatal(err)
	}
	// As if the last step of the queue was a second ago, so that the next one does not have to wait.
	if _, err := s.db.Exec(context.Background(), `UPDATE events SET counted_at = now() - interval '1 second' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	return id
}

// Many buyers, few seats, holds that expire while others buy, and payments that come too late.
func TestNoSeatIsSoldTwice(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, 300*time.Millisecond)
	s.unprotected = true
	const seats, buyers = 200, 150
	event := testEvent(t, s, seats)

	var mu sync.Mutex
	owner := map[int]string{}
	late := 0
	var wg sync.WaitGroup
	for range buyers {
		wg.Go(func() {
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
				quantity := 1 + mrand.IntN(4)
				o, err := s.Hold(ctx, "buyer", newID(), event, quantity)
				if errors.Is(err, errSoldOut) || errors.Is(err, errBusy) {
					var left int
					if err := s.db.QueryRow(ctx, `SELECT count(*) FROM seats WHERE event_id = $1 AND NOT sold`, event).Scan(&left); err != nil {
						t.Error(err)
						return
					}
					if left == 0 {
						return
					}
					time.Sleep(time.Duration(mrand.IntN(20)) * time.Millisecond)
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				// Around the end of the hold, so that payments race with the next buyer.
				time.Sleep(time.Duration(mrand.IntN(400)) * time.Millisecond)
				paid, _, err := s.Pay(ctx, "buyer", o.ID)
				if errors.Is(err, errExpired) {
					mu.Lock()
					late++
					mu.Unlock()
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				if len(paid.Seats) != quantity {
					t.Errorf("paid for %d seats, got %v", quantity, paid.Seats)
				}
				for _, seat := range paid.Seats {
					if other, taken := owner[seat]; taken {
						t.Errorf("seat %d sold to %s and %s", seat, other, o.ID)
					}
					owner[seat] = o.ID
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(owner) != seats {
		t.Errorf("sold %d of %d seats", len(owner), seats)
	}
	if late == 0 {
		t.Error("no payment came too late, so the test did not cover that race")
	}
	t.Logf("%d seats sold, %d payments came too late", len(owner), late)
}

func TestRepeatedRequestTakesSeatsOnce(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, time.Minute)
	s.unprotected = true
	event := testEvent(t, s, 10)
	id := newID()
	var sales atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if o, err := s.Hold(ctx, "buyer", id, event, 2); err != nil || len(o.Seats) != 2 {
				t.Errorf("order %v, error %v", o, err)
			}
			o, sale, err := s.Pay(ctx, "buyer", id)
			if err != nil || !o.Paid {
				t.Errorf("order %v, error %v", o, err)
			}
			if sale {
				sales.Add(1)
			}
		})
	}
	wg.Wait()
	if n := sales.Load(); n != 1 {
		t.Errorf("one order was counted as %d sales", n)
	}
	var used int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM seats WHERE event_id = $1 AND order_id IS NOT NULL`, event).Scan(&used); err != nil || used != 2 {
		t.Errorf("%d seats used, error %v", used, err)
	}
	if _, err := s.Hold(ctx, "buyer", id, event, 3); !errors.Is(err, errMismatch) {
		t.Errorf("same id, other quantity: %v", err)
	}
}

func TestHoldRules(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, time.Minute)
	s.unprotected = true
	event := testEvent(t, s, 3)

	if _, err := s.Hold(ctx, "buyer", newID(), event, 4); !errors.Is(err, errSoldOut) {
		t.Errorf("more seats than exist: %v", err)
	}
	if o, err := s.Hold(ctx, "buyer", newID(), event, 3); err != nil || len(o.Seats) != 3 {
		t.Errorf("a failed order must not keep seats: %v, %v", o, err)
	}
	if _, err := s.Hold(ctx, "buyer", newID(), 1<<40, 1); !errors.Is(err, errNotFound) {
		t.Errorf("unknown event: %v", err)
	}
	if _, _, err := s.Pay(ctx, "buyer", newID()); !errors.Is(err, errNotFound) {
		t.Errorf("unknown order: %v", err)
	}
	for name, test := range map[string]struct {
		sale, start time.Duration
		want        error
	}{
		"too early": {time.Hour, 2 * time.Hour, errNotOnSale},
		"too late":  {-2 * time.Hour, -time.Hour, errSaleClosed},
	} {
		id, err := s.CreateEvent(ctx, Event{Name: name, SaleStartsAt: time.Now().Add(test.sale), StartsAt: time.Now().Add(test.start)}, 1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Hold(ctx, "buyer", newID(), id, 1); !errors.Is(err, test.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// PostgreSQL may run a subquery with LIMIT once per row and then update more rows than asked.
// Whether it does depends on table statistics, so the test forces different plans.
func TestHoldTakesExactlyTheSeatsAskedFor(t *testing.T) {
	joins := []string{"enable_hashjoin", "enable_mergejoin"}
	for name, off := range map[string][]string{
		"default":     nil,
		"nested loop": joins,
		"semi join":   append(joins, "enable_hashagg", "enable_sort", "enable_material", "enable_memoize"),
	} {
		t.Run(name, func(t *testing.T) {
			s := testStore(t, time.Minute, off...)
			s.unprotected = true
			event := testEvent(t, s, 50)
			for range 5 {
				if o, err := s.Hold(context.Background(), "buyer", newID(), event, 2); err != nil || len(o.Seats) != 2 {
					t.Errorf("asked for 2 seats, got %v, error %v", o.Seats, err)
				}
			}
		})
	}
}

func TestExpiredHoldCannotBePaidAndFreesItsSeats(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, 50*time.Millisecond)
	s.unprotected = true
	event := testEvent(t, s, 2)
	first, err := s.Hold(ctx, "buyer", newID(), event, 2)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	if _, _, err := s.Pay(ctx, "buyer", first.ID); !errors.Is(err, errExpired) {
		t.Errorf("late payment: %v", err)
	}
	if o, err := s.Hold(ctx, "buyer", newID(), event, 2); err != nil || len(o.Seats) != 2 {
		t.Errorf("seats did not become free: %v, %v", o, err)
	}
}

// Replicas are started in the middle of a sale. CREATE INDEX IF NOT EXISTS would then wait for the open
// transaction below, and every other sale would wait behind it.
func TestStartingReplicaDoesNotBlockSales(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s := testStore(t, time.Minute)
	event := testEvent(t, s, 2)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `UPDATE seats SET held_until = now() WHERE event_id = $1`, event); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Errorf("a new replica waits for a running sale: %v", err)
	}
}

// When all seats are on hold, the answer must come from the counters and not from a search for a seat.
func TestNoSearchWhileAllSeatsAreOnHold(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, time.Minute)
	s.unprotected = true
	event := testEvent(t, s, 2)
	id := newID()
	if _, err := s.Hold(ctx, "buyer", id, event, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.Advance(ctx); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `LOCK TABLE seats`); err != nil { // nobody can even read them now
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := s.Hold(short, "buyer", newID(), event, 1); !errors.Is(err, errBusy) {
		t.Errorf("the seats were searched: %v", err)
	}
	tx.Rollback(ctx)
	if o, err := s.Hold(ctx, "buyer", id, event, 2); err != nil || len(o.Seats) != 2 {
		t.Errorf("a repeated request must still get its order: %v, %v", o, err)
	}
}

// The search for free seats must not read the seats that others hold. That is slowest exactly when
// thousands of buyers look for the last seats.
func TestSearchSkipsSeatsOnHold(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, time.Minute)
	event := testEvent(t, s, 20000)
	if _, err := s.db.Exec(ctx, `UPDATE seats SET held_until = now() + interval '1 hour' WHERE event_id = $1`, event); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ctx, `VACUUM ANALYZE seats`); err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.Query(ctx, `EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, TIMING OFF) `+findSeats, event, 2)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	var pages int
	for _, line := range plan {
		if _, after, found := strings.Cut(line, "shared hit="); found && pages == 0 {
			fmt.Sscan(after, &pages)
		}
	}
	if pages == 0 || pages > 20 {
		t.Errorf("%d pages read to find nothing:\n%s", pages, strings.Join(plan, "\n"))
	}
}

// The payment has begun in time, is not committed yet, and meanwhile the hold runs out. It must count.
func TestPaymentUnderWayCountsForTheLimit(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, time.Minute)
	event := testEvent(t, s, 20)
	if err := s.Join(ctx, event, "ann", "home"); err != nil {
		t.Fatal(err)
	}
	if err := s.Advance(ctx); err != nil {
		t.Fatal(err)
	}
	first, err := s.Hold(ctx, "ann", newID(), event, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE orders SET expires_at = now() WHERE id = $1`, first.ID); err != nil {
		t.Fatal(err)
	}
	payment, err := s.db.Begin(ctx) // what Pay does, stopped before the commit
	if err != nil {
		t.Fatal(err)
	}
	defer payment.Rollback(ctx)
	for _, step := range []string{`SELECT 1 FROM orders WHERE id = $1 FOR UPDATE`, `UPDATE seats SET sold = true WHERE order_id = $1`,
		`UPDATE orders SET paid_at = now() WHERE id = $1`} {
		if _, err := payment.Exec(ctx, step, first.ID); err != nil {
			t.Fatal(err)
		}
	}
	second := make(chan error)
	go func() {
		_, err := s.Hold(ctx, "ann", newID(), event, 6)
		second <- err
	}()
	time.Sleep(300 * time.Millisecond)
	if err := payment.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-second; !errors.Is(err, errLimit) {
		t.Errorf("6 more seats after 2 paid ones: %v", err)
	}
}

// Holds, payments and cancellations of the same few buyers at once, with holds that run out all the time.
// PostgreSQL would report a deadlock as an error.
func TestOneBuyerInManyRequests(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, 20*time.Millisecond)
	event := testEvent(t, s, 30)
	buyers := []string{"a", "b", "c", "d"}
	for _, buyer := range buyers {
		if err := s.Join(ctx, event, buyer, buyer); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Advance(ctx); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, buyer := range buyers {
		for range 8 {
			wg.Go(func() {
				for range 10 {
					id := newID()
					var group sync.WaitGroup
					for _, f := range []func() error{
						func() error { _, err := s.Hold(ctx, buyer, id, event, 2); return err },
						func() error { _, err := s.Hold(ctx, buyer, id, event, 2); return err },
						func() error { _, _, err := s.Pay(ctx, buyer, id); return err },
						func() error { return s.Cancel(ctx, buyer, id) },
					} {
						group.Go(func() {
							var failure *pgconn.PgError
							if err := f(); errors.As(err, &failure) {
								t.Error(err)
							}
						})
						time.Sleep(time.Duration(mrand.IntN(8)) * time.Millisecond)
					}
					group.Wait()
				}
			})
		}
	}
	wg.Wait()
	var most int
	if err := s.db.QueryRow(ctx, `SELECT coalesce(max(n), 0) FROM (SELECT sum(quantity) AS n FROM orders
		WHERE event_id = $1 AND paid_at IS NOT NULL GROUP BY buyer) o`, event).Scan(&most); err != nil || most > maxSeatsPerBuyer {
		t.Errorf("a buyer has %d seats, error %v", most, err)
	}
}

func TestRepeatedHoldAfterItHasExpired(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, 50*time.Millisecond)
	s.unprotected = true
	event := testEvent(t, s, 5)
	first, err := s.Hold(ctx, "ann", newID(), event, 2)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // nobody has taken the seats
	if o, err := s.Hold(ctx, "ann", first.ID, event, 2); !errors.Is(err, errExpired) {
		t.Errorf("got %+v, %v", o, err)
	}
}

// The draw of a big sale takes seconds. Other sales must go on meanwhile.
func TestDrawDoesNotStopOtherSales(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	s := testStore(t, time.Minute)
	slow, open := testEvent(t, s, 5), testEvent(t, s, 5)
	if err := s.Join(ctx, open, "ann", "home"); err != nil {
		t.Fatal(err)
	}
	if err := s.draw(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Join(ctx, slow, "bob", "home"); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin(ctx) // the draw of the first event cannot finish
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `SELECT 1 FROM queue WHERE event_id = $1 FOR UPDATE`, slow); err != nil {
		t.Fatal(err)
	}
	go s.AdvanceForever(ctx)
	for deadline := time.Now().Add(6 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var through int
		if err := s.db.QueryRow(ctx, `SELECT admitted_through FROM events WHERE id = $1`, open).Scan(&through); err != nil {
			t.Fatal(err)
		}
		if through == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("nobody was let in while another sale had its draw")
		}
	}
}
