package main

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
	"fiatjaf.com/nostr/nip17"
	"fiatjaf.com/nostr/nip19"

	"github.com/Giszmo/payrelay/internal/billing"
	"github.com/Giszmo/payrelay/internal/notify"
	"github.com/Giszmo/payrelay/internal/relaylist"
	"github.com/Giszmo/payrelay/internal/web"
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

// fullText tells the admin that the member page turned someone away because
// the lightning node could not receive; more counts the invoices refused
// since the last alert, which were not reported.
func fullText(relay string, sats int64, why string, more int, every time.Duration) string {
	s := fmt.Sprintf("%s made no invoice for %d sats: %s.\nThe member page asks people to come back later, and pay invitations carry no invoice.", relay, sats, why)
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

// receiptText thanks for a payment. It names the dollars the payment was
// worth, as prices are in dollars, next to the sats that were paid.
func receiptText(relay string, sats int64, btcUSD float64) string {
	if btcUSD > 0 {
		return fmt.Sprintf("%s received your payment of %s (%d sats). Thank you.", relay, web.Dollars(float64(sats)/1e8*btcUSD), sats)
	}
	return fmt.Sprintf("%s received your payment of %d sats. Thank you.", relay, sats)
}

func warnSubject(relay, state string) string {
	if state == "out" {
		return relay + ": your balance ran out"
	}
	return relay + ": your balance is running low"
}

// warnText words a balance warning. The balance is said in dollars, as
// prices are, at btcUSD; in sats while that is unknown.
func warnText(relay, joinURL string, pk nostr.PubKey, state string, a billing.Account, btcUSD float64) string {
	var s string
	if state == "out" {
		s = fmt.Sprintf("Your prepaid balance on %s ran out, so the relay now treats you as a guest: reading only, and only while it is not busy. If a member who follows you has room for you in their sponsor pool, you can publish on that for now.", relay)
	} else {
		worth := fmt.Sprintf("%d sats", a.Balance/1000)
		if usd := float64(a.Balance) / billing.MsatPerBTC * btcUSD; btcUSD > 0 {
			worth = "worth " + web.Dollars(usd) + " at today's Bitcoin price"
		}
		s = fmt.Sprintf("Your prepaid balance on %s is %s, which lasts about %.0f more days at your use this week.", relay, worth, a.DaysLeft(time.Now()))
	}
	if joinURL != "" {
		s += "\nTop up: " + joinURL + "?npub=" + nip19.EncodeNpub(pk)
	}
	return s
}

// What a note to a sponsored key is about.
const (
	noteNew      = iota // sponsors it was not told of (and maybe some that topped up)
	noteToppedUp        // only sponsors that topped up
	noteReminder        // nothing new
)

// mostNames is how many sponsors a note names; the rest are counted.
const mostNames = 3

// sponsoredText tells a key that members sponsor what that means and the
// one step it takes to use it. names are the sponsors as they are to be
// named (nostr: links, which clients show as names), mostNames at most, and
// total how many sponsors the note is about; what says which kind of note
// it is; roomMsat is what the key may still draw from all its sponsors;
// every is the least time between two such messages to one key; stop says
// whether an answer "stop" is read.
// btcUSD is the BTC price the room is said in dollars at, as prices are; 0:
// unknown, and it is said in sats.
func sponsoredText(relay, address, home string, what int, names []string, total int, roomMsat int64, every time.Duration, stop bool, btcUSD float64) (subject, text string) {
	names = names[:min(len(names), mostNames)]
	total = max(total, len(names))
	who, one := names[0], total == 1
	switch more := total - len(names); {
	case more == 1:
		who = strings.Join(names, ", ") + " and one more member"
	case more > 1:
		who = fmt.Sprintf("%s and %d more members", strings.Join(names, ", "), more)
	case len(names) > 1:
		who = strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
	}
	verb := "sponsor"
	switch what {
	case noteToppedUp:
		verb = "topped up and keep sponsoring"
		if one {
			verb = "topped up and keeps sponsoring"
		}
	case noteReminder:
		verb = "still sponsor"
		if one {
			verb = "still sponsors"
		}
	default:
		if one {
			verb = "sponsors"
		}
	}
	text = fmt.Sprintf("%s %s your use of the %s Nostr relay.", who, verb, relay)
	if sats := roomMsat / 1000; sats >= 1 && btcUSD > 0 {
		text += fmt.Sprintf(" You can publish on %s without paying, for up to %s of use.", relay, web.Money(float64(roomMsat)/billing.MsatPerBTC*btcUSD))
	} else if sats >= 1 {
		text += fmt.Sprintf(" You can publish on %s without paying, for up to %d sats of use.", relay, sats)
	} else {
		text += fmt.Sprintf(" You can publish on %s without paying.", relay)
	}
	text += "\n\nTo use it, open the relay settings of your client and add " + strings.TrimSuffix(address, "/") + " as a relay you write to and read from."
	if home != "" {
		text += "\nRates, conditions and how it works: " + home
	}
	// the time as it is set, never a longer one than holds
	d := every
	often := "once in " + d.String()
	switch {
	case d <= 0:
	case d == 7*24*time.Hour:
		often = "once a week"
	case d == 30*24*time.Hour:
		often = "once a month"
	case d%(24*time.Hour) == 0:
		often = fmt.Sprintf("once in %d days", d/(24*time.Hour))
	case d%time.Hour == 0:
		often = fmt.Sprintf("once in %d hours", d/time.Hour)
	}
	text += fmt.Sprintf("\n\n%s writes to you about your sponsors at most %s.", relay, often)
	if stop {
		text += " Answer \"stop\" and it stops."
	}
	return relay + ": you are sponsored", text
}

// stopWord finds the word a key answers to get no more notes.
var stopWord = regexp.MustCompile(`(?i)\b(stop|unsubscribe)\b`)

// saysStop reports whether a private message to the relay's key asks for
// no more notes: it has the word "stop" or "unsubscribe" in it. Taking a
// message for that by mistake costs its sender a few notes it did not
// mind; missing one costs the relay a report.
func saysStop(text string) bool {
	return stopWord.MatchString(text[:min(len(text), 2000)])
}

// reportBrake is notify.Teller's Hold: it says true while most or more of
// the keys the relay wrote to have reported or muted its key within the
// given time, as reported counts them, and it tells alert when that begins,
// once a day at most. It asks reported at most once a minute.
func reportBrake(most int, within time.Duration, reported func(within time.Duration) (all, told int), now func() time.Time, alert func(text string)) func() bool {
	var mu sync.Mutex
	var asked, alerted time.Time
	held := false
	return func() bool {
		mu.Lock()
		defer mu.Unlock()
		if t := now(); asked.IsZero() || t.Sub(asked) >= time.Minute || t.Before(asked) {
			asked = t
			_, told := reported(within)
			was := held
			held = told >= most
			switch {
			case held && !was:
				text := fmt.Sprintf("%d of the keys the relay wrote to reported or muted its key in the last %s: the notes to sponsored keys are paused. They go on by themselves when fewer than %d such keys are left in that time, or at once with a higher -tell-sponsored-max-reports.", told, web.Span(within), most)
				log.Printf("tell: %s", text)
				// a key that mutes and unmutes in turns must not make this a stream
				if alert != nil && (alerted.IsZero() || t.Sub(alerted) >= 24*time.Hour || t.Before(alerted)) {
					alerted = t
					go func() {
						defer func() {
							if r := recover(); r != nil {
								log.Printf("tell: telling the admin: %v", r)
							}
						}()
						alert(text)
					}()
				}
			case !held && was:
				log.Printf("tell: fewer than %d keys the relay wrote to reported or muted its key in the last %s: the notes to sponsored keys go on", most, web.Span(within))
			}
		}
		return held
	}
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
	// Stop: answers to the relay's key are read, so the note may say that
	// "stop" ends it.
	Stop bool
	// BTCUSD, when set, is the BTC price the note says in dollars at what
	// the key may still draw.
	BTCUSD func() float64
	Find   func(ctx context.Context, pk nostr.PubKey) relaylist.Found
	Room   func(pk nostr.PubKey) int64 // millisats pk may still draw from its sponsors
	// Tell sends the note (notify.Notifier.Tell).
	Tell func(ctx context.Context, pk nostr.PubKey, inbox []string, text string, ready func() error) (took, unsure int, err error)
}

// send is notify.Teller's Send: commit writes down that the key was told
// and is called right before the note leaves.
func (s *sponsorNote) send(n notify.Note, commit func() error) notify.Outcome {
	pk := n.Key
	what, about := noteNew, append(slices.Clone(n.New), n.Again...) // those never named come first
	switch {
	case n.Reminder:
		what, about = noteReminder, n.All
	case len(n.New) == 0:
		what = noteToppedUp
	}
	if len(about) == 0 {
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
	names := make([]string, 0, mostNames)
	for _, sp := range about[:min(len(about), mostNames)] {
		// no profile name: it is whatever the sponsor calls itself, and
		// this message carries the relay's word
		names = append(names, "nostr:"+nip19.EncodeNpub(sp))
	}
	btc := 0.0
	if s.BTCUSD != nil {
		btc = s.BTCUSD()
	}
	_, text := sponsoredText(s.Relay, s.Address, s.Home, what, names, len(about), room, s.Every, s.Stop, btc)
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
	kind := [...]string{"told of", "told of the top-up of", "reminded of"}[what]
	log.Printf("tell %s: %s %d sponsors, taken by %d relays, %d more did not answer", pk.Hex(), kind, len(about), took, unsure)
	return notify.Sent
}
