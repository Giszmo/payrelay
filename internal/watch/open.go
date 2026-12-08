package watch

import (
	"encoding/json"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip04"
	"fiatjaf.com/nostr/nip44"

	"github.com/Giszmo/payrelay/internal/relaylist"
)

// Keyed gives a Watcher what needs the relay's secret key: opening the
// private messages sent to it, and signing the AUTH a relay asks for.
func (w *Watcher) Keyed(sk nostr.SecretKey) {
	w.Key = sk.Public()
	w.Open = func(wrap nostr.Event) (nostr.PubKey, string, bool) { return unwrap(sk, wrap) }
	w.Open4 = func(e nostr.Event) (string, bool) { return open4(sk, e) }
	w.Sign = func(e *nostr.Event) error { return e.Sign(sk) }
}

// rumor is the unsigned message inside a seal.
type rumor struct {
	PubKey  string `json:"pubkey"`
	Kind    int    `json:"kind"`
	Content string `json:"content"`
}

// unwrap opens a gift wrap (NIP-59) sent to sk and returns who wrote the
// message in it and what it says. Who wrote it is the key that signed the
// seal, and that alone: the message inside is unsigned, so one that names
// another key as its author is somebody speaking in another's name, and is
// dropped. Only chat messages (kind 14) and file messages (kind 15) count.
func unwrap(sk nostr.SecretKey, wrap nostr.Event) (from nostr.PubKey, text string, ok bool) {
	defer func() {
		if recover() != nil { // whatever a stranger packed in there
			ok = false
		}
	}()
	if wrap.Kind != nostr.KindGiftWrap {
		return from, "", false
	}
	key, err := nip44.GenerateConversationKey(wrap.PubKey, sk)
	if err != nil {
		return from, "", false
	}
	inner, err := nip44.Decrypt(wrap.Content, key)
	if err != nil {
		return from, "", false
	}
	seal, err := relaylist.Decode(json.RawMessage(inner))
	if err != nil || seal.Kind != nostr.KindSeal || !seal.CheckID() || !seal.VerifySignature() {
		return from, "", false
	}
	if key, err = nip44.GenerateConversationKey(seal.PubKey, sk); err != nil {
		return from, "", false
	}
	if inner, err = nip44.Decrypt(seal.Content, key); err != nil {
		return from, "", false
	}
	var r rumor
	if json.Unmarshal([]byte(inner), &r) != nil {
		return from, "", false
	}
	author, err := nostr.PubKeyFromHex(r.PubKey)
	if err != nil || author != seal.PubKey {
		return from, "", false
	}
	switch r.Kind {
	case 14:
		return author, r.Content, true
	case 15:
		return author, "file: " + r.Content, true
	}
	return from, "", false
}

// open4 reads an old-style private message (NIP-04) sent to sk. Its author
// is the key that signed the event.
func open4(sk nostr.SecretKey, e nostr.Event) (text string, ok bool) {
	defer func() {
		if recover() != nil { // the library panics on a ciphertext of odd length
			ok = false
		}
	}()
	secret, err := nip04.ComputeSharedSecret(e.PubKey, sk)
	if err != nil {
		return "", false
	}
	text, err = nip04.Decrypt(e.Content, secret)
	return text, err == nil
}
