package main

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

var (
	errNotFound   = errors.New("not found")
	errNotOnSale  = errors.New("the sale has not started")
	errSaleClosed = errors.New("the event has started, the sale is closed")
	errSoldOut    = errors.New("not enough seats left")
	errBusy       = errors.New("other buyers are holding the last seats, some may become free again")
	errMismatch   = errors.New("this order id was already used with other parameters")
	errExpired    = errors.New("the hold has expired")
	errPaid       = errors.New("this order is already paid")
)

type Event struct {
	ID           int64     `json:"id"`
	Name         string    `json:"name"`
	PriceCents   int       `json:"price_cents"`
	SaleStartsAt time.Time `json:"sale_starts_at"`
	StartsAt     time.Time `json:"starts_at"`
	Free         int       `json:"free_seats"`
	Seats        int       `json:"seats"`

	DrawAt          time.Time `json:"-"`
	LastRank        int64     `json:"-"`
	AdmittedThrough int64     `json:"-"`
	Early           int64     `json:"-"`
	Unsold          int       `json:"-"`
}

type Order struct {
	ID        string    `json:"id"`
	EventID   int64     `json:"event_id"`
	Seats     []int     `json:"seats"`
	ExpiresAt time.Time `json:"expires_at"`
	Paid      bool      `json:"paid"`
}

type Store struct {
	db   *pgxpool.Pool
	hold time.Duration

	admitPerSecond int
	networkLimit   int
	// Only for the comparison in bots_test.go: a shop without queue and limits.
	unprotected bool
}

// Migrate creates the tables. The lock keeps replicas that start together from colliding.
//
// It must do nothing if the schema is in place. CREATE INDEX IF NOT EXISTS locks the table against writes
// before it looks whether the index exists, so every replica started during a sale would stop the sale.
func (s *Store) Migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(7423001)"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "CREATE TABLE IF NOT EXISTS schema_applied (hash text PRIMARY KEY)"); err != nil {
			return err
		}
		hash := sha256.Sum256([]byte(schema))
		tag, err := tx.Exec(ctx, "INSERT INTO schema_applied VALUES ($1) ON CONFLICT DO NOTHING", hex.EncodeToString(hash[:]))
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		_, err = tx.Exec(ctx, schema)
		return err
	})
}

// CreateEvent also creates the seats. Without a DrawAt the draw takes place at the opening.
func (s *Store) CreateEvent(ctx context.Context, e Event, seats int) (id int64, err error) {
	if e.DrawAt.IsZero() {
		e.DrawAt = e.SaleStartsAt
	}
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO events (name, price_cents, sale_starts_at, starts_at, draw_at, seats, free, unsold)
			VALUES ($1, $2, $3, $4, $5, $6, $6, $6) RETURNING id`, e.Name, e.PriceCents, e.SaleStartsAt, e.StartsAt, e.DrawAt, seats).Scan(&id)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO seats (event_id, number) SELECT $1, generate_series(1, $2)`, id, seats)
		return err
	})
	return id, err
}

// Events lists upcoming events. It reads one small table: every replica asks once a second.
func (s *Store) Events(ctx context.Context) ([]Event, error) {
	rows, err := s.db.Query(ctx, `SELECT id, name, price_cents, sale_starts_at, starts_at, free, seats,
			draw_at, last_rank, admitted_through, early, unsold
		FROM events WHERE starts_at > now() ORDER BY starts_at, id LIMIT 100`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Event])
}

// SKIP LOCKED: buyers do not queue for the same seat, each takes the next one nobody is taking.
const findSeats = `SELECT number FROM seats WHERE event_id = $1 AND NOT sold AND held_until <= now()
	ORDER BY held_until, number LIMIT $2 FOR UPDATE SKIP LOCKED`

// Hold reserves seats for a limited time. The client chooses the order id, so a repeated request,
// for example after a lost answer, returns the same order instead of taking more seats.
func (s *Store) Hold(ctx context.Context, buyer, id string, eventID int64, quantity int) (o Order, err error) {
	// At the end of a sale thousands of buyers wait for the few seats that come back. This one query, without
	// a transaction, answers nearly all of them. The two counters may be a second old, see Advance. Looking
	// for a free seat here instead took up to 47 ms with 200,000 seats, all of them for nothing.
	var started, closed, known bool
	var free, unsold int
	err = s.db.QueryRow(ctx, `SELECT sale_starts_at <= now(), starts_at <= now(), free, unsold,
			EXISTS (SELECT 1 FROM orders WHERE id = $2)
		FROM events WHERE id = $1`, eventID, id).Scan(&started, &closed, &free, &unsold, &known)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return o, errNotFound
	case err != nil:
		return o, err
	case !started:
		return o, errNotOnSale
	case !known && !closed && unsold < quantity:
		return o, errSoldOut
	case !known && !closed && free == 0:
		return o, errBusy
	}
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if !s.unprotected {
			// Locks the buyer's place, so parallel requests of one buyer cannot get around the limits.
			if err := admitted(ctx, tx, eventID, buyer); err != nil {
				return err
			}
		}

		// Two requests with the same id: the second one waits here until the first has finished.
		tag, err := tx.Exec(ctx, `INSERT INTO orders (id, event_id, buyer, quantity, expires_at)
			VALUES ($1, $2, $3, $4, now() + $5) ON CONFLICT (id) DO NOTHING`, id, eventID, buyer, quantity, s.hold)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			var same, expired bool
			if err := tx.QueryRow(ctx, `SELECT event_id = $2 AND buyer = $3 AND quantity = $4, paid_at IS NULL AND expires_at <= now()
				FROM orders WHERE id = $1`, id, eventID, buyer, quantity).Scan(&same, &expired); err != nil {
				return err
			}
			if !same {
				return errMismatch
			}
			if expired { // or cancelled. The seats may still carry this order if nobody has taken them.
				return errExpired
			}
			o, err = getOrder(ctx, tx, buyer, id)
			return err
		}
		if closed {
			return errSaleClosed
		}
		if !s.unprotected {
			if err := withinLimits(ctx, tx, eventID, buyer); err != nil {
				return err
			}
		}

		// ARRAY makes PostgreSQL run the subquery exactly once. With IN it may repeat it and take too many.
		tag, err = tx.Exec(ctx, `UPDATE seats SET order_id = $3, held_until = now() + $4
			WHERE event_id = $1 AND number = ANY(ARRAY(`+findSeats+`))`, eventID, quantity, id, s.hold)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != int64(quantity) {
			return errBusy // seats that others hold may still become free
		}
		o, err = getOrder(ctx, tx, buyer, id)
		return err
	})
	return o, err
}

// Pay turns a hold into a sale, all seats or none. Repeating it is harmless, and only the first time is a sale.
func (s *Store) Pay(ctx context.Context, buyer, id string) (o Order, sale bool, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var quantity int
		var paid bool
		err := tx.QueryRow(ctx, `SELECT quantity, paid_at IS NOT NULL FROM orders WHERE id = $1 AND buyer = $2 FOR UPDATE`, id, buyer).
			Scan(&quantity, &paid)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		sale = !paid
		if sale {
			// After the hold has expired, somebody else may own some of the seats.
			tag, err := tx.Exec(ctx, `UPDATE seats SET sold = true
				WHERE order_id = $1 AND NOT sold AND held_until > clock_timestamp()`, id)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != int64(quantity) {
				return errExpired
			}
			if _, err := tx.Exec(ctx, `UPDATE orders SET paid_at = now() WHERE id = $1`, id); err != nil {
				return err
			}
		}
		o, err = getOrder(ctx, tx, buyer, id)
		return err
	})
	return o, sale && err == nil, err
}

// Cancel gives the seats back at once. Otherwise they would stay blocked until the hold expires.
func (s *Store) Cancel(ctx context.Context, buyer, id string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var paid bool
		err := tx.QueryRow(ctx, `SELECT paid_at IS NOT NULL FROM orders WHERE id = $1 AND buyer = $2 FOR UPDATE`, id, buyer).Scan(&paid)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return errNotFound
		case err != nil:
			return err
		case paid:
			return errPaid
		}
		if _, err := tx.Exec(ctx, `UPDATE seats SET order_id = NULL, held_until = '-infinity' WHERE order_id = $1`, id); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE orders SET expires_at = least(expires_at, now()) WHERE id = $1`, id)
		return err
	})
}

func (s *Store) Order(ctx context.Context, buyer, id string) (Order, error) {
	return getOrder(ctx, s.db, buyer, id)
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func getOrder(ctx context.Context, q querier, buyer, id string) (o Order, err error) {
	err = q.QueryRow(ctx, `SELECT o.id::text, o.event_id, o.expires_at, o.paid_at IS NOT NULL,
			coalesce((SELECT array_agg(s.number ORDER BY s.number) FROM seats s WHERE s.order_id = o.id), '{}')
		FROM orders o WHERE o.id = $1 AND o.buyer = $2`, id, buyer).Scan(&o.ID, &o.EventID, &o.ExpiresAt, &o.Paid, &o.Seats)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, errNotFound
	}
	return o, err
}
