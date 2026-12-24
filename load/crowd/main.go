// Command crowd sends the requests of up to a million buyers.
//
//	crowd join  BUYERS WORKERS           every buyer joins the queue
//	crowd late  FIRST LAST WORKERS       these buyers join the queue
//	crowd rank  BUYERS WORKERS           every buyer asks for the drawn place
//	crowd state SECONDS WORKERS          the shared answer, as fast as possible
//	crowd buy   FIRST LAST WORKERS       the buyers with these places hold 2 seats and pay, without pauses
//	crowd sale  BUYERS                   a whole sale with pauses, see sale.go
//	crowd opening VISITORS_PER_SECOND    the rush when a sale opens, see opening.go
//
// It does not imitate a million open connections or browsers. Except in "opening", all buyers share some
// hundred connections.
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

var (
	base  = os.Getenv("BASE")
	event = os.Getenv("EVENT")
	key   = []byte(os.Getenv("TOKEN_KEY"))
	// Requests to the shared answer go here. It may be a caching proxy.
	sharedBase = cmp(os.Getenv("SHARED_BASE"), base)

	client = http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		MaxIdleConns: 2000, MaxIdleConnsPerHost: 2000, IdleConnTimeout: 30 * time.Second}}
)

func cmp(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func name(i int) string { return fmt.Sprintf("p-%d", i) }

// Four buyers of five have a network of their own, the others share networks with 50 buyers each.
func address(i int) string {
	if i%5 == 0 {
		i = i / 250 * 250
	}
	return fmt.Sprintf("%d.%d.%d.7", 11+i>>16, i>>8&255, i&255)
}

func token(buyer string) string {
	payload := buyer + "." + strconv.FormatInt(time.Now().Add(6*time.Hour).Unix(), 10)
	m := hmac.New(sha256.New, key)
	m.Write([]byte("token:" + payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func orderID(i, n int) string { // unique for buyer and attempt, and different in every run
	h := sha256.Sum256(fmt.Appendf(nil, "%s/%d/%d/%d", event, i, n, started.UnixNano()))
	h[6], h[8] = h[6]&0x0f|0x40, h[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", h[:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

var started = time.Now()

// stats collects the answers of one kind of request.
type stats struct {
	mu     sync.Mutex
	took   []time.Duration
	codes  map[int]int
	errors int // 5xx and lost answers
}

func (s *stats) add(took time.Duration, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.codes == nil {
		s.codes = map[int]int{}
	}
	s.took = append(s.took, took)
	s.codes[code]++
	if code == 0 || code >= 500 {
		s.errors++
	}
}

func (s *stats) print(what string, elapsed time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	slices.Sort(s.took)
	if len(s.took) == 0 {
		return
	}
	at := func(q float64) float64 {
		return float64(s.took[int(q*float64(len(s.took)-1))].Microseconds()) / 1000
	}
	fmt.Printf("%-12s %8d requests %7.0f/s  p50 %6.1f  p95 %6.1f  p99 %6.1f ms  errors %.3f%%  codes %v\n", what, len(s.took),
		float64(len(s.took))/elapsed.Seconds(), at(.5), at(.95), at(.99), 100*float64(s.errors)/float64(len(s.took)), s.codes)
}

// call sends one request. A 5xx or a lost answer has the code that call returns to the caller, who repeats it.
func call(c *http.Client, s *stats, method, url string, buyer int, body string, answer any) int {
	r, err := http.NewRequest(method, url, bytes.NewReader([]byte(body)))
	if err != nil {
		log.Fatal(err)
	}
	if buyer >= 0 {
		r.Header.Set("Authorization", "Bearer "+token(name(buyer)))
		r.Header.Set("X-Forwarded-For", address(buyer))
	}
	start, code := time.Now(), 0
	response, err := c.Do(r)
	if err == nil {
		var data []byte
		data, err = io.ReadAll(response.Body)
		response.Body.Close()
		if err == nil {
			code = response.StatusCode
			if code == 200 && answer != nil {
				if err := json.Unmarshal(data, answer); err != nil {
					code = 0
				}
			}
		}
	}
	s.add(time.Since(start), code)
	return code
}

// insist repeats a request like the web page does.
func insist(c *http.Client, s *stats, method, url string, buyer int, body string, answer any) int {
	pause := 500 * time.Millisecond
	for attempt := 0; ; attempt++ {
		code := call(c, s, method, url, buyer, body, answer)
		if code > 0 && code < 500 || attempt == 5 {
			return code
		}
		time.Sleep(pause)
		pause *= 2
	}
}

// each runs f for the numbers from first to last.
func each(first, last, workers int, f func(int)) {
	var next atomic.Int64
	next.Store(int64(first) - 1)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := int(next.Add(1)); i <= last; i = int(next.Add(1)) {
				f(i)
			}
		})
	}
	wg.Wait()
}

func number(i int) int {
	if i >= len(os.Args) {
		log.Fatal("a number is missing, see the comment in main.go")
	}
	n, err := strconv.Atoi(os.Args[i])
	if err != nil {
		log.Fatal(err)
	}
	return n
}

func queueURL() string { return base + "/events/" + event + "/queue" }
func stateURL() string { return sharedBase + "/events/" + event + "/state" }

func hold(s *stats, buyer int, id string, quantity int) int {
	return insist(&client, s, "PUT", base+"/orders/"+id, buyer, fmt.Sprintf(`{"event_id":%s,"quantity":%d}`, event, quantity), nil)
}

func main() {
	if len(os.Args) < 3 {
		log.Fatal("see the comment in main.go")
	}
	var a, b stats
	switch os.Args[1] {
	case "join":
		each(1, number(2), number(3), func(i int) { insist(&client, &a, "PUT", queueURL(), i, "", nil) })
		a.print("join", time.Since(started))
	case "late":
		each(number(2), number(3), number(4), func(i int) { insist(&client, &a, "PUT", queueURL(), i, "", nil) })
		a.print("late", time.Since(started))
	case "rank":
		each(1, number(2), number(3), func(i int) { insist(&client, &a, "GET", queueURL(), i, "", nil) })
		a.print("rank", time.Since(started))
	case "state":
		end := time.Now().Add(time.Duration(number(2)) * time.Second)
		each(1, number(3), number(3), func(int) {
			for time.Now().Before(end) {
				call(&client, &a, "GET", stateURL(), -1, "", nil)
			}
		})
		a.print("state", time.Since(started))
	case "buy":
		each(number(2), number(3), number(4), func(i int) {
			id := orderID(i, 0)
			if hold(&a, i, id, 2) == 200 {
				insist(&client, &b, "POST", base+"/orders/"+id+"/pay", i, "", nil)
			}
		})
		a.print("hold", time.Since(started))
		b.print("pay", time.Since(started))
	case "sale":
		sale(number(2))
	case "opening":
		opening(float64(number(2)))
	default:
		log.Fatal("unknown command")
	}
}
