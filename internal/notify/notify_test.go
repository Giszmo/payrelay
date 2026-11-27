package notify

import (
	"context"
	"path/filepath"
	"testing"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
	"fiatjaf.com/nostr/nip04"
	"fiatjaf.com/nostr/nip59"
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
