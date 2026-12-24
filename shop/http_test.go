package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

var testKey = []byte("only-for-tests-only-for-tests-only")

// testServer has asked the database once, as at the start. Later changes need another refresh.
func testServer(t *testing.T, s *Store, maxInFlight int) *Server {
	t.Helper()
	server := NewServer(s, testKey, "", maxInFlight)
	if err := server.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	return server
}

func call(t *testing.T, h http.Handler, buyer, method, path, body string) (int, string) {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if buyer != "" {
		r.Header.Set("Authorization", "Bearer "+signToken(testKey, buyer, time.Now().Add(time.Minute)))
	}
	h.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func TestAPI(t *testing.T) {
	s := testStore(t, time.Minute)
	event := testEvent(t, s, 4)
	server := testServer(t, s, 10)
	h := server.Handler()
	id := newID()
	order := func(quantity int) string { return fmt.Sprintf(`{"event_id":%d,"quantity":%d}`, event, quantity) }
	queue := fmt.Sprintf("/events/%d/queue", event)

	type request struct {
		name, buyer, method, path, body string
		code                            int
		contains                        string
	}
	check := func(requests ...request) {
		t.Helper()
		for _, r := range requests {
			if code, body := call(t, h, r.buyer, r.method, r.path, r.body); code != r.code || !strings.Contains(body, r.contains) {
				t.Errorf("%s: %d %s", r.name, code, body)
			}
		}
	}
	check(
		request{"no token", "", "PUT", "/orders/" + id, order(1), 401, "token"},
		request{"not in the queue", "ann", "PUT", "/orders/" + id, order(1), 403, "join the queue"},
		request{"place without joining", "ann", "GET", queue, "", 403, "join the queue"},
		request{"join", "ann", "PUT", queue, "", 200, `{"rank":null}`},
		request{"too early", "ann", "PUT", "/orders/" + id, order(1), 403, "not your turn"},
		request{"unknown event", "ann", "PUT", "/events/999999999/queue", "", 404, "not found"},
		request{"bad event", "ann", "PUT", "/events/x/queue", "", 400, "number"},
	)
	if err := errors.Join(s.Advance(context.Background()), server.refresh(context.Background())); err != nil {
		t.Fatal(err)
	}
	check(
		request{"place", "ann", "GET", queue, "", 200, `{"rank":1}`},
		request{"list", "", "GET", "/events", "", 200, `"free_seats":4,"seats":4}`},
		request{"state", "", "GET", fmt.Sprintf("/events/%d/state", event), "", 200, `"admitted_through":1,`},
		request{"state of an unknown event", "", "GET", "/events/999999999/state", "", 404, "not found"},
		request{"bad id", "ann", "PUT", "/orders/1", order(1), 400, "UUID"},
		request{"too many", "ann", "PUT", "/orders/" + id, order(7), 400, "quantity"},
		request{"none", "ann", "PUT", "/orders/" + id, order(0), 400, "quantity"},
		request{"unknown field", "ann", "PUT", "/orders/" + id, `{"event_id":1,"quantity":1,"price":0}`, 400, "expected"},
		request{"huge body", "ann", "PUT", "/orders/" + id, strings.Repeat(" ", 2000) + order(1), 400, "expected"},
		request{"not held yet", "ann", "GET", "/orders/" + id, "", 404, "not found"},
		request{"hold", "ann", "PUT", "/orders/" + id, order(3), 200, `"seats":[1,2,3]`},
		request{"hold again", "ann", "PUT", "/orders/" + id, order(3), 200, `"seats":[1,2,3]`},
		request{"other parameters", "ann", "PUT", "/orders/" + id, order(2), 409, "already used"},
		request{"held by others", "ann", "PUT", "/orders/" + newID(), order(2), 409, "other buyers"},
		request{"cancelled by a stranger", "bob", "DELETE", "/orders/" + id, "", 404, "not found"},
		request{"read by a stranger", "bob", "GET", "/orders/" + id, "", 404, "not found"},
		request{"paid by a stranger", "bob", "POST", "/orders/" + id + "/pay", "", 404, "not found"},
		request{"pay", "ann", "POST", "/orders/" + id + "/pay", "", 200, `"paid":true`},
		request{"read", "ann", "GET", "/orders/" + id, "", 200, `"paid":true`},
		request{"cancel a paid order", "ann", "DELETE", "/orders/" + id, "", 409, "already paid"},
		request{"wrong method", "ann", "PATCH", "/orders/" + id, "", 405, ""},
	)
	last := newID()
	if _, err := s.db.Exec(context.Background(), `UPDATE events SET counted_at = now() - interval '1 second' WHERE id = $1`, event); err != nil {
		t.Fatal(err)
	}
	if err := s.Advance(context.Background()); err != nil {
		t.Fatal(err)
	}
	check(
		request{"sold out", "ann", "PUT", "/orders/" + newID(), order(2), 409, "not enough"},
		request{"hold the last seat", "ann", "PUT", "/orders/" + last, order(1), 200, `"seats":[4]`},
		request{"cancel", "ann", "DELETE", "/orders/" + last, "", 200, "true"},
		request{"cancel again", "ann", "DELETE", "/orders/" + last, "", 200, "true"},
		request{"pay after cancelling", "ann", "POST", "/orders/" + last + "/pay", "", 410, "expired"},
		request{"hold again after cancelling", "ann", "PUT", "/orders/" + last, order(1), 410, "expired"},
		request{"the seat is free again", "ann", "PUT", "/orders/" + newID(), order(1), 200, `"seats":[4]`},
	)
}

func TestToken(t *testing.T) {
	good := signToken(testKey, "ann", time.Now().Add(time.Minute))
	for name, test := range map[string]struct {
		header string
		ok     bool
	}{
		"good":          {"Bearer " + good, true},
		"other buyer":   {"Bearer " + strings.Replace(good, "ann", "bob", 1), false},
		"other key":     {"Bearer " + signToken([]byte("another key"), "ann", time.Now().Add(time.Minute)), false},
		"expired":       {"Bearer " + signToken(testKey, "ann", time.Now().Add(-time.Second)), false},
		"no signature":  {"Bearer " + good[:strings.LastIndex(good, ".")+1], false},
		"missing":       {"", false},
		"other scheme":  {"Basic " + good, false},
		"no expiration": {"Bearer ann", false},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", test.header)
		if buyer, ok := buyerFrom(testKey, r); ok != test.ok || ok && buyer != "ann" {
			t.Errorf("%s: %q %v", name, buyer, ok)
		}
	}
}

func TestNetwork(t *testing.T) {
	from := func(remote, header, value string) string {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", value)
		return network(testKey, r, header)
	}
	same := func(name string, want bool, a, b string) {
		if (a == b) != want {
			t.Errorf("%s: %s %s", name, a, b)
		}
	}
	same("one /24", true, from("192.0.2.1:1", "", ""), from("192.0.2.200:9", "", ""))
	same("two /24", false, from("192.0.2.1:1", "", ""), from("198.51.100.1:1", "", ""))
	same("one /48", true, from("[2001:db8:1:1::1]:1", "", ""), from("[2001:db8:1:ff::9]:1", "", ""))
	same("IPv4 written as IPv6", true, from("[::ffff:192.0.2.1]:1", "", ""), from("192.0.2.1:1", "", ""))
	same("header without a trusted proxy", true, from("192.0.2.1:1", "", "203.0.113.1"), from("192.0.2.1:1", "", "198.51.100.1"))
	same("invented first entry", true, from("10.0.0.1:1", "X-Forwarded-For", "203.0.113.1, 192.0.2.1"), from("10.0.0.1:1", "X-Forwarded-For", "192.0.2.1"))
	same("garbage", true, from("10.0.0.1:1", "X-Forwarded-For", "a"), from("10.0.0.1:1", "X-Forwarded-For", "b"))
}

func TestInternalErrorsStayInternal(t *testing.T) {
	s := testStore(t, time.Minute)
	h := testServer(t, s, 10).Handler()
	s.db.Close()
	if code, body := call(t, h, "ann", "GET", "/orders/"+newID(), ""); code != 500 || body != "{\"error\":\"internal error\"}\n" {
		t.Errorf("%d %s", code, body)
	}
}

func TestFullReplicaRefusesQuickly(t *testing.T) {
	server := testServer(t, testStore(t, time.Minute), 1)
	h := server.Handler()
	server.slots <- struct{}{}
	if code, _ := call(t, h, "ann", "GET", "/orders/"+newID(), ""); code != 503 {
		t.Errorf("full replica answered %d", code)
	}
	if code, _ := call(t, h, "", "GET", "/events", ""); code != 200 { // comes from memory
		t.Errorf("list on a full replica: %d", code)
	}
	<-server.slots
	if code, _ := call(t, h, "ann", "GET", "/orders/"+newID(), ""); code != 404 {
		t.Errorf("free replica answered %d", code)
	}
}

// During an outage of the database the list is still shown for a while, and requests that need the
// database ask the client to come back instead of reporting a fault.
func TestDatabaseOutage(t *testing.T) {
	s := testStore(t, time.Minute)
	testEvent(t, s, 1)
	server := testServer(t, s, 10)
	h := server.Handler()
	if code, _ := call(t, h, "", "GET", "/events", ""); code != 200 {
		t.Fatalf("list: %d", code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	w := httptest.NewRecorder()
	_, err := s.Order(ctx, "ann", newID())
	if fail(w, httptest.NewRequest("GET", "/", nil), err); w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Errorf("timeout: %d", w.Code)
	}
	s.db.Close()
	if server.refresh(context.Background()) == nil {
		t.Error("the list was refreshed without a database")
	}
	if code, body := call(t, h, "", "GET", "/events", ""); code != 200 || !strings.Contains(body, t.Name()) {
		t.Errorf("old list: %d %s", code, body)
	}
	server.listTime = time.Now().Add(-time.Minute)
	if code, _ := call(t, h, "", "GET", "/events", ""); code != 503 {
		t.Errorf("list that is too old: %d", code)
	}
}

func TestPage(t *testing.T) {
	h := NewServer(&Store{}, testKey, "", 1).Handler()
	inline := regexp.MustCompile(`<script>|<style|\son\w+=|style=|//[a-z]`)
	for _, path := range []string{"/", "/app.js", "/style.css"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Security-Policy"), "default-src 'none'") {
			t.Errorf("%s: %d %v", path, w.Code, w.Header())
		}
		if path == "/" && inline.MatchString(w.Body.String()) {
			t.Error("the page has something that its own policy blocks")
		}
	}
	if code, _ := call(t, h, "", "GET", "/page.go", ""); code != 404 {
		t.Errorf("unknown file: %d", code)
	}
}

func TestDatabaseRestart(t *testing.T) {
	unreachable, err := pgxpool.New(context.Background(), "postgres://shop@127.0.0.1:1/shop")
	if err != nil {
		t.Fatal(err)
	}
	defer unreachable.Close()
	s := testStore(t, time.Minute)
	_, killed := s.db.Exec(context.Background(), "SELECT pg_terminate_backend(pg_backend_pid())")
	for name, c := range map[string]struct {
		err  error
		code int
	}{
		"unreachable": {unreachable.Ping(context.Background()), 503},
		"killed":      {killed, 503},
		"starting":    {&pgconn.PgError{Code: "57P03"}, 503},
		"a bug":       {&pgconn.PgError{Code: "42601"}, 500},
	} {
		w := httptest.NewRecorder()
		if fail(w, httptest.NewRequest("GET", "/", nil), c.err); w.Code != c.code {
			t.Errorf("%s: %d for %v", name, w.Code, c.err)
		}
	}
}

// A slow database must not delay the answers that come from memory.
func TestListDoesNotWaitForTheDatabase(t *testing.T) {
	s := testStore(t, time.Minute)
	testEvent(t, s, 1)
	server := testServer(t, s, 10)
	tx, err := s.db.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(context.Background(), "LOCK TABLE events IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	go server.refresh(context.Background())
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	if code, _ := call(t, server.Handler(), "", "GET", "/events", ""); code != 200 || time.Since(start) > 200*time.Millisecond {
		t.Errorf("%d after %v", code, time.Since(start))
	}
}

func TestStalledSales(t *testing.T) {
	start := time.Now()
	sale := func(id, through int64, free int) Event {
		return Event{ID: id, SaleStartsAt: start.Add(-time.Hour), DrawAt: start.Add(-time.Hour), LastRank: 100, AdmittedThrough: through, Free: free, Unsold: 50}
	}
	after := func(name string, want float64, change func(minute int) []Event) {
		server := NewServer(&Store{}, testKey, "", 1)
		for minute := range 6 {
			server.report(change(minute), start.Add(time.Duration(minute)*time.Minute))
		}
		if got := testutil.ToFloat64(stalled); got != want {
			t.Errorf("%s: stalled for %.0f s, expected %.0f", name, got, want)
		}
	}
	after("buyers wait for one sale, the free seats are in another", 0, func(int) []Event {
		return []Event{sale(1, 100, 9), sale(2, 10, 0)}
	})
	after("one stands still while another one moves", 300, func(minute int) []Event {
		return []Event{sale(1, 10, 9), sale(2, int64(minute), 9)}
	})
	after("all seats were on hold until two minutes ago", 120, func(minute int) []Event {
		return []Event{sale(1, 10, max(0, minute-3))}
	})
}
