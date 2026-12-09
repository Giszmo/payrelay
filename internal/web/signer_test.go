package web

import (
	"regexp"
	"strings"
	"testing"
)

// The member page names the remote signer's code by its content, and the relay
// serves exactly the embedded bundle under that name, to be kept for good.
func TestSignerBundleIsServedUnderItsContentName(t *testing.T) {
	srv, _, _, _ := newSite(t)
	_, page := get(t, srv.URL+"/member")
	m := regexp.MustCompile(`const SIGNER_JS = "(/assets/signer\.js\?v=[0-9a-f]{12})"`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("the member page does not name the signer bundle")
	}
	if strings.Contains(page, `<script src`) {
		t.Error("the bundle must only be loaded when a visitor asks for a remote signer")
	}
	resp, body := get(t, srv.URL+m[1])
	if resp.StatusCode != 200 || body != string(signerJS) {
		t.Fatalf("bundle: %d, %d bytes of %d", resp.StatusCode, len(body), len(signerJS))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Errorf("content type %q: a browser would not run it as a module", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") || !strings.Contains(cc, "max-age=31536000") {
		t.Errorf("cache control %q", cc)
	}
	// what the page calls
	for _, name := range []string{"bunker", "offer", "qr"} {
		if !regexp.MustCompile(`export\{[^}]*\b(as )?` + name + `\b`).MatchString(body) {
			t.Errorf("the bundle does not export %s", name)
		}
	}
	// the home page has nothing to do with signers
	_, home := get(t, srv.URL+"/")
	if strings.Contains(home, "signer.js") {
		t.Error("the home page names the signer bundle")
	}
}

// A remote signer is reached through relays its owner chose, and a Nostr
// address is looked up on its own server, so the member page, and only it, may
// open connections elsewhere: with TLS, and without only to relays where
// the operator configured such a relay (tests).
func TestOnlyThePayPageMayConnectToOtherRelays(t *testing.T) {
	srv, _, _, s := newSite(t)
	csp := func(path string) string {
		resp, _ := get(t, srv.URL+path)
		return resp.Header.Get("Content-Security-Policy")
	}
	if got := csp("/member"); !strings.Contains(got, "; connect-src 'self' https: wss:; ") {
		t.Errorf("pay: %s", got)
	}
	for _, path := range []string{"/", "/terms"} {
		if got := csp(path); strings.Contains(got, "connect-src") || !strings.Contains(got, "default-src 'self'") {
			t.Errorf("%s: %s", path, got)
		}
	}
	s.Site.SignerRelays = []string{"wss://a.example", "ws://127.0.0.1:7000"}
	if got := csp("/member"); !strings.Contains(got, "; connect-src 'self' https: wss: ws:; ") {
		t.Errorf("pay with a relay without TLS: %s", got)
	}
	if got := csp("/"); strings.Contains(got, "connect-src") {
		t.Errorf("home with a relay without TLS: %s", got)
	}
}

// The relays for the nostrconnect:// link reach the page as configured; with
// none the page gets an empty list and offers no link.
func TestPayPageGetsTheSignerRelays(t *testing.T) {
	srv, _, _, s := newSite(t)
	_, page := get(t, srv.URL+"/member")
	if !regexp.MustCompile(`SIGNER_RELAYS =\s*null\s*\|\| \[\];`).MatchString(page) {
		t.Error("without signer relays the page should get none")
	}
	s.Site.SignerRelays = []string{"wss://a.example", "wss://b.example/x"}
	_, page = get(t, srv.URL+"/member")
	if !strings.Contains(page, `SIGNER_RELAYS = ["wss://a.example","wss://b.example/x"] || [];`) {
		t.Errorf("the page lacks the signer relays: %s", regexp.MustCompile(`SIGNER_RELAYS = [^;]*;`).FindString(page))
	}
}
