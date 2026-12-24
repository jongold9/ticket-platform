package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The waiting room makes speed useless and keeps the load even.
//
// Everybody who joins before the draw gets a random place, so a script that is a thousand times faster
// than a person has no advantage. Those who come later queue behind them in order of arrival. The draw can
// take place some minutes before the sale opens: with a million buyers it takes seconds, and they all need
// time to ask for their place. After that they only compare it with one number that is the same for all
// (admitted_through), so waiting costs the database nothing.
//
// More than networkLimit buyers from one network go to the end of the first group. They are not
// refused, because a university or a mobile operator can also look like one network.

const (
	maxSeatsPerBuyer  = 6
	maxOrdersPerBuyer = 5 // expired holds count, or one buyer could block seats forever without paying
)

var (
	errNotQueued = errors.New("join the queue of this event first")
	errWait      = errors.New("it is not your turn yet")
	errLimit     = errors.New("the limit per buyer is reached")
)

var (
	// Every replica reports the same numbers, so use max and not sum.
	queued = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "shop_queue_buyers", Help: "Buyers in the waiting room: before the draw (early), after it (drawn), sale open (waiting)."}, []string{"state"})
	seatsLeft = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "shop_seats", Help: "Seats of open sales that are free or on hold."}, []string{"state"})
	stalled = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "shop_queue_stalled_seconds", Help: "Longest time that a sale has free seats and waiting buyers but lets nobody in."})
	admittedBuyers = promauto.NewCounter(prometheus.CounterOpts{
		Name: "shop_queue_admitted_total", Help: "Buyers let in."})
	crowdedBuyers = promauto.NewCounter(prometheus.CounterOpts{
		Name: "shop_queue_crowded_total", Help: "Buyers sent to the end because their network had too many."})
)

// Join takes a place. Joining again keeps the old one, so nobody can draw twice.
func (s *Store) Join(ctx context.Context, eventID int64, buyer, network string) error {
	tag, err := s.db.Exec(ctx, `INSERT INTO queue (event_id, buyer, network)
		SELECT id, $2, $3 FROM events WHERE id = $1 AND starts_at > now() AND unsold > 0
		ON CONFLICT DO NOTHING`, eventID, buyer, network)
	if err != nil || tag.RowsAffected() == 1 {
		return err
	}
	var known, open bool
	err = s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM queue WHERE event_id = $1 AND buyer = $2),
		EXISTS (SELECT 1 FROM events WHERE id = $1 AND starts_at > now())`, eventID, buyer).Scan(&known, &open)
	switch {
	case err != nil || known:
		return err
	case open:
		return errSoldOut
	}
	return errNotFound
}

// Rank returns the place of a buyer, or nil if it is not drawn yet. It never changes afterwards.
func (s *Store) Rank(ctx context.Context, eventID int64, buyer string) (rank *int64, err error) {
	err = s.db.QueryRow(ctx, `SELECT rank FROM queue WHERE event_id = $1 AND buyer = $2`, eventID, buyer).Scan(&rank)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotQueued
	}
	return rank, err
}

func admitted(ctx context.Context, tx pgx.Tx, eventID int64, buyer string) error {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT coalesce(q.rank <= e.admitted_through, false)
		FROM queue q JOIN events e ON e.id = q.event_id
		WHERE q.event_id = $1 AND q.buyer = $2 FOR UPDATE OF q`, eventID, buyer).Scan(&ok)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return errNotQueued
	case err != nil:
		return err
	case !ok:
		return errWait
	}
	return nil
}

// withinLimits runs after the new order has been added, which is undone if this fails.
//
// The lock waits for a payment that is under way: until it is committed, an order whose hold has just run
// out looks expired, and the buyer would get more seats than allowed. No deadlock: a payment waits only for
// seats, and Hold takes seats after this, when it waits for nothing any more.
func withinLimits(ctx context.Context, tx pgx.Tx, eventID int64, buyer string) error {
	var seats, orders int
	err := tx.QueryRow(ctx, `SELECT coalesce(sum(quantity) FILTER (WHERE paid_at IS NOT NULL OR expires_at > now()), 0), count(*)
		FROM (SELECT * FROM orders WHERE event_id = $1 AND buyer = $2 FOR UPDATE) o`, eventID, buyer).Scan(&seats, &orders)
	if err != nil {
		return err
	}
	if seats > maxSeatsPerBuyer || orders > maxOrdersPerBuyer {
		return errLimit
	}
	return nil
}

// Advance does one step of the queue: places for new arrivals, then the next buyers are let in.
func (s *Store) Advance(ctx context.Context) error {
	return errors.Join(s.draw(ctx), s.admit(ctx))
}

// draw gives places to all who have arrived. It takes seconds for a million buyers, so every event has a
// transaction of its own, and letting buyers into other sales does not wait for it. Every replica calls
// it, and one of them does the work for an event.
func (s *Store) draw(ctx context.Context) error {
	rows, err := s.db.Query(ctx, `SELECT id FROM events WHERE draw_at <= now() AND starts_at > now()
		AND EXISTS (SELECT 1 FROM queue WHERE event_id = id AND rank IS NULL)`)
	if err != nil {
		return err
	}
	due, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	for _, id := range due {
		err = errors.Join(err, s.drawEvent(ctx, id))
	}
	return err
}

func (s *Store) drawEvent(ctx context.Context, id int64) error {
	var crowded int64
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var mine bool
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(7423002, $1::bigint::int)", id).Scan(&mine); err != nil || !mine {
			return err
		}
		// The two calls of random() must stay in separate queries. PostgreSQL merges equal expressions of one
		// query, and then the accounts that a network keeps in front are also the ones with the best places.
		return tx.QueryRow(ctx, `
			WITH arrivals AS (
				SELECT q.buyer, q.joined_at, e.last_rank, q.joined_at >= e.draw_at AS late,
					row_number() OVER (PARTITION BY q.network ORDER BY random()) > $1 AS crowded
				FROM queue q JOIN events e ON e.id = q.event_id
				WHERE q.event_id = $2 AND q.rank IS NULL
			), drawn AS (
				SELECT buyer, last_rank + row_number() OVER (
					ORDER BY late, crowded, CASE WHEN late THEN extract(epoch FROM joined_at) ELSE random() END, buyer) AS rank
				FROM arrivals
			), placed AS (
				UPDATE queue q SET rank = d.rank FROM drawn d
				WHERE q.event_id = $2 AND q.buyer = d.buyer RETURNING q.rank
			), counted AS (
				UPDATE events SET last_rank = greatest(last_rank, (SELECT max(rank) FROM placed)) WHERE id = $2
			)
			SELECT count(*) FROM arrivals WHERE crowded AND NOT late`, s.networkLimit, id).Scan(&crowded)
	})
	if err == nil {
		crowdedBuyers.Add(float64(crowded))
	}
	return err
}

// admit lets the next buyers in. One replica at a time does it, and the rate follows the clock, so it does
// not depend on the number of replicas.
func (s *Store) admit(ctx context.Context) error {
	var let int64
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var mine bool
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(7423002)").Scan(&mine); err != nil || !mine {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE events e SET counted_at = now(),
				early = (SELECT count(*) FROM queue q WHERE q.event_id = e.id AND q.rank IS NULL)
			WHERE sale_starts_at > now() AND counted_at < now() - interval '5 seconds'`); err != nil {
			return err
		}
		// Letting in more buyers than there are free seats would only disappoint them. Seats that come back
		// let in the next ones. An idle second is not saved up: that would let in a crowd later.
		return tx.QueryRow(ctx, `WITH counted AS (
				SELECT e.id, count(s) FILTER (WHERE s.held_until <= now()) AS free, count(s) AS unsold
				FROM events e LEFT JOIN seats s ON s.event_id = e.id AND NOT s.sold
				WHERE e.sale_starts_at <= now() AND e.starts_at > now() AND e.counted_at < now() - interval '0.5 seconds' AND e.unsold > 0
				GROUP BY e.id
			), let AS (
				UPDATE events e SET counted_at = now(), early = 0, free = c.free, unsold = c.unsold,
					admitted_through = least(last_rank, admitted_through
						+ least(c.free, ceil($1 * least(extract(epoch FROM now() - counted_at), 2))::bigint))
				FROM counted c WHERE e.id = c.id
				RETURNING new.admitted_through - old.admitted_through AS buyers)
			SELECT coalesce(sum(buyers), 0)::bigint FROM let`, s.admitPerSecond).Scan(&let)
	})
	if err == nil {
		admittedBuyers.Add(float64(let))
	}
	return err
}

func (s *Store) AdvanceForever(ctx context.Context) {
	go everySecond(ctx, "draw places", s.draw)
	everySecond(ctx, "let buyers in", s.admit)
}

func everySecond(ctx context.Context, what string, f func(context.Context) error) {
	for tick := time.NewTicker(time.Second); ; {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := f(ctx); err != nil && ctx.Err() == nil {
				slog.Error("cannot "+what, "error", err)
			}
		}
	}
}
