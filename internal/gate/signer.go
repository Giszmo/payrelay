package gate

import (
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"fiatjaf.com/nostr"
)

// Remote signer messages (NIP-46, kind 24133) pass between a signer app
// that holds somebody's key and whatever asks it to sign: a web page, a
// client. Neither end writes as the key's owner. The asking side uses a key
// made for the occasion, and so does a signer such as Amber, one for each
// thing it is connected to. But such a signer answers the relay's AUTH with
// its owner's key, so a member's signer is a connection signed in as that
// member which listens for the messages to one of those keys.
//
// What that connection sends is a member's write like any other. What is
// sent to it comes from a connection that is nobody's, and this decides on
// those: the message is let through when a connection signed in as a
// member listens for exactly its receiver. The relay stores none of them;
// it hands each to whoever listens right now.
//
// The member pays for what its signer downloads. So that a stranger cannot
// run up that bill with messages nobody asked for, one address delivers few
// a minute, few bytes an hour go to one member this way, and one address
// uses only a share of them.

// SignerConfig bounds the remote signer messages taken from connections
// that are not signed in as a member.
type SignerConfig struct {
	MaxBytes  int // the largest message
	PerIP     int // messages one address may try to deliver in a minute, carried or not
	PerMember int // bytes in an hour to one member's signers
	// IPShare is the most one address may use of a member's hour, as a share
	// of PerMember (0 or 1: all of it). Without it a few large messages from
	// one address would close this way to a member's signer for the hour.
	IPShare float64
}

func DefaultSignerConfig() SignerConfig {
	return SignerConfig{MaxBytes: 64_000, PerIP: 60, PerMember: 512_000, IPShare: 0.25}
}

// SignerStats counts what Signers saw.
type SignerStats struct {
	Carried, NoSigner, Big, IPCap, MemberCap, ShareCap atomic.Int64
}

// Signers counts the remote signer messages that connections not signed in
// deliver to members' signers against SignerConfig.
type Signers struct {
	Cfg SignerConfig

	mu       sync.Mutex
	minute   int64                // the minute byIP counts
	byIP     map[string]int       // messages tried
	hour     int64                // the hour byMember and byPair count
	byMember map[nostr.PubKey]int // bytes
	byPair   map[signerPair]int   // bytes from one address to one member

	Stats SignerStats
}

type signerPair struct {
	addr   string
	member nostr.PubKey
}

// signerAddr is what counts as one address: an IPv4 address, or the /64 of
// an IPv6 one, which is what one subscriber has.
func signerAddr(ip string) string {
	if a, err := netip.ParseAddr(ip); err == nil && a.Unmap().Is6() {
		if p, err := a.Unmap().Prefix(64); err == nil {
			return p.String()
		}
	}
	return ip
}

// receiver is the one key a remote signer message is addressed to: its
// only p tag. ok is false for an event that names none, several, or
// something that is no key.
func receiver(e nostr.Event) (pk nostr.PubKey, ok bool) {
	n := 0
	for _, t := range e.Tags {
		if len(t) >= 2 && t[0] == "p" {
			n++
			var err error
			if pk, err = nostr.PubKeyFromHex(t[1]); err != nil {
				return pk, false
			}
		}
	}
	return pk, n == 1
}

// signerOf is the member whose signer listens for the remote signer message
// e: a connection signed in as that member has a subscription that names
// the kind and e's receiver. A subscription that merely matches does not
// count: one for everything is no signer waiting for this key's messages.
func (g *Gate) signerOf(e nostr.Event) (member nostr.PubKey, ok bool) {
	to, addressed := receiver(e)
	if !addressed || g.listeners == nil {
		return member, false
	}
	hex := to.Hex()
	for ws, f := range g.listeners(e) {
		if !slices.Contains(f.Kinds, nostr.KindNostrConnect) || !slices.Contains(f.Tags["p"], hex) {
			continue
		}
		if c := g.byWS(ws); c != nil && c.view == nil && !c.closed.Load() {
			if pk := c.payer(); pk != nil {
				return *pk, true
			}
		}
	}
	return member, false
}

// allow counts one message that ip tries to deliver and says whether the
// address may still do so this minute. It comes before anything is looked
// up for the message, so that asking costs the relay next to nothing.
func (s *Signers) allow(ip string, now time.Time) bool {
	addr := signerAddr(ip)
	s.mu.Lock()
	defer s.mu.Unlock()
	// the counts start over with the minute, which also keeps the map small
	if m := now.Unix() / 60; m != s.minute || s.byIP == nil {
		s.minute, s.byIP = m, map[string]int{}
	}
	if s.byIP[addr] >= s.Cfg.PerIP {
		s.Stats.IPCap.Add(1)
		return false
	}
	s.byIP[addr]++
	return true
}

// take decides on e, a remote signer message for member's signer that a
// connection not signed in delivered from ip, and that allow let pass. It
// is let through, or refused with msg.
func (s *Signers) take(e nostr.Event, ip string, member nostr.PubKey, now time.Time) (ok bool, msg string) {
	size := EventSize(e)
	if size > s.Cfg.MaxBytes {
		s.Stats.Big.Add(1)
		return false, "restricted: remote signer messages over " + strconv.Itoa(s.Cfg.MaxBytes/1000) + " kB need a connection signed in as a member"
	}
	pair := signerPair{signerAddr(ip), member}
	s.mu.Lock()
	defer s.mu.Unlock()
	if h := now.Unix() / 3600; h != s.hour || s.byMember == nil {
		s.hour, s.byMember, s.byPair = h, map[nostr.PubKey]int{}, map[signerPair]int{}
	}
	if s.byMember[member]+size > s.Cfg.PerMember {
		s.Stats.MemberCap.Add(1)
		return false, "rate-limited: this signer got its share of messages from connections that are not signed in for this hour"
	}
	if sh := s.Cfg.IPShare; sh > 0 && sh < 1 && float64(s.byPair[pair]+size) > sh*float64(s.Cfg.PerMember) {
		s.Stats.ShareCap.Add(1)
		return false, "rate-limited: this address sent this signer its share of messages for this hour"
	}
	s.byMember[member] += size
	s.byPair[pair] += size
	s.Stats.Carried.Add(1)
	return true, ""
}

// Deliver decides on e, a remote signer message that a connection not
// signed in delivered from ip. signer finds the member whose signer listens
// for it. ok lets it through. With msg it is refused. With neither, no
// member's signer listens for it and it is no business of Signers.
func (s *Signers) Deliver(e nostr.Event, ip string, now time.Time, signer func(nostr.Event) (nostr.PubKey, bool)) (ok bool, msg string) {
	if !s.allow(ip, now) {
		return false, "rate-limited: too many remote signer messages from this address, try again in a minute"
	}
	member, found := signer(e)
	if !found {
		s.Stats.NoSigner.Add(1)
		return false, ""
	}
	return s.take(e, ip, member, now)
}
