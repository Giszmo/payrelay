// usage measures what active nostr users store and pull, to calibrate
// prices: it samples authors who posted a note in the last day on a public
// relay, sums the bytes of everything they authored there (all time and the
// last 30 days), and estimates their 30-day inflow as the bytes their
// follows published plus the bytes that mention them.
//
// Output is one TSV line per sampled author, then percentiles.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/gate"
)

type stats struct {
	events, bytes     int64 // all time
	events30, bytes30 int64 // last 30 days
	truncated         bool
}

func main() {
	url := flag.String("relay", "wss://nos.lol", "relay to measure what authors store on")
	inURL := flag.String("inflow-relay", "", "relay to measure follows' output and mentions on (default -relay); an aggregator sees more")
	members := flag.Bool("members", false, "sample authors whose relay list (kind 10002) on -relay names -relay itself, i.e. its users, instead of recent note authors")
	n := flag.Int("n", 150, "authors to sample")
	perUser := flag.Int("follows", 8, "follows sampled per author for the inflow estimate")
	maxEvents := flag.Int("max-events", 50_000, "stop paging an author after this many events")
	conc := flag.Int("c", 4, "concurrent queries")
	public := flag.Bool("public-kinds", false, "ask for a list of public kinds only, for relays that refuse author queries that could include DMs (nostr.wine)")
	flag.Parse()
	var kinds []nostr.Kind
	if *public {
		for _, k := range []int{0, 1, 3, 5, 6, 7, 16, 20, 21, 22, 1063, 1068, 1111, 1984, 9734, 9735, 9802,
			10000, 10001, 10002, 10003, 10006, 10007, 10015, 10030, 10050, 10063,
			30000, 30001, 30002, 30003, 30008, 30009, 30015, 30023, 30024, 30030, 30078, 30311, 31922, 31923, 31989, 31990, 34550, 39089} {
			kinds = append(kinds, nostr.Kind(k))
		}
	}

	ctx := context.Background()
	store, err := nostr.RelayConnect(ctx, *url, nostr.RelayOptions{AssumeValid: true})
	if err != nil {
		log.Fatal(err)
	}
	in := store
	if *inURL != "" {
		if in, err = nostr.RelayConnect(ctx, *inURL, nostr.RelayOptions{AssumeValid: true}); err != nil {
			log.Fatal(err)
		}
	}
	now := nostr.Now()
	month := now - 30*86400

	// paged runs f until the relay has nothing older, newest first.
	paged := func(r *nostr.Relay, f nostr.Filter, max int, each func(nostr.Event)) bool {
		seen := map[nostr.ID]bool{}
		f.Limit = 500
		total := 0
		for {
			got, fresh := 0, 0
			oldest := nostr.Timestamp(0)
			qctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			sub, err := r.Subscribe(qctx, f, nostr.SubscriptionOptions{})
			if err != nil {
				cancel()
				return false
			}
		loop:
			for {
				select {
				case e := <-sub.Events:
					got++
					if oldest == 0 || e.CreatedAt < oldest {
						oldest = e.CreatedAt
					}
					if !seen[e.ID] {
						seen[e.ID] = true
						fresh++
						total++
						each(e)
					}
				case <-sub.EndOfStoredEvents:
					break loop
				case <-sub.ClosedReason:
					break loop
				case <-qctx.Done():
					break loop
				}
			}
			sub.Unsub()
			cancel()
			if got == 0 || fresh == 0 {
				return false
			}
			if total >= max {
				return true
			}
			f.Until = oldest // inclusive: the seen set drops the overlap
		}
	}

	// sample authors of recent notes
	authors := map[nostr.PubKey]bool{}
	if *members {
		u := strings.TrimSuffix(*url, "/")
		paged(store, nostr.Filter{Kinds: []nostr.Kind{10002}, Tags: nostr.TagMap{"r": {u, u + "/"}}}, 100_000, func(e nostr.Event) { authors[e.PubKey] = true })
	} else {
		paged(store, nostr.Filter{Kinds: []nostr.Kind{1}, Since: now - 86400}, 20_000, func(e nostr.Event) { authors[e.PubKey] = true })
	}
	pool := slices.Collect(func(yield func(nostr.PubKey) bool) {
		for a := range authors {
			if !yield(a) {
				return
			}
		}
	})
	rand.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	sample := pool[:min(*n, len(pool))]
	log.Printf("%d authors, sampling %d", len(pool), len(sample))

	var mu sync.Mutex
	own := map[nostr.PubKey]stats{}
	follows := map[nostr.PubKey][]nostr.PubKey{}
	mentions := map[nostr.PubKey]int64{}
	sem := make(chan struct{}, *conc)
	var wg sync.WaitGroup
	for _, a := range sample {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			var s stats
			var fl nostr.Event
			s.truncated = paged(store, nostr.Filter{Authors: []nostr.PubKey{a}, Kinds: kinds}, *maxEvents, func(e nostr.Event) {
				sz := int64(gate.EventSize(e))
				s.events++
				s.bytes += sz
				if e.CreatedAt >= month {
					s.events30++
					s.bytes30 += sz
				}
				if e.Kind == 3 && e.CreatedAt > fl.CreatedAt {
					fl = e
				}
			})
			var ment int64
			paged(in, nostr.Filter{Tags: nostr.TagMap{"p": {a.Hex()}}, Since: month}, 20_000, func(e nostr.Event) { ment += int64(gate.EventSize(e)) })
			var fs []nostr.PubKey
			for _, t := range fl.Tags {
				if len(t) >= 2 && t[0] == "p" {
					if pk, err := nostr.PubKeyFromHex(t[1]); err == nil {
						fs = append(fs, pk)
					}
				}
			}
			mu.Lock()
			own[a], follows[a], mentions[a] = s, fs, ment
			mu.Unlock()
		}()
	}
	wg.Wait()
	log.Printf("own use measured")

	// 30-day output of sampled follows, cached across users
	out30 := map[nostr.PubKey]int64{}
	var todo []nostr.PubKey
	pick := map[nostr.PubKey][]nostr.PubKey{}
	for a, fs := range follows {
		fs = slices.Clone(fs)
		rand.Shuffle(len(fs), func(i, j int) { fs[i], fs[j] = fs[j], fs[i] })
		pick[a] = fs[:min(*perUser, len(fs))]
		for _, f := range pick[a] {
			if _, ok := out30[f]; !ok {
				out30[f] = -1
				todo = append(todo, f)
			}
		}
	}
	log.Printf("measuring %d follows", len(todo))
	for _, f := range todo {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			var b int64
			paged(in, nostr.Filter{Authors: []nostr.PubKey{f}, Since: month}, *maxEvents, func(e nostr.Event) { b += int64(gate.EventSize(e)) })
			mu.Lock()
			out30[f] = b
			mu.Unlock()
		}()
	}
	wg.Wait()

	fmt.Println("pubkey\tevents\tbytes\tevents30\tbytes30\ttruncated\tfollows\tinflow30\tmentions30")
	var stored, stored30, inflow []float64
	for _, a := range sample {
		s := own[a]
		var est int64
		if p := pick[a]; len(p) > 0 {
			var sum int64
			for _, f := range p {
				sum += out30[f]
			}
			est = sum * int64(len(follows[a])) / int64(len(p))
		}
		in := est + mentions[a]
		fmt.Printf("%s\t%d\t%d\t%d\t%d\t%v\t%d\t%d\t%d\n", a.Hex(), s.events, s.bytes, s.events30, s.bytes30, s.truncated, len(follows[a]), est, mentions[a])
		stored = append(stored, float64(s.bytes))
		stored30 = append(stored30, float64(s.bytes30))
		inflow = append(inflow, float64(in))
	}
	for _, c := range []struct {
		name string
		v    []float64
	}{{"stored all-time MB", stored}, {"published 30d MB", stored30}, {"inflow 30d MB", inflow}} {
		sort.Float64s(c.v)
		q := func(p float64) float64 { return c.v[int(p*float64(len(c.v)-1))] / 1e6 }
		fmt.Fprintf(os.Stderr, "%-20s p50 %.2f  p75 %.2f  p90 %.2f  p99 %.2f  max %.2f\n", c.name, q(.5), q(.75), q(.9), q(.99), q(1))
	}
}
