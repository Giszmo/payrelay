// Pay-first relay: khatru with the gate from internal/gate. Members (paying
// users, T1, and the follows they sponsor, T2) get full access after NIP-42
// AUTH; strangers (T3) read inside an allotment re-set every 5 s from CPU load.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"flag"
	"log"
	"math/big"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"fiatjaf.com/nostr/eventstore/lmdb"
	"fiatjaf.com/nostr/khatru"
	"fiatjaf.com/nostr/nip11"

	"payrelay/internal/gate"
)

func main() {
	def := gate.DefaultConfig()
	var (
		addr      = flag.String("addr", ":7447", "listen address")
		dbPath    = flag.String("db", "/work/carol/payrelay/data", "lmdb path")
		allowFile = flag.String("allow", "/work/carol/payrelay/allow.txt", "member hex pubkeys, one per line, optionally followed by t1 or t2 (default t1); reloaded every minute and on SIGHUP")
		useTLS    = flag.Bool("tls", false, "serve wss with a self-signed ECDSA P-256 cert (benchmarks only; production terminates TLS at the edge)")
		noGate    = flag.Bool("nogate", false, "baseline: plain khatru, no gate")
		strangers = flag.String("strangers", "auto", "auto | on | off: serve strangers by measured load, always, or never")
		strainOn  = flag.Duration("strain-on", 0, "scheduler latency p99 that turns strain on (0 disables)")
		strainOff = flag.Duration("strain-off", 1*time.Millisecond, "p99 that must hold for -cooldown to turn strain off")
		cpuOn     = flag.Float64("cpu-on", 0.8, "CPU share of GOMAXPROCS that turns strain on (0 disables)")
		cpuOff    = flag.Float64("cpu-off", 0.6, "CPU share that must hold for -cooldown to turn strain off")
		cooldown  = flag.Duration("cooldown", 10*time.Second, "calm time before strangers are served again")
		maxCool   = flag.Duration("max-cooldown", 5*time.Minute, "cooldown cap when strain keeps coming back")
		cfg       = def
	)
	flag.DurationVar(&cfg.AuthWait, "auth-wait", def.AuthWait, "close connections that neither authenticate nor read within this time")
	flag.IntVar(&cfg.StrangerConns, "stranger-conns", def.StrangerConns, "starting stranger allotment (connections), re-set every 5 s from CPU load")
	flag.IntVar(&cfg.StrangerMax, "stranger-max", def.StrangerMax, "ceiling for the stranger allotment")
	flag.IntVar(&cfg.StrangerQueries, "stranger-queries", def.StrangerQueries, "concurrent stored queries for strangers per -stranger-conns of allotment")
	flag.IntVar(&cfg.T2Queries, "t2-queries", def.T2Queries, "concurrent stored queries for T2 while strained")
	flag.IntVar(&cfg.StrangerLimit, "stranger-limit", def.StrangerLimit, "max events per stranger filter")
	flag.IntVar(&cfg.StrangerSubs, "stranger-subs", def.StrangerSubs, "max live subscriptions per stranger connection")
	flag.IntVar(&cfg.StrikesMax, "strikes", def.StrikesMax, "ban an IP after this many drops under strain per minute (0 = never)")
	flag.StringVar(&cfg.JoinURL, "join-url", "", "where non-members can pay or sign up")
	proxies := flag.String("trusted-proxies", "", "comma-separated peer IPs whose X-Forwarded-For is trusted (the edge proxy)")
	flag.Parse()
	if *proxies != "" {
		cfg.TrustedProxies = strings.Split(*proxies, ",")
	}

	relay := khatru.NewRelay()
	relay.Info.Name = "pay-first relay"
	db := &lmdb.LMDBBackend{Path: *dbPath}
	os.MkdirAll(db.Path, 0o755)
	if err := db.Init(); err != nil {
		log.Fatal(err)
	}
	relay.UseEventstore(db, 500)

	handler := http.Handler(relay)
	if !*noGate {
		members := &gate.FileMembers{Path: *allowFile}
		reload := func() {
			n, err := members.Reload()
			if err != nil {
				log.Printf("members: %v (keeping %d)", err, n)
				return
			}
			log.Printf("members: %d", n)
		}
		reload()

		load := &gate.Load{On: *strainOn, Off: *strainOff, CPUOn: *cpuOn, CPUOff: *cpuOff, Cooldown: *cooldown, MaxCooldown: *maxCool}
		switch *strangers {
		case "on":
			load.Force(-1)
		case "off":
			load.Force(1)
			cfg.StrangerConns, cfg.StrangerMax = 0, 0 // no allotment at all
		case "auto":
		default:
			log.Fatalf("-strangers must be auto, on or off")
		}
		g := gate.New(cfg, members, load)
		g.Install(relay)
		handler = g.Handler(relay)
		go load.Run(250*time.Millisecond, nil)
		go func() {
			share := gate.CPUShare()
			for range time.Tick(5 * time.Second) {
				cpu := share()
				switch *strangers {
				case "on":
					cpu = 0
				case "off":
					cpu = 1
				}
				was, used := g.StrangerLimit(), g.StrangerConns()
				g.Step(cpu)
				if now := g.StrangerLimit(); now != was {
					log.Printf("allotment %d -> %d (cpu %.0f%%, strangers %d)", was, now, 100*cpu, used)
				}
			}
		}()

		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		go func() {
			tick := time.NewTicker(time.Minute)
			for {
				select {
				case <-tick.C:
					g.ResetStrikes()
				case <-hup:
				}
				reload()
			}
		}()
		go func() {
			for range time.Tick(5 * time.Second) {
				s := &g.Stats
				pp, pc := load.Peaks()
				log.Printf("strained=%v peak-p99=%v peak-cpu=%.0f%% strangers=%d/%d admitted=%d reads=%d full=%d shed=%d dropped=%d timeout=%d banned=%d writes-refused=%d",
					load.Strained(), pp, 100*pc, g.StrangerConns(), g.StrangerLimit(), s.Admitted.Load(), s.StrangerReads.Load(), s.StrangerFull.Load(),
					s.Shed.Load(), s.Dropped.Load(), s.Timeout.Load(), s.Banned.Load(), s.WriteRefused.Load())
			}
		}()

		relay.Info.Limitation = &nip11.RelayLimitationDocument{
			AuthRequired:     false, // strangers may read while the relay is calm
			PaymentRequired:  true,
			RestrictedWrites: true,
			MaxLimit:         500,
		}
		relay.Info.PaymentsURL = cfg.JoinURL
	}

	srv := &http.Server{Addr: *addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("listening on %s tls=%v gate=%v", *addr, *useTLS, !*noGate)
	if *useTLS {
		srv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{selfSigned()}}
		log.Fatal(srv.ListenAndServeTLS("", ""))
	}
	log.Fatal(srv.ListenAndServe())
}

func selfSigned() tls.Certificate {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		DNSNames:     []string{"localhost"},
	}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
