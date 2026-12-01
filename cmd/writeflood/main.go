// Write flood: member keys upload as fast as the relay reads while another
// member writes one note at a time, to see what a member waits for a write
// while somebody copies an archive in.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip42"
	"github.com/fasthttp/websocket"
)

var (
	url     = flag.String("url", "ws://127.0.0.1:7447", "relay url (also the NIP-42 relay tag)")
	floodSK = flag.String("flood", "", "comma-separated hex secret keys of members that flood")
	probeSK = flag.String("probe", "", "hex secret key of the member that writes one note at a time")
	total   = flag.Int("n", 20000, "events per flooding key")
	conns   = flag.Int("conns", 2, "connections per flooding key")
	size    = flag.Int("size", 200, "content bytes per flood event")
	kind    = flag.Int("kind", 1, "kind of the events, the probe's too")
	expire  = flag.Duration("expire", 0, "give every event a NIP-40 expiration this far ahead, so a test on a live relay cleans up after itself (0: none)")
	every   = flag.Duration("every", 100*time.Millisecond, "pause between the probe's notes")
	calm    = flag.Duration("calm", 2*time.Second, "probe alone for this long before the flood")
	hangup  = flag.Bool("hangup", false, "close each flooding connection once everything is sent, without waiting for the OKs, then count what was stored: compare it with the ledger's stored_bytes to see whether all of it is billed")
)

type client struct {
	c  *websocket.Conn
	mu sync.Mutex // writes
}

func connect(sk nostr.SecretKey) *client {
	c, _, err := websocket.DefaultDialer.Dial(*url, nil)
	if err != nil {
		log.Fatalf("dial: %v", err)
	}
	cl := &client{c: c}
	var first []json.RawMessage
	_, msg, err := c.ReadMessage()
	if err != nil || json.Unmarshal(msg, &first) != nil || len(first) < 2 {
		log.Fatalf("no AUTH challenge: %s %v", msg, err)
	}
	var challenge string
	json.Unmarshal(first[1], &challenge)
	auth := nip42.CreateUnsignedAuthEvent(challenge, nostr.GetPublicKey(sk), *url)
	auth.Sign(sk)
	cl.send("AUTH", auth)
	if ok, reason := cl.ok(); !ok {
		log.Fatalf("AUTH refused: %s", reason)
	}
	return cl
}

func (cl *client) send(v ...any) {
	b, _ := json.Marshal(v)
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if err := cl.c.WriteMessage(websocket.TextMessage, b); err != nil {
		log.Fatalf("write: %v", err)
	}
}

// ok reads up to the next OK and returns it.
func (cl *client) ok() (bool, string) {
	_, ok, reason := cl.nextOK()
	return ok, reason
}

func (cl *client) nextOK() (string, bool, string) {
	for {
		_, msg, err := cl.c.ReadMessage()
		if err != nil {
			log.Fatalf("read: %v", err)
		}
		var m []any
		if json.Unmarshal(msg, &m) != nil || len(m) < 4 || m[0] != "OK" {
			continue
		}
		id, _ := m[1].(string)
		ok, _ := m[2].(bool)
		reason, _ := m[3].(string)
		return id, ok, reason
	}
}

// count asks the relay how many events match the filter.
func (cl *client) count(filter map[string]any) int {
	cl.send("COUNT", "n", filter)
	for {
		_, msg, err := cl.c.ReadMessage()
		if err != nil {
			log.Fatalf("read: %v", err)
		}
		var m []json.RawMessage
		var label string
		if json.Unmarshal(msg, &m) != nil || len(m) < 3 || json.Unmarshal(m[0], &label) != nil || label != "COUNT" {
			continue
		}
		var res struct {
			Count int `json:"count"`
		}
		json.Unmarshal(m[2], &res)
		return res.Count
	}
}

func note(sk nostr.SecretKey, i, size int) nostr.Event {
	e := nostr.Event{Kind: nostr.Kind(*kind), CreatedAt: nostr.Now(), Content: fmt.Sprintf("%d %s", i, strings.Repeat("x", size))}
	if *expire > 0 {
		e.Tags = nostr.Tags{{"expiration", fmt.Sprint(time.Now().Add(*expire).Unix())}}
	}
	e.Sign(sk)
	return e
}

func pct(d []time.Duration, p int) time.Duration {
	if len(d) == 0 {
		return 0
	}
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	return d[min(len(d)*p/100, len(d)-1)]
}

func line(name string, d []time.Duration) {
	fmt.Printf("%-22s n=%-6d p50=%-10v p99=%-10v max=%v\n", name, len(d), pct(d, 50).Round(10*time.Microsecond), pct(d, 99).Round(10*time.Microsecond), pct(d, 100).Round(10*time.Microsecond))
}

func main() {
	flag.Parse()
	probe, err := nostr.SecretKeyFromHex(*probeSK)
	if err != nil {
		log.Fatalf("-probe: %v", err)
	}
	var keys []nostr.SecretKey
	for _, s := range strings.Split(*floodSK, ",") {
		sk, err := nostr.SecretKeyFromHex(strings.TrimSpace(s))
		if err != nil {
			log.Fatalf("-flood: %v", err)
		}
		keys = append(keys, sk)
	}

	// sign everything first, so the flood is as fast as the sockets take it
	batches := make([][]nostr.Event, len(keys))
	var wg sync.WaitGroup
	for k, sk := range keys {
		batches[k] = make([]nostr.Event, *total)
		for w := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := w; i < *total; i += 8 {
					batches[k][i] = note(sk, i, *size)
				}
			}()
		}
	}
	wg.Wait()

	var flooding atomic.Bool
	var calmLat, floodLat []time.Duration
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		cl := connect(probe)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(*every):
			}
			e := note(probe, 1_000_000+i, 100)
			during := flooding.Load()
			start := time.Now()
			cl.send("EVENT", e)
			if ok, reason := cl.ok(); !ok {
				log.Fatalf("probe refused: %s", reason)
			}
			d := time.Since(start)
			// a note that began in the calm and ended in the flood counts for neither
			if during {
				floodLat = append(floodLat, d)
			} else if !flooding.Load() {
				calmLat = append(calmLat, d)
			}
		}
	}()
	time.Sleep(*calm)

	var acked, refused atomic.Int64
	var reasons sync.Map
	var latMu sync.Mutex
	var lat []time.Duration
	flooding.Store(true)
	start := time.Now()
	for k, sk := range keys {
		for c := range *conns {
			var mine []nostr.Event
			for i := c; i < len(batches[k]); i += *conns {
				mine = append(mine, batches[k][i])
			}
			cl := connect(sk)
			sent := make([]time.Time, len(mine))
			index := make(map[string]int, len(mine))
			for i, e := range mine {
				index[e.ID.Hex()] = i
			}
			var sentMu sync.Mutex
			wg.Add(2)
			go func() {
				defer wg.Done()
				for i, e := range mine {
					sentMu.Lock()
					sent[i] = time.Now()
					sentMu.Unlock()
					cl.send("EVENT", e)
				}
				if *hangup {
					cl.c.Close()
				}
			}()
			go func() {
				defer wg.Done()
				if *hangup {
					return
				}
				var own []time.Duration
				for range mine {
					id, ok, reason := cl.nextOK()
					sentMu.Lock()
					at := sent[index[id]]
					sentMu.Unlock()
					own = append(own, time.Since(at))
					if ok {
						acked.Add(1)
					} else {
						refused.Add(1)
						reasons.Store(reason, true)
					}
				}
				latMu.Lock()
				lat = append(lat, own...)
				latMu.Unlock()
			}()
		}
	}
	wg.Wait()
	took := time.Since(start)
	close(stop)
	<-done

	if *hangup {
		cl := connect(probe)
		var authors []string
		for _, sk := range keys {
			authors = append(authors, nostr.GetPublicKey(sk).Hex())
		}
		// until the relay has stored what it will: the count stands still
		for last, same := -1, 0; same < 4; time.Sleep(500 * time.Millisecond) {
			n := cl.count(map[string]any{"kinds": []int{*kind}, "authors": authors})
			if n == last {
				same++
			} else {
				last, same = n, 0
			}
		}
		fmt.Printf("hung up after sending %d keys x %d events of %d bytes: %d stored\n", len(keys), *total, 330+len(batches[0][0].Content), cl.count(map[string]any{"kinds": []int{*kind}, "authors": authors}))
		return
	}
	fmt.Printf("flood: %d keys x %d events over %d connections each: %d acked, %d refused in %v = %.0f events/s\n",
		len(keys), *total, *conns, acked.Load(), refused.Load(), took.Round(time.Millisecond), float64(acked.Load()+refused.Load())/took.Seconds())
	reasons.Range(func(k, _ any) bool { fmt.Printf("  refused: %s\n", k); return true })
	line("flood event to OK", lat)
	line("probe, relay calm", calmLat)
	line("probe, during flood", floodLat)
}
