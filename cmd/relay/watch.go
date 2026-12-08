package main

import (
	"iter"
	"log"
	"strings"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/watch"
)

// newWatcher makes the watcher of what comes back to the relay's own key:
// private messages, public replies, reports and mute lists, looked for on
// relays (comma-separated) and in the relay's own store every so often.
// What is new is logged and goes to the admin through alert, bundled. The
// caller may set Told, Name, OnPrivate and OnReport on what it gets, and then
// starts it with Run. It returns nil when every is 0: nobody watches.
func newWatcher(sk nostr.SecretKey, relays, path string, every, alertEvery time.Duration,
	local func(nostr.Filter) iter.Seq[nostr.Event], alert func(text string)) *watch.Watcher {
	if every <= 0 {
		return nil
	}
	w := &watch.Watcher{Path: path, Every: every, AlertEvery: alertEvery, Local: local, Alert: alert}
	w.Keyed(sk)
	for _, u := range strings.Split(relays, ",") {
		if u = strings.TrimSpace(u); u != "" {
			w.Relays = append(w.Relays, u)
		}
	}
	if err := w.Load(); err != nil {
		// not worth the relay: without its file the watcher would tell of
		// everything again, so nobody watches until the file is put right
		log.Printf("watch: -watch-state: %v: nobody watches what is sent to the relay's key until that is put right", err)
		return nil
	}
	log.Printf("watch: looking every %s on %d relays for what is sent to the relay's key; so far: %s", every, len(w.Relays), w.Line())
	return w
}
