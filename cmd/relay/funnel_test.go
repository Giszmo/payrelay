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
