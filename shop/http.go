package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var uuid = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

var (
	requestSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "shop_http_request_duration_seconds", Help: "Request duration by route and status code.",
		Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5},
	}, []string{"route", "code"})
	inFlight = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "shop_http_requests_in_flight", Help: "Requests being processed now."})
	shed = promauto.NewCounter(prometheus.CounterOpts{
		Name: "shop_http_requests_shed_total", Help: "Requests refused because the replica was full."})
	sold = promauto.NewCounter(prometheus.CounterOpts{
		Name: "shop_seats_sold_total", Help: "Seats paid for."})
	// The web page never causes the reasons token, limit, wait, not_queued and mismatch: they point to scripts.
	refused = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "shop_refused_total", Help: "Requests refused by a rule of the sale."}, []string{"reason"})
)

type Server struct {
	store         *Store
	key           []byte
	addressHeader string // set by a trusted proxy, for example CF-Connecting-IP

	slots chan struct{} // limits requests that use the database

	lookupsPerSecond int // how fast all buyers together may ask for their drawn place

	mu       sync.Mutex
	list     []Event
	listTime time.Time // of the last success

	moved map[int64]progress // by event, only for report
}

func NewServer(store *Store, key []byte, addressHeader string, maxInFlight int) *Server {
	return &Server{store: store, key: key, addressHeader: addressHeader, lookupsPerSecond: 5000, slots: make(chan struct{}, maxInFlight)}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", page())
	mux.HandleFunc("GET /events", s.route("list", s.events))
	mux.HandleFunc("GET /events/{id}/state", s.route("state", s.state))
	mux.HandleFunc("PUT /events/{id}/queue", s.route("join", s.asBuyer(s.join)))
	mux.HandleFunc("GET /events/{id}/queue", s.route("rank", s.asBuyer(s.rank)))
	mux.HandleFunc("PUT /orders/{id}", s.route("hold", s.asBuyer(s.hold)))
	mux.HandleFunc("GET /orders/{id}", s.route("order", s.asBuyer(s.order)))
	mux.HandleFunc("DELETE /orders/{id}", s.route("cancel", s.asBuyer(s.cancel)))
	mux.HandleFunc("POST /orders/{id}/pay", s.route("pay", s.asBuyer(s.pay)))
	return mux
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) { w.code = code; w.ResponseWriter.WriteHeader(code) }

// route adds metrics and refuses work the replica cannot do in time. A quick 503 is better than a
// queue in which every request, old and new, times out.
func (s *Server) route(name string, h http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		start := time.Now()
		w := &statusWriter{ResponseWriter: rw, code: http.StatusOK}
		inFlight.Inc()
		defer func() {
			inFlight.Dec()
			requestSeconds.WithLabelValues(name, strconv.Itoa(w.code)).Observe(time.Since(start).Seconds())
		}()
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if name == "list" || name == "state" { // from memory, so they work on a full replica
			h(w, r)
			return
		}
		select {
		case s.slots <- struct{}{}:
			defer func() { <-s.slots }()
		default:
			shed.Inc()
			w.Header().Set("Retry-After", "1")
			reply(w, http.StatusServiceUnavailable, map[string]string{"error": "busy, try again"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		h(w, r.WithContext(ctx))
	}
}

func (s *Server) asBuyer(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		buyer, ok := buyerFrom(s.key, r)
		if !ok {
			refused.WithLabelValues("token").Inc()
			reply(w, http.StatusUnauthorized, map[string]string{"error": "a valid buyer token is required"})
			return
		}
		h(w, r, buyer)
	}
}

func reply(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(body)
}

var reasons = map[error]string{errLimit: "limit", errWait: "wait", errNotQueued: "not_queued", errMismatch: "mismatch",
	errNotOnSale: "not_on_sale", errSoldOut: "sold_out", errBusy: "on_hold", errExpired: "expired"}

func fail(w http.ResponseWriter, r *http.Request, err error) {
	if reason, ok := reasons[err]; ok {
		refused.WithLabelValues(reason).Inc()
	}
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, errNotFound):
		code = http.StatusNotFound
	case errors.Is(err, errNotOnSale), errors.Is(err, errSaleClosed), errors.Is(err, errNotQueued),
		errors.Is(err, errWait), errors.Is(err, errLimit):
		code = http.StatusForbidden
	case errors.Is(err, errSoldOut), errors.Is(err, errMismatch), errors.Is(err, errPaid), errors.Is(err, errBusy):
		code = http.StatusConflict
	case errors.Is(err, errExpired):
		code = http.StatusGone
	case errors.Is(err, context.Canceled) && r.Context().Err() != nil:
		w.WriteHeader(499) // the client has gone away, this is only for the metrics
		return
	case errors.Is(err, context.DeadlineExceeded):
		// The database is slower than the demand. The client may repeat every request safely.
		w.Header().Set("Retry-After", "1")
		code, err = http.StatusServiceUnavailable, errors.New("busy, try again")
	case databaseGone(err):
		slog.Error("no database", "route", r.Pattern, "error", err)
		w.Header().Set("Retry-After", "1")
		code, err = http.StatusServiceUnavailable, errors.New("busy, try again")
	default:
		// Details may name tables or hosts: they belong in the log, not in the answer.
		slog.Error("request failed", "method", r.Method, "route", r.Pattern, "error", err)
		err = errors.New("internal error")
	}
	reply(w, code, map[string]string{"error": err.Error()})
}

// databaseGone reports a database that restarts or cannot be reached. All requests are safe to repeat, also
// one whose connection broke in the middle.
func databaseGone(err error) bool {
	var connect *pgconn.ConnectError
	var answer *pgconn.PgError
	var network net.Error
	return errors.As(err, &connect) || errors.As(err, &network) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.As(err, &answer) && strings.HasPrefix(answer.Code, "57P") // shutdown, crash, starting up
}

// refresh reads what everybody reloads before a sale, so one query a second serves all of them. It runs in
// the background: a slow database must not hold up answers from memory, and the metrics must be fresh
// also when nobody visits this replica.
func (s *Server) refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	list, err := s.store.Events(ctx)
	if err != nil {
		return err
	}
	s.report(list, time.Now())
	s.mu.Lock()
	defer s.mu.Unlock()
	s.list, s.listTime = list, time.Now()
	return nil
}

func (s *Server) upcoming() ([]Event, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// An old list does no harm for a moment: whether a seat is free is decided when it is held.
	return s.list, time.Since(s.listTime) <= 30*time.Second
}

// progress is when an event last let somebody in, or had no reason to.
type progress struct {
	through int64
	at      time.Time
}

func (s *Server) report(list []Event, now time.Time) {
	var early, drawn, waiting, free, hold, longest float64
	moved := map[int64]progress{}
	for _, e := range list {
		last, known := s.moved[e.ID]
		open := !e.SaleStartsAt.After(now) && e.LastRank > e.AdmittedThrough && e.Free > 0
		if !known || !open || last.through != e.AdmittedThrough {
			last = progress{e.AdmittedThrough, now}
		}
		moved[e.ID] = last
		longest = max(longest, now.Sub(last.at).Seconds())
		switch behind := float64(e.LastRank - e.AdmittedThrough); {
		case e.DrawAt.After(now):
			early += float64(e.Early)
		case e.SaleStartsAt.After(now):
			drawn += behind
		case e.Unsold > 0:
			waiting += behind
			free += float64(e.Free)
			hold += float64(e.Unsold - e.Free)
		}
	}
	s.moved = moved
	stalled.Set(longest)
	queued.WithLabelValues("early").Set(early)
	queued.WithLabelValues("drawn").Set(drawn)
	queued.WithLabelValues("waiting").Set(waiting)
	seatsLeft.WithLabelValues("free").Set(free)
	seatsLeft.WithLabelValues("hold").Set(hold)
}

// shared sends an answer that is the same for everybody, so that a CDN can give it to a million buyers.
func shared(w http.ResponseWriter, body any) {
	w.Header().Set("Cache-Control", "public, max-age=1")
	reply(w, http.StatusOK, body)
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	list, ok := s.upcoming()
	if !ok {
		reply(w, http.StatusServiceUnavailable, map[string]string{"error": "busy, try again"})
		return
	}
	shared(w, append([]Event{}, list...)) // [] and not null
}

// State tells buyers everything about the sale except the own place, which they compare with AdmittedThrough.
type State struct {
	Now             time.Time `json:"now"` // the clock of a buyer may be wrong
	DrawAt          time.Time `json:"draw_at"`
	SaleStartsAt    time.Time `json:"sale_starts_at"`
	AdmittedThrough int64     `json:"admitted_through"`
	AdmitPerSecond  int       `json:"admit_per_second"`
	Free            int       `json:"free_seats"`
	Unsold          int       `json:"unsold_seats"`
	// After the draw, wait a random part of this time before asking for the place.
	SpreadSeconds float64 `json:"spread_seconds"`
	// While waiting, ask again after a quarter of the expected waiting time, within these limits.
	PollMinSeconds float64 `json:"poll_min_seconds"`
	PollMaxSeconds float64 `json:"poll_max_seconds"`
}

func (s *Server) state(w http.ResponseWriter, r *http.Request) {
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	list, ok := s.upcoming()
	if !ok {
		reply(w, http.StatusServiceUnavailable, map[string]string{"error": "busy, try again"})
		return
	}
	for _, e := range list {
		if e.ID == id {
			// The draw itself takes some seconds with a big crowd. All should know their place at the opening.
			crowd := float64(max(e.Early, e.LastRank))
			spread := min(2+crowd/float64(s.lookupsPerSecond), max(2, 0.7*e.SaleStartsAt.Sub(e.DrawAt).Seconds()))
			shared(w, State{Now: time.Now(), DrawAt: e.DrawAt, SaleStartsAt: e.SaleStartsAt, AdmittedThrough: e.AdmittedThrough,
				AdmitPerSecond: s.store.admitPerSecond, Free: e.Free, Unsold: e.Unsold,
				SpreadSeconds: spread, PollMinSeconds: 2, PollMaxSeconds: 60})
			return
		}
	}
	fail(w, r, errNotFound)
}

func eventID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		reply(w, http.StatusBadRequest, map[string]string{"error": "the event id must be a number"})
		return 0, false
	}
	return id, true
}

func (s *Server) join(w http.ResponseWriter, r *http.Request, buyer string) {
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	if err := s.store.Join(r.Context(), id, buyer, network(s.key, r, s.addressHeader)); err != nil {
		fail(w, r, err)
		return
	}
	s.rank(w, r, buyer)
}

func (s *Server) rank(w http.ResponseWriter, r *http.Request, buyer string) {
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	rank, err := s.store.Rank(r.Context(), id, buyer)
	if err != nil {
		fail(w, r, err)
		return
	}
	reply(w, http.StatusOK, map[string]*int64{"rank": rank})
}

func orderID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !uuid.MatchString(id) {
		reply(w, http.StatusBadRequest, map[string]string{"error": "the order id must be a random lower-case UUID"})
		return "", false
	}
	return id, true
}

func (s *Server) hold(w http.ResponseWriter, r *http.Request, buyer string) {
	id, ok := orderID(w, r)
	if !ok {
		return
	}
	var in struct {
		EventID  int64 `json:"event_id"`
		Quantity int   `json:"quantity"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&in); err != nil || in.EventID < 1 || in.Quantity < 1 || in.Quantity > maxSeatsPerBuyer {
		reply(w, http.StatusBadRequest, map[string]string{"error": "expected event_id and a quantity from 1 to 6"})
		return
	}
	o, err := s.store.Hold(r.Context(), buyer, id, in.EventID, in.Quantity)
	if err != nil {
		fail(w, r, err)
		return
	}
	reply(w, http.StatusOK, o)
}

func (s *Server) order(w http.ResponseWriter, r *http.Request, buyer string) {
	id, ok := orderID(w, r)
	if !ok {
		return
	}
	o, err := s.store.Order(r.Context(), buyer, id)
	if err != nil {
		fail(w, r, err)
		return
	}
	reply(w, http.StatusOK, o)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request, buyer string) {
	id, ok := orderID(w, r)
	if !ok {
		return
	}
	if err := s.store.Cancel(r.Context(), buyer, id); err != nil {
		fail(w, r, err)
		return
	}
	reply(w, http.StatusOK, map[string]bool{"cancelled": true})
}

// pay stands in for the callback of a payment provider: it takes no card data.
func (s *Server) pay(w http.ResponseWriter, r *http.Request, buyer string) {
	id, ok := orderID(w, r)
	if !ok {
		return
	}
	o, sale, err := s.store.Pay(r.Context(), buyer, id)
	if err != nil {
		fail(w, r, err)
		return
	}
	if sale {
		sold.Add(float64(len(o.Seats)))
	}
	reply(w, http.StatusOK, o)
}
