package main

import (
	"fmt"
	"log"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Assumptions about people. They are assumptions: nobody has measured them here.
var (
	noShow     = setting("NO_SHOW", 0.10)     // have closed the page when it is their turn
	giveUp     = setting("GIVE_UP", 0.10)     // hold seats and do not pay
	cancels    = setting("CANCELS", 0.50)     // of these: press "give back", the others just leave
	choosing   = setting("CHOOSE_SECONDS", 5) // median time from "your turn" to the hold
	paying     = setting("PAY_SECONDS", 20)   // median time from the hold to the payment
	uneven     = setting("UNEVEN", 0.5)       // spread of both times: p95 is 2.3 times the median
	perSecond  = setting("LOOKUPS_PER_SECOND", 5000)
	maxSeconds = setting("MAX_SECONDS", 900)
)

func setting(name string, fallback float64) float64 {
	if f, err := strconv.ParseFloat(os.Getenv(name), 64); err == nil {
		return f
	}
	return fallback
}

func pause(median float64) {
	time.Sleep(time.Duration(median * math.Exp(uneven*rand.NormFloat64()) * float64(time.Second)))
}

type state struct {
	Now      time.Time `json:"now"`
	Opens    time.Time `json:"sale_starts_at"`
	Admitted int64     `json:"admitted_through"`
	Free     int       `json:"free_seats"`
	Unsold   int       `json:"unsold_seats"`
}

// sale expects that all buyers have joined and the draw has taken place. Every buyer asks for the place.
// Then those whose turn it is behave like the web page. The requests for the shared answer of all who
// still wait are not sent: one poller a second does what a CDN would do.
func sale(buyers int) {
	var ranks, states, holds, pays, cancelled stats
	places := make([]int32, buyers+1) // by rank
	tick := time.NewTicker(time.Duration(50 / perSecond * float64(time.Second)))
	begin := time.Now()
	var group sync.WaitGroup
	var unknown atomic.Int64
	for first := 1; first <= buyers; first += 50 {
		<-tick.C
		for i := first; i < first+50 && i <= buyers; i++ {
			group.Go(func() {
				var answer struct{ Rank *int64 }
				if insist(&client, &ranks, "GET", queueURL(), i, "", &answer) != 200 || answer.Rank == nil {
					unknown.Add(1)
				} else if *answer.Rank <= int64(buyers) {
					places[*answer.Rank] = int32(i)
				}
			})
		}
	}
	group.Wait()
	ranks.print("rank", time.Since(begin))
	fmt.Printf("%d buyers without a place\n", unknown.Load())

	var now atomic.Pointer[state]
	poll := func() {
		var s state
		if insist(&client, &states, "GET", stateURL(), -1, "", &s) == 200 {
			now.Store(&s)
		}
	}
	poll()
	if now.Load() == nil {
		log.Fatal("no state")
	}
	opens := time.Now().Add(now.Load().Opens.Sub(now.Load().Now))
	fmt.Printf("the sale opens in %.0f s\n", time.Until(opens).Seconds())
	if time.Until(opens) < 0 {
		log.Print("WARNING: the places were not all known before the opening")
	}
	time.Sleep(time.Until(opens))
	go func() {
		for range time.Tick(time.Second) {
			poll()
		}
	}()

	var mu sync.Mutex
	var paid []time.Duration // one for every seat, since the opening
	owners := map[int]int{}  // how often a seat was sold
	var wrong, soldOut atomic.Int64
	buyer := func(i int) {
		if rand.Float64() < noShow {
			return
		}
		time.Sleep(time.Duration(rand.Float64() * 2.4 * float64(time.Second))) // until the page asks again
		pause(choosing)
		quantity := 2
		for try := 0; ; try++ {
			s := now.Load()
			if s.Unsold == 0 {
				soldOut.Add(1)
				return
			}
			quantity = min(quantity, s.Unsold)
			if s.Free > 0 {
				id := orderID(i, try)
				if hold(&holds, i, id, quantity) == 200 {
					if rand.Float64() < giveUp {
						if rand.Float64() < cancels {
							pause(paying)
							insist(&client, &cancelled, "DELETE", base+"/orders/"+id, i, "", nil)
						}
						return
					}
					pause(paying)
					var order struct {
						Seats []int
						Paid  bool
					}
					if insist(&client, &pays, "POST", base+"/orders/"+id+"/pay", i, "", &order) != 200 {
						return // too late
					}
					if !order.Paid || len(order.Seats) != quantity {
						wrong.Add(1)
					}
					at := time.Since(opens)
					mu.Lock()
					for _, seat := range order.Seats {
						paid = append(paid, at)
						owners[seat]++
					}
					mu.Unlock()
					return
				}
			}
			time.Sleep(time.Duration((2 + 2*rand.Float64()) * float64(time.Second)))
		}
	}
	total := now.Load().Unsold
	turn := int64(1)
	for now.Load().Unsold > 0 && time.Since(opens).Seconds() < maxSeconds {
		for ; turn <= min(now.Load().Admitted, int64(buyers)); turn++ {
			if i := places[turn]; i > 0 {
				go buyer(int(i))
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	elapsed := time.Since(opens)
	time.Sleep(2 * time.Second)

	holds.print("hold", elapsed)
	pays.print("pay", elapsed)
	cancelled.print("cancel", elapsed)
	states.print("state", elapsed)
	mu.Lock()
	defer mu.Unlock()
	slices.Sort(paid)
	fmt.Printf("%d of %d seats paid, %d of them twice, %d orders with a wrong number of seats, %d buyers let in, %d of them found no seat\n",
		len(paid), total, len(paid)-len(owners), wrong.Load(), turn-1, soldOut.Load())
	for _, share := range []float64{0.5, 0.9, 0.95, 0.99, 0.999, 1} {
		if n := int(math.Ceil(share * float64(total))); n <= len(paid) {
			fmt.Printf("%5.1f%% of the seats paid after %4.0f s\n", 100*share, paid[n-1].Seconds())
		} else {
			fmt.Printf("%5.1f%% of the seats not reached\n", 100*share)
		}
	}
}
