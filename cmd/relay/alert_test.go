package main

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
)

// The admin's inbox relay may take messages only after AUTH, as many do:
// the alert authenticates with the relay's key and sends again. The admin's
// copy is also handed to keep, for this relay's own store.
func TestAdminDMToARelayThatWantsAuth(t *testing.T) {
	rl := khatru.NewRelay()
	var stored atomic.Int32
	rl.OnEvent = func(ctx context.Context, e nostr.Event) (bool, string) {
		if _, ok := khatru.GetAuthed(ctx); !ok {
			return true, "auth-required: sign in to write"
		}
		return false, ""
	}
	rl.StoreEvent = func(ctx context.Context, e nostr.Event) error {
		if e.Kind == nostr.KindGiftWrap {
			stored.Add(1)
		}
		return nil
	}
	srv := httptest.NewServer(rl)
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	admin := nostr.Generate().Public()
	var kept []nostr.Event
	keep := func(e nostr.Event) { kept = append(kept, e) }

	if !dmAdmin(nostr.Generate(), admin, nil, []string{"ws://127.0.0.1:1", url}, keep, "test") {
		t.Fatal("not delivered")
	}
	if stored.Load() != 1 {
		t.Fatalf("the relay stored %d gift wraps, want 1", stored.Load())
	}
	if len(kept) != 1 || kept[0].Tags.FindWithValue("p", admin.Hex()) == nil {
		t.Fatalf("kept %d events for this relay's store, want the admin's copy", len(kept))
	}
	// no relay takes it: the caller hears so, to try again sooner
	if dmAdmin(nostr.Generate(), admin, nil, []string{"ws://127.0.0.1:1"}, nil, "test") {
		t.Fatal("reported delivered with no relay reachable")
	}
}

func TestSponsoredTextNamesSponsorsRoomAndTheStep(t *testing.T) {
	_, one := sponsoredText("Mammut", "wss://mammut.example/", "https://mammut.example", []string{"Ann (nostr:npub1a)"}, 50_400)
	for _, want := range []string{
		"Ann (nostr:npub1a) follows you and is a member of Mammut",
		"publish on Mammut without paying, for up to 50 sats of use, while that member's pool lasts.",
		"add wss://mammut.example as a relay you write to and read from",
		"How it works: https://mammut.example",
		"once about each sponsor, and at most once a month",
	} {
		if !strings.Contains(one, want) {
			t.Errorf("text lacks %q:\n%s", want, one)
		}
	}
	for n, want := range map[int]string{
		2: "A and B follow you and are members of Mammut",
		3: "A, B and C follow you and are members of Mammut",
		4: "A, B and 2 more follow you and are members of Mammut",
		9: "A, B and 7 more follow you and are members of Mammut",
	} {
		names := append([]string{"A", "B", "C"}, make([]string, 6)...)[:n]
		_, text := sponsoredText("Mammut", "wss://mammut.example/", "", names, 999)
		if !strings.HasPrefix(text, want) || !strings.Contains(text, "without paying, while those members' pools last.") || strings.Contains(text, "How it works") {
			t.Errorf("%d sponsors, less than a sat of room, no home:\n%s", n, text)
		}
	}
}
