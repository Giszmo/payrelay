package main

import (
	"strings"
	"testing"
)

func TestListAddressIsWrittenAsClientsWriteIt(t *testing.T) {
	for in, want := range map[string]string{
		"wss://mammut.example":       "wss://mammut.example/",
		"wss://mammut.example/":      "wss://mammut.example/",
		"wss://MAMMUT.example":       "wss://mammut.example/",
		"ws://127.0.0.1:7447":        "ws://127.0.0.1:7447/",
		"wss://mammut.example:8443/": "wss://mammut.example:8443/",
	} {
		if got := listAddress(in); got != want {
			t.Errorf("listAddress(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAddHintNamesTheAddressAndThePage(t *testing.T) {
	got := addHint("wss://mammut.example/", "https://pay.example/pay")
	for _, want := range []string{"add wss://mammut.example as a relay", "https://pay.example/pay#add"} {
		if !strings.Contains(got, want) {
			t.Errorf("hint %q lacks %q", got, want)
		}
	}
	if got := addHint("wss://mammut.example/", ""); strings.Contains(got, "More:") {
		t.Errorf("a hint without a page links to one: %q", got)
	}
}

// The member page's link for a signer app names this relay first when it
// carries members' signer messages, and never this relay alone.
func TestLinkRelays(t *testing.T) {
	public := []string{"wss://a.example", "wss://b.example"}
	for name, c := range map[string]struct {
		own     string
		carries bool
		public  []string
		want    string
	}{
		"carries":           {"wss://own.example/", true, public, "wss://own.example,wss://a.example,wss://b.example"},
		"does not carry":    {"wss://own.example", false, public, "wss://a.example,wss://b.example"},
		"no address":        {"", true, public, "wss://a.example,wss://b.example"},
		"never alone":       {"wss://own.example", true, nil, ""},
		"named already":     {"wss://a.example", true, public, "wss://a.example,wss://b.example"},
		"one public is one": {"wss://own.example", true, public[:1], "wss://own.example,wss://a.example"},
	} {
		if got := strings.Join(linkRelays(c.own, c.carries, c.public), ","); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
	if public[0] != "wss://a.example" || len(public) != 2 {
		t.Error("the list given was changed")
	}
}
