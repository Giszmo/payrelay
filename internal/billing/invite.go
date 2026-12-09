package billing

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"
)

// Inviter writes the NOTIFY text a non-member gets after its AUTH is
// refused: the relay's pay invitation, worded for why the key is not a
// member. Amethyst shows it as a dialog, renders a lightning invoice in it as
// payable and drops a repeat of a text the user dismissed, so the wording of
// each case stays fixed. A key hears it at most once per Every.
type Inviter struct {
	Ledger  *Ledger
	Relay   string // display name, e.g. the host
	JoinURL string
	Every   time.Duration
	// Closed reports whether new T1 signups are refused (capacity), and
	// until when. Keys with an account may still top up.
	Closed func(now time.Time) (bool, time.Time)
	// Invoice, when set, returns a bolt11 invoice for pk's first payment or
	// top-up (phase 4). Its text goes on a line of its own.
	Invoice func(pk nostr.PubKey) (string, error)

	mu   sync.Mutex
	last map[nostr.PubKey]time.Time
}

// Text returns the invitation for pk, or "" if pk heard one recently.
func (iv *Inviter) Text(pk nostr.PubKey) string {
	now := iv.Ledger.Now()
	iv.mu.Lock()
	if iv.last == nil || len(iv.last) > 100_000 {
		iv.last = map[nostr.PubKey]time.Time{} // a key flood must not grow it forever
	}
	if t, ok := iv.last[pk]; ok && now.Sub(t) < iv.Every {
		iv.mu.Unlock()
		return ""
	}
	iv.last[pk] = now
	iv.mu.Unlock()

	acct, known := iv.Ledger.Account(pk)
	sponsored := iv.Ledger.wasSponsored(pk)
	var lines []string
	who := "nostr:" + nip19.EncodeNpub(pk)
	switch {
	case known && (acct.Spent > 0 || len(acct.Payments) > 0 || acct.Balance != 0 || acct.PoolPutIn() > 0):
		// a payer first, even one members follow: it knows how to top up
		lines = append(lines, fmt.Sprintf("The prepaid balance of %s on %s has run out, so this relay now treats it as a guest: reading only, and only while the relay is not busy.", who, iv.Relay),
			"Top up to keep publishing here.")
	case sponsored:
		lines = append(lines, fmt.Sprintf("The access that members following %s sponsor on %s is used up, so this relay now treats it as a guest: reading only, and only while the relay is not busy.", who, iv.Relay),
			"Pay for your own access to keep publishing here.")
	default:
		if closed, until := iv.closed(now); closed {
			return fmt.Sprintf("%s is full and takes no new members until %s UTC. You can still read here while it is not busy.",
				iv.Relay, until.UTC().Format("2006-01-02 15:04"))
		}
		what := "members pay for what they use, and the people they follow get sponsored access"
		if iv.Ledger.Share <= 0 {
			what = "members pay for what they use"
		}
		lines = append(lines, fmt.Sprintf("%s is a pay-first relay: %s. %s is not a member, so it can only read here while the relay is not busy.", iv.Relay, what, who),
			"Prepay to publish here and keep access when the relay is busy.")
	}
	if iv.Invoice != nil {
		if inv, err := iv.Invoice(pk); err == nil && inv != "" {
			lines = append(lines, inv)
		}
	}
	if iv.JoinURL != "" {
		lines = append(lines, "Prices and plans: "+iv.JoinURL+"?npub="+nip19.EncodeNpub(pk))
	}
	lines = append(lines, "If you do not use this relay, remove it from your relay list.")
	return strings.Join(lines, "\n")
}

func (iv *Inviter) closed(now time.Time) (bool, time.Time) {
	if iv.Closed == nil {
		return false, time.Time{}
	}
	return iv.Closed(now)
}

// wasSponsored reports whether a payer follows pk, or pk drew on a pool
// before (the trust job stops listing the follows of an empty pool), so a T3
// answer for it means its sponsors' pools have no more room for it.
func (l *Ledger) wasSponsored(pk nostr.PubKey) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.sponsors[pk]) > 0 {
		return true
	}
	a := l.accounts[pk]
	return a != nil && (len(a.From) > 0 || a.FromParts > 0)
}

// SponsorsOf are the members whose pools have room for pk right now, and
// what pk may still draw from all of them together, in nano-dollars.
func (l *Ledger) SponsorsOf(pk nostr.PubKey) (sponsors []nostr.PubKey, room int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.Now()
	for _, sp := range l.sponsors[pk] {
		if r := l.roomLocked(pk, sp, now); r > 0 {
			sponsors = append(sponsors, sp)
			room += r
		}
	}
	return sponsors, room
}

// PutIn is all pk ever put into its sponsor pool, in nano-dollars: it only
// grows, and it grows with each of pk's payments.
func (l *Ledger) PutIn(pk nostr.PubKey) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.accounts[pk]; a != nil {
		return a.PoolPutIn()
	}
	return 0
}

// Paid reports whether pk ever paid here or used a balance of its own: such
// a key knows the relay, whatever tier it is in now.
func (l *Ledger) Paid(pk nostr.PubKey) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.accounts[pk]
	return a != nil && (a.Spent > 0 || len(a.Payments) > 0 || a.Balance != 0 || a.PoolPutIn() > 0 || len(a.Invoices) > 0)
}
