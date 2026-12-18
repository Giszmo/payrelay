package main

import (
	"context"
	"log"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/notify"
	"github.com/Giszmo/payrelay/internal/relaylist"
	"github.com/Giszmo/payrelay/internal/watch"
)

// listReminder writes to a paying member whose relay list does not name
// the relay, if anybody can tell that it does not.
type listReminder struct {
	Relay, Address, JoinURL string
	Every                   time.Duration
	// Stop: answers to the relay's key are read, so the reminder may say
	// that "stop" ends it.
	Stop bool
	// Max is how many reminders a key gets in all, for the text (0: no end).
	Max int
	// Wait is how long the lookup of a relay list may take (0: 25 s).
	Wait time.Duration
	Find func(ctx context.Context, pk nostr.PubKey) relaylist.Found
	// Greet sends the reminder the way the member chose, as a NIP-17 DM
	// when it never chose, and says false when it chose none
	// (notify.Notifier.Greet).
	Greet func(pk nostr.PubKey, subject, text string) bool
}

// findWithin is find with a limit that holds: find gets a context that
// ends after wait, and whether it minds that or not, findWithin comes back
// then, saying false.
func findWithin(find func(ctx context.Context, pk nostr.PubKey) relaylist.Found, pk nostr.PubKey, wait time.Duration) (relaylist.Found, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	done := make(chan relaylist.Found, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("remind %s: looking its relay list up: %v", pk.Hex(), r)
			}
		}()
		done <- find(ctx, pk)
	}()
	select {
	case f := <-done:
		return f, true
	case <-ctx.Done():
		return relaylist.Found{}, false
	}
}

// send is notify.Reminder's Send: commit writes down that the key was
// reminded and is called right before the reminder leaves.
func (s *listReminder) send(pk nostr.PubKey, commit func() error) notify.Outcome {
	wait := s.Wait
	if wait <= 0 {
		wait = 25 * time.Second
	}
	f, ok := findWithin(s.Find, pk, wait)
	switch {
	case !ok || !f.Looked:
		// the lookup relays are down or slow: a member that did add the
		// relay is not told to
		return notify.NotSent
	case f.Uses():
		return notify.NoNeed
	}
	subject, text := remindText(s.Relay, s.Address, s.JoinURL, pk, s.Every, s.Max, s.Stop)
	if err := commit(); err != nil {
		log.Printf("remind %s: not sent: %v", pk.Hex(), err)
		return notify.NotSent
	}
	if !s.Greet(pk, subject, text) {
		return notify.NotSent // it chose not to be notified, just now
	}
	log.Printf("remind %s: its relay list lacks %s: reminded to add it", pk.Hex(), s.Address)
	return notify.Sent
}

// newReminder sets r up, the reminder of paying members whose relay list
// lacks the relay, and reads its file: r comes with its Members. What comes back to the relay's key counts
// for it as for the notes to sponsored keys: w, when not nil, gets its
// hooks widened, so that a member that answers in private, reports the key
// or mutes it is not reminded again. skip names keys that are never written
// to, hold pauses it all. The caller starts it with Run.
func newReminder(path string, every time.Duration, perPass int, note *listReminder, r *notify.Reminder, w *watch.Watcher, skip func(nostr.PubKey) bool, hold func() bool) (*notify.Reminder, error) {
	r.Path, r.Every, r.PerPass, r.Hold, r.Send = path, every, perPass, hold, note.send
	r.Skip = func(pk nostr.PubKey) bool {
		return (skip != nil && skip(pk)) || (w != nil && w.Against(pk))
	}
	if err := r.Load(); err != nil {
		return nil, err
	}
	if w == nil {
		return r, nil
	}
	note.Stop = true
	stop := func(from nostr.PubKey, why string) {
		if fresh, err := r.Stop(from); err != nil {
			log.Printf("remind %s: %s, but that could not be written down: %v", from.Hex(), why, err)
		} else if fresh {
			log.Printf("remind %s: %s: no more reminders to it", from.Hex(), why)
		}
	}
	// only for a key that was reminded, as with the notes: strangers write
	// to the relay's key too, and anybody can sign a report
	told, private, report := w.Told, w.OnPrivate, w.OnReport
	w.Told = func(pk nostr.PubKey) bool { return r.Wrote(pk) || (told != nil && told(pk)) }
	w.OnPrivate = func(from nostr.PubKey, text string) {
		if private != nil {
			private(from, text)
		}
		if r.Wrote(from) { // whatever it says, as with the notes
			stop(from, "it answered in private")
		}
	}
	w.OnReport = func(from nostr.PubKey) {
		if report != nil {
			report(from)
		}
		if r.Wrote(from) {
			stop(from, "it reported or muted the relay's key")
		}
	}
	return r, nil
}
