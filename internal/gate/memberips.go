package gate

import (
	"net/netip"
	"slices"
	"time"
)

// A firewall in front of the relay counts new connections per address
// before it knows who is connecting, so it holds members to the limit it
// sets for strangers. Members pay for every connection they open, and may
// open as many as they pay for: MemberAddrs lists the addresses members are
// signed in from, or were until lately, for the firewall to let those
// through under a wider limit. Whoever shares such an address gets through
// the firewall with it, and no further: the relay closes a connection that
// does not sign in.

// sawMember notes that a member signed in from ip.
func (g *Gate) sawMember(ip string, now time.Time) {
	key := firewallAddr(ip)
	if key == "" {
		return
	}
	g.memberMu.Lock()
	if g.memberSeen == nil {
		g.memberSeen = map[string]time.Time{}
	}
	g.memberSeen[key] = now
	g.memberMu.Unlock()
}

// MemberAddrs returns, sorted, the addresses with a member's connection
// open now or within keep before now: IPv4 addresses as they are, IPv6 as
// their /64, which is what one subscriber's devices share.
func (g *Gate) MemberAddrs(now time.Time, keep time.Duration) []string {
	g.conns.Range(func(_, v any) bool {
		if c := v.(*conn); c.admitted.Load() && !c.closed.Load() {
			g.sawMember(c.ip, now)
		}
		return true
	})
	g.memberMu.Lock()
	defer g.memberMu.Unlock()
	out := make([]string, 0, len(g.memberSeen))
	for a, at := range g.memberSeen {
		if now.Sub(at) > keep {
			delete(g.memberSeen, a)
			continue
		}
		out = append(out, a)
	}
	slices.Sort(out)
	return out
}

// firewallAddr is ip as a firewall set takes it, or "" for what must never
// be let through wholesale: no address at all, or this machine's own, which
// is what every client looks like when no proxy header names it.
func firewallAddr(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ""
	}
	a = a.Unmap()
	if a.IsLoopback() || a.IsUnspecified() || a.IsMulticast() || a.IsLinkLocalUnicast() {
		return ""
	}
	if a.Is4() {
		return a.String()
	}
	p, err := a.Prefix(64)
	if err != nil {
		return ""
	}
	return p.String()
}
