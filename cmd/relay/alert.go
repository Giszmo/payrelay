package main

import (
	"context"
	"fmt"
	"log"
	"math"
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

// receiptText thanks for a payment. It names the dollars that were credited
// for it (value, in nano-dollars) next to the sats that were paid.
func receiptText(relay string, sats, value int64) string {
	return fmt.Sprintf("%s received your payment of %s (%d sats). Thank you.", relay, web.Dollars(billing.USD(value)), sats)
}

func warnSubject(relay, state string) string {
	if state == "out" {
		return relay + ": your balance ran out"
	}
	return relay + ": your balance is running low"
}

// warnDays is how long a's balance lasts, for a warning: at the use of the
// last week, an announced change of prices counted. why names that change
// where it makes the number of days another one; priceDay is its day as it
// was announced.
func warnDays(l *billing.Ledger, a billing.Account, now, priceDay time.Time) (days float64, why string) {
	plain := l.PlainDays(a, now)
	days = l.Lasts(plain, now)
	if _, factor, ok := l.Step(now); ok && math.Round(days) != math.Round(plain) {
		than := "higher"
		if factor < 1 {
			than = "lower"
		}
		why = ", counting the " + than + " prices from " + priceDay.Format("2 January 2006")
	}
	return days, why
}

// warnText words a balance warning. days and why are warnDays'; rule is
// what happens to the events of a balance that ran out (unpaidRule).
func warnText(relay, joinURL string, pk nostr.PubKey, state string, a billing.Account, days float64, why, rule string) string {
	var s string
	if state == "out" {
		s = fmt.Sprintf("Your prepaid balance on %s ran out, so the relay now treats you as a guest: reading only, and only while it is not busy. If a member who sponsors you has room for you in their sponsor pool, you can publish on that for now.", relay)
		if rule != "" {
			s += " " + rule
		}
	} else {
		s = fmt.Sprintf("Your prepaid balance on %s is %s, which lasts about %.0f more days at your use this week%s.", relay, web.Dollars(billing.USD(a.Balance)), days, why)
	}
	return s + memberLinks(joinURL, pk)
}

// memberLinks points a member whose balance runs low or ran out to what it
// pays for, where it can make that less, and to a top-up; "" without a
// member page.
func memberLinks(joinURL string, pk nostr.PubKey) string {
	if joinURL == "" {
		return ""
	}
	page := joinURL + "?npub=" + nip19.EncodeNpub(pk)
	return storedLink(joinURL, pk) + "\nTop up: " + page
}

// storedLink is the line that points pk to what it pays for on the member
// page, "" without one.
func storedLink(joinURL string, pk nostr.PubKey) string {
	if joinURL == "" {
		return ""
	}
	return "\nWhat you pay for, and tools to remove big, old or other people's events or stop paying for them (sign in first): " + joinURL + "?npub=" + nip19.EncodeNpub(pk) + "#stored"
}

// outSubject and outText word the n-th of most reminders, every apart,
// that a's balance ran out, said at now. keep is how long the relay keeps
// what nobody pays for (-unpaid-keep, 0: for good).
func outSubject(relay string) string { return relay + ": your balance is still empty" }

func outText(relay, joinURL string, pk nostr.PubKey, a billing.Account, n, most int, every, keep time.Duration, now time.Time) string {
	s := fmt.Sprintf("Your prepaid balance on %s ran out %s ago. Unless a member who sponsors you has room for you in their sponsor pool, you can only read there, and only while it is not busy.", relay, web.Span(now.Sub(time.Unix(a.OutAt, 0))))
	if keep > 0 && a.UnpaidSince > 0 {
		s += fmt.Sprintf(" From %s the relay removes the events you stored that nobody asked for in the %s before.", time.Unix(a.UnpaidSince, 0).Add(keep).UTC().Format("2 January 2006"), web.Span(keep))
	}
	s += memberLinks(joinURL, pk)
	if n >= most {
		s += "\nThis is the last of these reminders."
	} else {
		s += fmt.Sprintf("\nThis is reminder %d of %d, one every %s. Choose \"Don't notify me\" on the member page to stop them.", n, most, web.Span(every))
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
// it is; room is what the key may still draw from all its sponsors, in
// nano-dollars; every is the least time between two such messages to one
// key; stop says whether an answer "stop" is read.
func sponsoredText(relay, address, home string, what int, names []string, total int, room int64, every time.Duration, stop bool) (subject, text string) {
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
	if room >= minRoom {
		text += fmt.Sprintf(" You can publish on %s without paying, for up to %s of use.", relay, web.Money(billing.USD(room)))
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
// nano-dollars, to be told that it is sponsored: less than a twentieth of
// a cent is not worth a message.
const minRoom = billing.PerUSD / 2000

// sponsorNote writes to a sponsored key that signed in, if it is one to
// write to: not when its relay list names the relay already, and not when
// nobody can tell what its list says.
type sponsorNote struct {
	Relay, Address, Home string
	Every                time.Duration
	// Stop: answers to the relay's key are read, so the note may say that
	// "stop" ends it.
	Stop bool
	Find func(ctx context.Context, pk nostr.PubKey) relaylist.Found
	Room func(pk nostr.PubKey) int64 // nano-dollars pk may still draw from its sponsors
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
	case f.Uses():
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
	_, text := sponsoredText(s.Relay, s.Address, s.Home, what, names, len(about), room, s.Every, s.Stop)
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

// onceIn says how often something happens at most that happens once in d:
// the time as it is set, never a longer one than holds.
func onceIn(d time.Duration) string {
	switch {
	case d == 7*24*time.Hour:
		return "once a week"
	case d == 30*24*time.Hour:
		return "once a month"
	case d > 0 && d%(24*time.Hour) == 0:
		return fmt.Sprintf("once in %d days", d/(24*time.Hour))
	case d > 0 && d%time.Hour == 0:
		return fmt.Sprintf("once in %d hours", d/time.Hour)
	}
	return "once in " + d.String()
}

// remindText reminds a paying member whose relay list does not name the
// relay of the step that is left: address is the relay as it goes into a
// list, joinURL the member page, every the least time between two
// reminders, max how many a key gets in all (0: no end); stop says
// whether an answer "stop" is read.
func remindText(relay, address, joinURL string, pk nostr.PubKey, every time.Duration, max int, stop bool) (subject, text string) {
	addr := strings.TrimSuffix(address, "/")
	text = fmt.Sprintf("Your relay list does not name %s yet. Until it does, your client does not publish your notes here and other clients do not look for them here, so your top-up does little.", relay)
	text += "\n\nTo use it, open the relay settings of your client and add " + addr + " as a relay you write to and read from."
	if joinURL != "" {
		text += "\nMore: " + joinURL + "#add" + storedLink(joinURL, pk)
	}
	if max > 0 {
		text += fmt.Sprintf("\n\n%s reminds you of this at most %s and %d times in all, until the relay is in your list.", relay, onceIn(every), max)
	} else {
		text += fmt.Sprintf("\n\n%s reminds you of this at most %s, until the relay is in your list.", relay, onceIn(every))
	}
	// "stop" is read only where it is sent to the relay's key on Nostr: a
	// member that is reminded by email is told the way that works for it
	switch {
	case stop && joinURL != "":
		text += " Answer \"stop\" to this key on Nostr and these reminders stop, or choose \"Don't notify me\" on " + joinURL
	case stop:
		text += " Answer \"stop\" to this key on Nostr and these reminders stop."
	case joinURL != "":
		text += " To end the reminders, choose \"Don't notify me\" on " + joinURL
	}
	return relay + ": one step is left", text
}
