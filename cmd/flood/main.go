// Flood client for the phase 0 gate: opens many connections that never get
// admitted, while a probe measures what a paying user sees meanwhile.
package main

import (
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip42"
	"github.com/fasthttp/websocket"
)

var (
	url     = flag.String("url", "ws://localhost:7447/", "relay url (also the NIP-42 relay tag)")
	dial    = flag.String("dial", "127.0.0.1:7447", "address to connect to")
	mode    = flag.String("mode", "idle", "idle | badauth | req | serve | probe-only")
	total   = flag.Int("n", 10000, "connections to open")
	conc    = flag.Int("c", 500, "concurrent connections")
	srcIPs  = flag.Int("src", 64, "distinct 127.0.x.y source addresses")
	probeSK = flag.String("probe", "", "hex secret key of an allowed user; probes REQ latency every 200ms")
	keys    = flag.Int("keys", 256, "throwaway keys for badauth")
	authURL = flag.String("authurl", "", "relay tag for AUTH if it differs from -url (behind TLS without a proxy khatru sees ws://)")
)

func dialer(i int) *websocket.Dialer {
	if i >= 0 {
		i %= *srcIPs
	} else {
		i = 250*250 - 1
	}
	src := &net.TCPAddr{IP: net.IPv4(127, 0, byte(1+i/250%250), byte(1+i%250))}
	d := &net.Dialer{LocalAddr: src, Timeout: 10 * time.Second}
	return &websocket.Dialer{
		NetDial:           func(_, _ string) (net.Conn, error) { return d.Dial("tcp", *dial) },
		NetDialTLSContext: nil,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, ServerName: "localhost"},
		HandshakeTimeout:  10 * time.Second,
	}
}

func authEvent(sk nostr.SecretKey, challenge string) nostr.Event {
	evt := nip42.CreateUnsignedAuthEvent(challenge, nostr.GetPublicKey(sk), tag())
	evt.Sign(sk)
	return evt
}

// readChallenge returns the challenge from the relay's first AUTH message.
func tag() string {
	if *authURL != "" {
		return *authURL
	}
	return *url
}

func readChallenge(c *websocket.Conn) (string, error) {
	_, msg, err := c.ReadMessage()
	if err != nil {
		return "", err
	}
	var arr []json.RawMessage
	if json.Unmarshal(msg, &arr) != nil || len(arr) < 2 {
		return "", fmt.Errorf("bad first message %s", msg)
	}
	var ch string
	json.Unmarshal(arr[1], &ch)
	return ch, nil
}

// waitClose returns how long the relay took to close the connection.
func waitClose(c *websocket.Conn, start time.Time) time.Duration {
	c.SetReadDeadline(time.Now().Add(30 * time.Second))
	for {
		if _, _, err := c.ReadMessage(); err != nil {
			return time.Since(start)
		}
	}
}

func main() {
	flag.Parse()
	pool := make([]nostr.SecretKey, *keys)
	for i := range pool {
		pool[i] = nostr.Generate()
	}

	var probeLat []time.Duration
	var probeFail atomic.Int64
	stopProbe := make(chan struct{})
	var probeWG sync.WaitGroup
	if *probeSK != "" {
		sk, err := nostr.SecretKeyFromHex(*probeSK)
		if err != nil {
			panic(err)
		}
		probeWG.Add(1)
		go func() {
			defer probeWG.Done()
			t := time.NewTicker(200 * time.Millisecond)
			for {
				select {
				case <-stopProbe:
					return
				case <-t.C:
				}
				d, err := probe(sk)
				if err != nil {
					probeFail.Add(1)
					continue
				}
				probeLat = append(probeLat, d)
			}
		}()
	}

	var opened, failed, closedByRelay atomic.Int64
	var closeMu sync.Mutex
	var closeTimes []time.Duration
	start := time.Now()
	if *mode != "probe-only" {
		sem := make(chan struct{}, *conc)
		var wg sync.WaitGroup
		for i := 0; i < *total; i++ {
			sem <- struct{}{}
			wg.Add(1)
			go func(i int) {
				defer func() { <-sem; wg.Done() }()
				t0 := time.Now()
				c, _, err := dialer(i).Dial(*url, http.Header{})
				if err != nil {
					failed.Add(1)
					return
				}
				defer c.Close()
				opened.Add(1)
				var ch string
				if *mode != "serve" { // the ungated relay sends no challenge
					if ch, err = readChallenge(c); err != nil {
						failed.Add(1)
						return
					}
				}
				switch *mode {
				case "badauth":
					evt := authEvent(pool[i%len(pool)], ch)
					c.WriteJSON([]any{"AUTH", evt})
				case "serve": // ungated baseline: read the answer, then hang up
					c.WriteJSON([]any{"REQ", "x", nostr.Filter{Kinds: []nostr.Kind{1}, Limit: 100}})
					for {
						_, msg, err := c.ReadMessage()
						if err != nil || (len(msg) > 6 && string(msg[2:6]) == "EOSE") {
							break
						}
					}
					closeMu.Lock()
					closeTimes = append(closeTimes, time.Since(t0))
					closeMu.Unlock()
					return
				case "req":
					c.WriteJSON([]any{"REQ", "x", nostr.Filter{Kinds: []nostr.Kind{1}, Limit: 100}})
				}
				d := waitClose(c, t0)
				closedByRelay.Add(1)
				closeMu.Lock()
				closeTimes = append(closeTimes, d)
				closeMu.Unlock()
			}(i)
		}
		wg.Wait()
	} else {
		time.Sleep(10 * time.Second)
	}
	elapsed := time.Since(start)
	close(stopProbe)
	probeWG.Wait()

	fmt.Printf("mode=%s n=%d c=%d opened=%d failed=%d closed_by_relay=%d elapsed=%.1fs rate=%.0f conn/s\n",
		*mode, *total, *conc, opened.Load(), failed.Load(), closedByRelay.Load(), elapsed.Seconds(),
		float64(opened.Load())/elapsed.Seconds())
	if len(closeTimes) > 0 {
		fmt.Printf("time to relay close: p50=%v p99=%v\n", pct(closeTimes, 50), pct(closeTimes, 99))
	}
	if *probeSK != "" {
		fmt.Printf("probe: ok=%d fail=%d p50=%v p99=%v max=%v\n", len(probeLat), probeFail.Load(),
			pct(probeLat, 50), pct(probeLat, 99), pct(probeLat, 100))
	}
}

// probe: connect, AUTH as an allowed user, REQ 100 kind-1 events, time to EOSE.
func probe(sk nostr.SecretKey) (time.Duration, error) {
	t0 := time.Now()
	d := dialer(-1)
	c, _, err := d.Dial(*url, http.Header{})
	if err != nil {
		return 0, err
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	ch, err := readChallenge(c)
	if err != nil {
		return 0, err
	}
	c.WriteJSON([]any{"AUTH", authEvent(sk, ch)})
	if _, _, err := c.ReadMessage(); err != nil { // OK
		return 0, err
	}
	c.WriteJSON([]any{"REQ", "p", nostr.Filter{Kinds: []nostr.Kind{1}, Limit: 100}})
	n := 0
	for {
		_, msg, err := c.ReadMessage()
		if err != nil {
			return 0, err
		}
		if len(msg) > 6 && string(msg[2:6]) == "EOSE" {
			if n == 0 {
				return 0, fmt.Errorf("no events")
			}
			return time.Since(t0), nil
		}
		n++
	}
}

func pct(d []time.Duration, p int) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	i := len(s) * p / 100
	if i >= len(s) {
		i = len(s) - 1
	}
	return s[i]
}

var _ = os.Stdout
