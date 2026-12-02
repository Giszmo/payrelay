package gate

import (
	"slices"
	"testing"
	"time"

	"fiatjaf.com/nostr"
)

// the firewall is told where members sign in from, and nobody else
func TestMemberAddrsAreThoseMembersSignedInFrom(t *testing.T) {
	cfg := testConfig()
	cfg.TrustedProxies = []string{"127.0.0.1"}
	e := newEnv(t, cfg, 1)
	now := time.Now()
	list := func(at time.Time) []string { return e.gate.MemberAddrs(at, 10*time.Minute) }

	stranger := e.dialFrom("203.0.113.7")
	stranger.req("a", map[string]any{"kinds": []int{1}})
	e.dialFrom("203.0.113.8").refusedAuth(nostr.Generate()) // a valid signature, no member
	if got := list(now); len(got) != 0 {
		t.Fatalf("no member signed in, yet %v", got)
	}

	m4 := e.dialAuthFrom("198.51.100.4")
	m6 := e.dialAuthFrom("2001:db8:aa:bb:1:2:3:4")
	local := e.dial() // no proxy header: the relay sees its own machine
	local.auth(e.member)
	want := []string{"198.51.100.4", "2001:db8:aa:bb::/64"}
	if got := list(now); !slices.Equal(got, want) {
		t.Fatalf("addresses %v, want %v", got, want)
	}
	// open connections keep their address in, however long ago they signed in
	if got := list(now.Add(time.Hour)); !slices.Equal(got, want) {
		t.Fatalf("an hour on, still connected: %v", got)
	}
	// a closed one stays for the keep time, then goes
	m4.c.Close()
	waitFor(t, "the connection to end", func() bool { n, _ := e.gate.MemberConns(); return n == 2 })
	later := now.Add(time.Hour)
	if got := list(later.Add(9 * time.Minute)); !slices.Equal(got, want) {
		t.Fatalf("9 minutes after it closed: %v", got)
	}
	if got := list(later.Add(20 * time.Minute)); !slices.Equal(got, want[1:]) {
		t.Fatalf("20 minutes after it closed: %v, want %v", got, want[1:])
	}
	_ = m6
	for ip, want := range map[string]string{
		"::ffff:198.51.100.4": "198.51.100.4", "127.0.0.1": "", "::1": "", "": "", "not an ip": "", "0.0.0.0": "", "fe80::1": "",
		"2001:db8::1": "2001:db8::/64",
	} {
		if got := firewallAddr(ip); got != want {
			t.Errorf("firewallAddr(%q) = %q, want %q", ip, got, want)
		}
	}
}

// dialAuthFrom connects from ip and signs in as the member.
func (e *env) dialAuthFrom(ip string) *client {
	e.t.Helper()
	cl := e.dialFrom(ip)
	cl.auth(e.member)
	return cl
}
