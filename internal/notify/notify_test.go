package notify

import (
	"context"
	"path/filepath"
	"testing"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
	"fiatjaf.com/nostr/nip04"
	"fiatjaf.com/nostr/nip59"
	"slices"
	"sync"
	"time"
)

func TestValidate(t *testing.T) {
	for _, p := range []Pref{{Method: "none"}, {Method: "nip17"}, {Method: "nip04", Relays: []string{"wss://a.example"}}, {Method: "email", Email: "a@b.example"}} {
		if err := p.Validate(); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
	}
	for _, p := range []Pref{{Method: "sms"}, {Method: "email", Email: "nope"}, {Method: "email", Email: "a@b.example\r\nBcc: x@y"}, {Method: "nip17", Relays: []string{"http://x"}}} {
		if err := p.Validate(); err == nil {
			t.Errorf("%+v passed", p)
		}
	}
}

func TestDMsAreStoredLocallyAndDecrypt(t *testing.T) {
	relaySK, userSK := nostr.Generate(), nostr.Generate()
	user := nostr.GetPublicKey(userSK)
	var got []nostr.Event
	n := &Notifier{Path: filepath.Join(t.TempDir(), "n.json"), SK: relaySK, Local: func(e nostr.Event) { got = append(got, e) }}
	ctx := context.Background()
	if err := n.dm17(ctx, user, Pref{Method: "nip17"}, "low balance"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Kind != 1059 {
		t.Fatalf("nip17 local copy: %+v", got)
	}
	kr := keyer.NewPlainKeySigner(userSK)
	rumor, err := nip59.GiftUnwrap(got[0], func(pk nostr.PubKey, ct string) (string, error) { return kr.Decrypt(ctx, ct, pk) })
	if err != nil || rumor.Content != "low balance" || rumor.PubKey != nostr.GetPublicKey(relaySK) {
		t.Fatalf("unwrap: %v %+v", err, rumor)
	}
	if err := n.dm04(ctx, user, Pref{Method: "nip04"}, "ran out"); err != nil {
		t.Fatal(err)
	}
	shared, _ := nip04.ComputeSharedSecret(nostr.GetPublicKey(relaySK), userSK)
	if txt, err := nip04.Decrypt(got[1].Content, shared); err != nil || txt != "ran out" || got[1].Kind != 4 {
		t.Fatalf("nip04: %v %q", err, txt)
	}
}

// Greet reaches a member that never said how to be notified, by NIP-17, and
// respects one that said "none". Send goes on saying nothing to both.
func TestGreetReachesAMemberThatNeverChose(t *testing.T) {
	var mu sync.Mutex
	var got []nostr.Event
	n := &Notifier{Path: filepath.Join(t.TempDir(), "n.json"), SK: nostr.Generate(), Local: func(e nostr.Event) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, e)
	}}
	kinds := func() []nostr.Kind {
		mu.Lock()
		defer mu.Unlock()
		var out []nostr.Kind
		for _, e := range got {
			out = append(out, e.Kind)
		}
		return out
	}
	wait := func(want ...nostr.Kind) {
		t.Helper()
		for range 300 {
			if slices.Equal(kinds(), want) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("sent kinds %v, want %v", kinds(), want)
	}
	silent, legacy, fresh := nostr.Generate().Public(), nostr.Generate().Public(), nostr.Generate().Public()
	if err := n.Set(silent, Pref{Method: "none"}); err != nil {
		t.Fatal(err)
	}
	if err := n.Set(legacy, Pref{Method: "nip04"}); err != nil {
		t.Fatal(err)
	}
	n.Send(silent, "s", "t")
	if n.Greet(silent, "s", "t") {
		t.Fatal("a member that chose no notifications was greeted")
	}
	time.Sleep(100 * time.Millisecond)
	wait()
	// DM is the default, for Send as for Greet
	n.Send(fresh, "s", "t")
	wait(1059)
	if !n.Greet(fresh, "s", "t") {
		t.Fatal("a member that never chose was not greeted")
	}
	wait(1059, 1059)
	if !n.Greet(legacy, "s", "t") {
		t.Fatal("a member that chose NIP-04 was not greeted")
	}
	wait(1059, 1059, 4)
	if p := n.Get(fresh); p.Method != "nip17" {
		t.Fatalf("the default is %q", p.Method)
	}
}
