package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
	"fiatjaf.com/nostr/nip17"
	"fiatjaf.com/nostr/nip19"

	"github.com/Giszmo/payrelay/internal/billing"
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

// dmAdmin sends text to admin as a NIP-17 DM signed by the relay's key, to
// the admin's DM relays (kind 10050) looked up on lookup, or to fallback when
// they have none.
func dmAdmin(sk nostr.SecretKey, admin nostr.PubKey, lookup, fallback []string, text string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := nostr.NewPool()
	defer pool.Close("done")
	relays := nip17.GetDMRelays(ctx, admin, pool, lookup)
	if len(relays) == 0 {
		relays = fallback
	}
	kr := keyer.NewPlainKeySigner(sk)
	// "ourRelays" too: the relay keeps no inbox of its own, and nip17 wants
	// the sender's copy delivered somewhere first
	if err := nip17.PublishMessage(ctx, text, nil, pool, relays, relays, kr, admin, nil); err != nil {
		log.Printf("capacity: admin DM failed: %v", err)
		return
	}
	log.Printf("capacity: admin DM sent via %v", relays)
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
