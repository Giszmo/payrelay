package web

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"fiatjaf.com/nostr"
)

// nip98 returns the key that signed the request's NIP-98 Authorization
// header: a kind 27235 event for this path and method, made within a minute,
// with the body's sha256 when there is a body.
func nip98(r *http.Request, body []byte) (nostr.PubKey, error) {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Nostr ") {
		return nostr.PubKey{}, errors.New("missing NIP-98 Authorization header")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(h, "Nostr "))
	if err != nil {
		return nostr.PubKey{}, errors.New("bad NIP-98 header")
	}
	var e nostr.Event
	if err := e.UnmarshalJSON(raw); err != nil {
		return nostr.PubKey{}, errors.New("bad NIP-98 event")
	}
	if e.Kind != nostr.KindHTTPAuth {
		return nostr.PubKey{}, errors.New("NIP-98 event must be kind 27235")
	}
	if d := nostr.Now() - e.CreatedAt; d > 60 || d < -60 {
		return nostr.PubKey{}, errors.New("NIP-98 event too old or in the future")
	}
	if !e.VerifySignature() {
		return nostr.PubKey{}, errors.New("bad NIP-98 signature")
	}
	u := e.Tags.Find("u")
	m := e.Tags.Find("method")
	if u == nil || m == nil || !strings.EqualFold(m[1], r.Method) {
		return nostr.PubKey{}, errors.New("NIP-98 method does not match")
	}
	// the path decides, not the host: behind a proxy the host the client
	// signed is not the one this process sees
	pu, err := url.Parse(u[1])
	if err != nil || pu.Path != r.URL.Path || pu.RawQuery != r.URL.RawQuery {
		return nostr.PubKey{}, errors.New("NIP-98 url does not match")
	}
	if len(body) > 0 {
		sum := sha256.Sum256(body)
		p := e.Tags.Find("payload")
		if p == nil || p[1] != hex.EncodeToString(sum[:]) {
			return nostr.PubKey{}, errors.New("NIP-98 payload hash does not match the body")
		}
	}
	return e.PubKey, nil
}
