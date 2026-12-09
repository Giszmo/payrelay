// Package notify reaches members the way each one chose: nostr has no
// reliable DM, so the relay asks (on its member page) and keeps the answer.
// Methods: NIP-17 DM, NIP-04 DM, email, or none (the default).
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"mime"
	"net/mail"
	"net/smtp"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
	"fiatjaf.com/nostr/nip04"
	"fiatjaf.com/nostr/nip17"

	"github.com/Giszmo/payrelay/internal/billing"
)

// Pref is how one key wants to be told about its balance.
type Pref struct {
	Method string   `json:"method"`           // "nip17", "nip04", "email" or "none"
	Email  string   `json:"email,omitempty"`  // for "email"
	Relays []string `json:"relays,omitempty"` // extra relays for DMs, besides the key's own lists
}

func (p Pref) Validate() error {
	switch p.Method {
	case "none", "nip17", "nip04":
	case "email":
		if _, err := mail.ParseAddress(p.Email); err != nil || strings.ContainsAny(p.Email, "\r\n") {
			return fmt.Errorf("invalid email address")
		}
	default:
		return fmt.Errorf("method must be nip17, nip04, email or none")
	}
	if len(p.Relays) > 5 {
		return fmt.Errorf("at most 5 relays")
	}
	for _, r := range p.Relays {
		if !strings.HasPrefix(r, "wss://") || len(r) > 200 {
			return fmt.Errorf("relays must be wss:// URLs")
		}
	}
	return nil
}

// SMTP is the mail server for "email".
type SMTP struct {
	Addr     string // host:port, STARTTLS when offered
	User     string
	Password string
	From     string
}

// Notifier keeps the preferences (Path, saved on every change) and sends.
type Notifier struct {
	Path  string
	SK    nostr.SecretKey // the relay's key, signs DMs
	Mail  *SMTP           // nil: email is not offered
	Relay string          // display name
	// Local stores a DM on this relay too, where a member's client already
	// reads; nil skips it.
	Local func(nostr.Event)
	// Lookup relays to find a key's DM relays (kind 10050) and relay list
	// (kind 10002) on; Fallback when it has neither.
	Lookup, Fallback []string
	// Publish, when set, is how Tell sends a message to the relays a key
	// names, and it returns how many took it. Those relays are whatever a
	// stranger wrote into a list, so they want more care than the ones
	// members name.
	// Besides those that took it, it returns how many may hold it without
	// having said so.
	Publish func(ctx context.Context, relays []string, e nostr.Event) (took, unsure int)

	mu    sync.Mutex
	prefs map[string]Pref
}

func (n *Notifier) Load() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.prefs = map[string]Pref{}
	b, err := os.ReadFile(n.Path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, &n.prefs)
}

func (n *Notifier) Get(pk nostr.PubKey) Pref {
	n.mu.Lock()
	defer n.mu.Unlock()
	if p, ok := n.prefs[pk.Hex()]; ok {
		return p
	}
	return Pref{Method: "none"}
}

func (n *Notifier) Set(pk nostr.PubKey, p Pref) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if p.Method == "email" && n.Mail == nil {
		return errors.New("this relay does not send email")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.prefs == nil {
		n.prefs = map[string]Pref{}
	}
	n.prefs[pk.Hex()] = p
	b, err := json.MarshalIndent(n.prefs, "", " ")
	if err != nil {
		return err
	}
	return billing.WriteAtomic(n.Path, b)
}

// Send tells pk text the way it chose, in the background. It logs failures:
// a notification is best effort, never a reason to stop billing.
func (n *Notifier) Send(pk nostr.PubKey, subject, text string) {
	n.send(pk, n.Get(pk), subject, text)
}

// Greet tells a new member text, once, and reports whether anything was
// sent. A member that said how it wants to be notified hears it that way,
// or not at all if it said "none". One that never said gets a NIP-17 DM: it
// has not been to the member page's settings (it may have paid an invitation
// inside its client), and the message is about the one step that makes its
// payment useful, which nothing else would tell it.
func (n *Notifier) Greet(pk nostr.PubKey, subject, text string) bool {
	n.mu.Lock()
	p, chose := n.prefs[pk.Hex()]
	n.mu.Unlock()
	if !chose {
		p = Pref{Method: "nip17"}
	}
	return n.send(pk, p, subject, text)
}

// Refuses reports whether pk chose not to be notified at all.
func (n *Notifier) Refuses(pk nostr.PubKey) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	p, chose := n.prefs[pk.Hex()]
	return chose && p.Method == "none"
}

// Tell sends text as a NIP-17 DM to a key that is no member, and waits for
// it. It reports how many relays besides this one took the message, and how
// many more may hold it without having said so. inbox are relays the key
// reads on, used besides its DM relays. A key that chose not to be notified
// ("none") hears nothing (0, 0, nil); any other choice of its own counts
// only for the relays it named, and the message stays a NIP-17 DM, sent
// through Publish when that is set. A copy is kept here only once another
// relay took it. ready, when set, is called once everything is prepared and
// right before the message leaves: an error from it calls the sending off.
func (n *Notifier) Tell(ctx context.Context, pk nostr.PubKey, inbox []string, text string, ready func() error) (took, unsure int, err error) {
	if n.Refuses(pk) {
		return 0, 0, nil
	}
	n.mu.Lock()
	p := n.prefs[pk.Hex()]
	n.mu.Unlock()
	pool := nostr.NewPool()
	defer pool.Close("done")
	// the lookup gets a part of the time, so that a relay that never
	// finishes its answer leaves some for sending
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	relays := nip17.GetDMRelays(lctx, pk, pool, n.Lookup)
	cancel()
	if len(relays) == 0 {
		relays = n.Fallback
	}
	relays = append(append(slices.Clone(relays), inbox...), p.Relays...)
	_, wrap, err := nip17.PrepareMessage(ctx, text, nil, keyer.NewPlainKeySigner(n.SK), pk, nil)
	if err != nil {
		return 0, 0, err
	}
	if ready != nil {
		if err := ready(); err != nil {
			return 0, 0, err
		}
	}
	if n.Publish != nil {
		took, unsure = n.Publish(ctx, relays, wrap)
	} else {
		for res := range pool.PublishMany(ctx, relays, wrap) {
			if res.Error == nil {
				took++
			} else {
				unsure++ // this client does not say why: the relay may hold it
			}
		}
	}
	if took > 0 && n.Local != nil {
		n.Local(wrap)
	}
	return took, unsure, nil
}

func (n *Notifier) send(pk nostr.PubKey, p Pref, subject, text string) bool {
	if p.Method == "none" {
		return false
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		var err error
		switch p.Method {
		case "nip17":
			err = n.dm17(ctx, pk, p, text)
		case "nip04":
			err = n.dm04(ctx, pk, p, text)
		case "email":
			err = n.email(p.Email, subject, text)
		}
		if err != nil {
			log.Printf("notify %s via %s: %v", pk.Hex(), p.Method, err)
		} else {
			log.Printf("notify %s via %s: %s", pk.Hex(), p.Method, subject)
		}
	}()
	return true
}

func (n *Notifier) dm17(ctx context.Context, pk nostr.PubKey, p Pref, text string) error {
	pool := nostr.NewPool()
	defer pool.Close("done")
	relays := nip17.GetDMRelays(ctx, pk, pool, n.Lookup)
	if len(relays) == 0 {
		relays = n.Fallback
	}
	relays = append(relays, p.Relays...)
	_, wrap, err := nip17.PrepareMessage(ctx, text, nil, keyer.NewPlainKeySigner(n.SK), pk, nil)
	if err != nil {
		return err
	}
	return n.publish(ctx, pool, relays, wrap)
}

func (n *Notifier) dm04(ctx context.Context, pk nostr.PubKey, p Pref, text string) error {
	shared, err := nip04.ComputeSharedSecret(pk, n.SK)
	if err != nil {
		return err
	}
	ct, err := nip04.Encrypt(text, shared)
	if err != nil {
		return err
	}
	e := nostr.Event{Kind: 4, CreatedAt: nostr.Now(), Content: ct, Tags: nostr.Tags{{"p", pk.Hex()}}}
	if err := e.Sign(n.SK); err != nil {
		return err
	}
	pool := nostr.NewPool()
	defer pool.Close("done")
	return n.publish(ctx, pool, append(n.readRelays(ctx, pool, pk), p.Relays...), e)
}

// readRelays are the key's read (inbox) relays from its kind 10002.
func (n *Notifier) readRelays(ctx context.Context, pool *nostr.Pool, pk nostr.PubKey) []string {
	var out []string
	re := pool.QuerySingle(ctx, n.Lookup, nostr.Filter{Kinds: []nostr.Kind{10002}, Authors: []nostr.PubKey{pk}}, nostr.SubscriptionOptions{})
	if re != nil {
		for _, t := range re.Tags {
			if len(t) >= 2 && t[0] == "r" && (len(t) == 2 || t[2] == "read") {
				out = append(out, t[1])
			}
		}
	}
	if len(out) == 0 {
		out = n.Fallback
	}
	return out
}

func (n *Notifier) publish(ctx context.Context, pool *nostr.Pool, relays []string, e nostr.Event) error {
	if n.Local != nil {
		n.Local(e)
	}
	ok := false
	for res := range pool.PublishMany(ctx, relays, e) {
		if res.Error == nil {
			ok = true
		}
	}
	if !ok && n.Local == nil {
		return fmt.Errorf("no relay of %v took it", relays)
	}
	return nil
}

func (n *Notifier) email(to, subject, text string) error {
	if n.Mail == nil {
		return errors.New("no SMTP server configured")
	}
	m := n.Mail
	host := m.Addr
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	var auth smtp.Auth
	if m.User != "" {
		auth = smtp.PlainAuth("", m.User, m.Password, host)
	}
	msg := "From: " + m.From + "\r\nTo: " + to + "\r\nSubject: " + mime.QEncoding.Encode("utf-8", subject) +
		"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + strings.ReplaceAll(text, "\n", "\r\n") + "\r\n"
	from := m.From
	if a, err := mail.ParseAddress(m.From); err == nil {
		from = a.Address // "Relay <relay@example>" in the header, the bare address in MAIL FROM
	}
	return smtp.SendMail(m.Addr, auth, from, []string{to}, []byte(msg))
}
