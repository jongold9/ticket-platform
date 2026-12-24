package main

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// visitorsPerSecond is the invented opening: some visitors early, many at once when the sale opens, and
// then fewer. t is the time since the opening in seconds.
func visitorsPerSecond(peak, t float64) float64 {
	switch {
	case t < -60:
		return peak / 50
	case t < 0:
		return peak/50 + (peak/4-peak/50)*(t+60)/60
	case t < 60:
		return peak
	case t < 120:
		return peak * (120 - t) / 60
	}
	return 0
}

// newBrowser has one connection of its own, so visitors who come later also reach replicas that start
// later. The connection is closed with a reset, or this machine would run out of ports.
func newBrowser() *http.Client {
	dialer := net.Dialer{Timeout: 10 * time.Second}
	return &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{MaxConnsPerHost: 1,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			c, err := dialer.DialContext(ctx, network, address)
			if err == nil {
				err = c.(*net.TCPConn).SetLinger(0)
			}
			return c, err
		}}}
}

// opening starts visitors from 150 seconds before the opening until 2 minutes after it, however slow the
// shop is. Each one opens the page, joins the queue, and looks at the queue three times. There is no
// CDN here: all requests reach the replicas.
func opening(peak float64) {
	var now state
	var other, first stats
	if insist(&client, &other, "GET", stateURL(), -1, "", &now) != 200 {
		log.Fatal("no state")
	}
	opens := time.Now().Add(now.Opens.Sub(now.Now))
	time.Sleep(time.Until(opens.Add(-150 * time.Second)))
	var visitors, gone, open, most atomic.Int64
	visit := func(i int) {
		if n := open.Add(1); n > most.Load() {
			most.Store(n)
		}
		defer open.Add(-1)
		browser := newBrowser()
		defer browser.CloseIdleConnections()
		visitors.Add(1)
		request := func(method, url string, buyer int) bool {
			s := &other
			if t := time.Since(opens); t >= 0 && t < time.Minute {
				s = &first
			}
			if code := insist(browser, s, method, url, buyer, "", nil); code > 0 && code < 500 {
				return true
			}
			gone.Add(1)
			return false
		}
		for _, path := range []string{"/", "/style.css", "/app.js", "/events"} {
			if !request("GET", base+path, -1) {
				return
			}
		}
		if !request("PUT", queueURL(), i) || !request("GET", queueURL(), i) {
			return
		}
		for range 3 {
			if !request("GET", stateURL(), -1) {
				return
			}
			time.Sleep(time.Duration((2 + 2*rand.Float64()) * float64(time.Second)))
		}
	}
	due, last, id := 0.0, time.Now(), 0
	for t := range time.Tick(10 * time.Millisecond) {
		since := t.Sub(opens).Seconds()
		if since > 120 {
			break
		}
		due += visitorsPerSecond(peak, since) * t.Sub(last).Seconds()
		last = t
		for ; due >= 1; due-- {
			id++
			go visit(id)
		}
	}
	for deadline := time.Now().Add(30 * time.Second); open.Load() > 0 && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
	}
	first.print("first minute", time.Minute)
	other.print("other times", 3*time.Minute+30*time.Second)
	fmt.Printf("%d visitors, %d of them gave up, at most %d at once\n", visitors.Load(), gone.Load(), most.Load())
}
