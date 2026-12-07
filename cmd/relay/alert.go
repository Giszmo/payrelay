package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
	"fiatjaf.com/nostr/nip17"
	"fiatjaf.com/nostr/nip19"

	"github.com/Giszmo/payrelay/internal/billing"
	"github.com/Giszmo/payrelay/internal/notify"
	"github.com/Giszmo/payrelay/internal/relaylist"
)

func parseNpub(s string) (nostr.PubKey, error) {
	prefix, v, err := nip19.Decode(s)
	if err != nil {
		return nostr.PubKey{}, err
	}
	pk, ok := v.(nostr.PubKey)
	if prefix != "npub" || !ok {
		return nostr.PubKey{}, fmt.Errorf("%q is not an npub", s)
	}
	return pk, nil
}

// dmAdmin sends text to admin as a NIP-17 DM signed by the relay's key: to
// the admin's DM relays (kind 10050) looked up on lookup, or to fallback
// when it publishes none, and into this relay's own store when keep is set.
// Only the admin's copy goes out: the relay keeps no inbox, and a relay that
// takes messages for the admin need not take the relay's own copy. A relay
// that asks for AUTH gets it, signed by the relay's key. It reports whether
// a relay took the message.
func dmAdmin(sk nostr.SecretKey, admin nostr.PubKey, lookup, fallback []string, keep func(nostr.Event), text string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := nostr.NewPool()
	defer pool.Close("done")
	relays := nip17.GetDMRelays(ctx, admin, pool, lookup)
	if len(relays) == 0 {
		relays = fallback
	}
	kr := keyer.NewPlainKeySigner(sk)
	_, wrap, err := nip17.PrepareMessage(ctx, text, nil, kr, admin, nil)
	if err != nil {
		log.Printf("admin DM failed: %v", err)
		return false
	}
	if keep != nil {
		keep(wrap)
	}
	var took, failed []string
	for _, url := range relays {
		// each relay gets its own time, so a silent one does not use up the others'
		err := func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			r, err := pool.EnsureRelay(url)
			if err != nil {
				return err
			}
			err = r.Publish(ctx, wrap)
			// the refusal arrives as "msg: auth-required: ..."
			if err != nil && strings.Contains(err.Error(), "auth-required:") {
				if err = r.Auth(ctx, kr.SignEvent); err == nil {
					err = r.Publish(ctx, wrap)
				}
			}
			return err
		}()
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", url, err))
			continue
		}
		took = append(took, url)
	}
	if len(took) == 0 {
		log.Printf("admin DM failed: %s", strings.Join(failed, "; "))
		return false
	}
	log.Printf("admin DM sent via %v", took)
	if len(failed) > 0 {
		log.Printf("admin DM not taken by: %s", strings.Join(failed, "; "))
	}
	return true
}

// fullText tells the admin that the pay page turned someone away because
// the lightning node could not receive; more counts the invoices refused
// since the last alert, which were not reported.
func fullText(relay string, sats int64, why string, more int, every time.Duration) string {
	s := fmt.Sprintf("%s made no invoice for %d sats: %s.\nThe pay page asks people to come back later, and pay invitations carry no invoice.", relay, sats, why)
	if more > 0 {
		s += fmt.Sprintf(" %d more invoices were refused since the last alert.", more)
	}
	return s + fmt.Sprintf(" You hear about this at most every %s while it lasts.", every)
}

// listAddress is the relay's address as clients write it into a relay
// list: with the slash at the end.
func listAddress(relayURL string) string {
	return strings.TrimSuffix(nostr.NormalizeURL(relayURL), "/") + "/"
}

// addHint tells a member whose relay list does not name the relay the one
// step that is left after paying.
func addHint(relay, joinURL string) string {
	s := "One step is left: your client only uses the relay once it is in your relay list. Open the relay settings of your client and add " + strings.TrimSuffix(relay, "/") + " as a relay you write to and read from."
	if joinURL != "" {
		s += "\nMore: " + joinURL + "#add"
	}
	return s
}

func warnSubject(relay, state string) string {
	if state == "out" {
		return relay + ": your balance ran out"
	}
	return relay + ": your balance is running low"
}

func warnText(relay, joinURL string, pk nostr.PubKey, state string, a billing.Account) string {
	var s string
	if state == "out" {
		s = fmt.Sprintf("Your prepaid balance on %s ran out, so the relay now treats you as a guest: reading only, and only while it is not busy. If a member who follows you has room for you in their sponsor pool, you can publish on that for now.", relay)
	} else {
		s = fmt.Sprintf("Your prepaid balance on %s is %d sats, which lasts about %.0f more days at your use this week.", relay, a.Balance/1000, a.DaysLeft(time.Now()))
	}
	if joinURL != "" {
		s += "\nTop up: " + joinURL + "?npub=" + nip19.EncodeNpub(pk)
	}
	return s
}

// sponsoredText tells a key that members sponsor what that means and the
// one step it takes to use it. sponsors are the members it is told of now,
// one to three, as they are to be named (nostr: links, which clients show
// as names); roomMsat is what the key may still draw from all its sponsors;
// every is the least time between two such messages to one key.
func sponsoredText(relay, address, home string, sponsors []string, roomMsat int64, every time.Duration) (subject, text string) {
	who, verb, it := sponsors[0], "follows you and sponsors you", "that member's pool lasts"
	if n := len(sponsors); n > 1 {
		verb, it = "follow you and sponsor you", "those members' pools last"
		who = strings.Join(sponsors[:n-1], ", ") + " and " + sponsors[n-1]
	}
	upTo := ""
	if sats := roomMsat / 1000; sats >= 1 {
		upTo = fmt.Sprintf(" for up to %d sats of use,", sats)
	}
	text = fmt.Sprintf("%s %s on %s, a Nostr relay that its members pay for by use: part of what a member pays is for the people it follows. So you can publish on %s without paying,%s while %s.", who, verb, relay, relay, upTo, it)
	text += "\n\nTo use it, open the relay settings of your client and add " + strings.TrimSuffix(address, "/") + " as a relay you write to and read from."
	if home != "" {
		text += "\nHow it works: " + home
	}
	often := "once a month"
	if every < 28*24*time.Hour {
		often = "once in " + every.String()
	}
	text += fmt.Sprintf("\n\n%s writes to you once about each sponsor, and at most %s.", relay, often)
	return relay + ": you are sponsored", text
}

// minRoom is the least a sponsored key must still be able to draw, in
// millisats, to be told that it is sponsored: less is not worth a message.
const minRoom = 1000

// sponsorNote writes to a sponsored key that signed in, if it is one to
// write to: not when its relay list names the relay already, and not when
// nobody can tell what its list says.
type sponsorNote struct {
	Relay, Address, Home string
	Every                time.Duration
	Find                 func(ctx context.Context, pk nostr.PubKey) relaylist.Found
	Room                 func(pk nostr.PubKey) int64 // millisats pk may still draw from its sponsors
	// Tell sends the note (notify.Notifier.Tell).
	Tell func(ctx context.Context, pk nostr.PubKey, inbox []string, text string, ready func() error) (took, unsure int, err error)
}

// send is notify.Teller's Send: commit writes down that pk was told and is
// called right before the note leaves.
func (s *sponsorNote) send(pk nostr.PubKey, sponsors []nostr.PubKey, commit func() error) notify.Outcome {
	if len(sponsors) == 0 {
		return notify.NotSent
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	f := s.Find(ctx, pk)
	cancel()
	switch {
	case !f.Looked:
		return notify.NotSent // the lookup relays are down: asked again another day
	case f.Listed:
		return notify.NoNeed
	}
	room := s.Room(pk)
	if room < minRoom {
		return notify.NotSent
	}
	names := make([]string, len(sponsors))
	for i, sp := range sponsors {
		// no profile name: it is whatever the sponsor calls itself, and
		// this message carries the relay's word
		names[i] = "nostr:" + nip19.EncodeNpub(sp)
	}
	_, text := sponsoredText(s.Relay, s.Address, s.Home, names, room, s.Every)
	var inbox []string
	if f.List != nil {
		inbox = relaylist.Reads(*f.List)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	took, unsure, err := s.Tell(ctx, pk, inbox, text, commit)
	if err != nil || took+unsure == 0 {
		// no relay was sent it, or every one said no: it reached nobody
		log.Printf("tell %s: not sent, no relay took it: %v", pk.Hex(), err)
		return notify.NotSent
	}
	// a relay that was sent the note and did not answer may hold it: the
	// key counts as told, or it would get the note again and again
	log.Printf("tell %s: told of %d sponsors, taken by %d relays, %d more did not answer", pk.Hex(), len(sponsors), took, unsure)
	return notify.Sent
}
