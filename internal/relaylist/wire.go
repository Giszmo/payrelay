package relaylist

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"time"

	"fiatjaf.com/nostr"
	ws "github.com/coder/websocket"
)

// This file talks to relays with a few lines of its own instead of the
// nostr library's client. The library is made for reading feeds: it drops
// an event it cannot parse or verify without a word, may hand over the end
// of an answer while an event of it is still on its way, and a malformed
// message can take the whole process down. Here every one of those would
// let an older relay list pass for the newest. So: one connection per
// question, read to the end by one loop, and whatever cannot be read is
// said so (reply.odd).

// maxMessage is the largest message read from a relay: four times the
// largest list that is kept. A larger one ends the connection, and the
// relay has not answered.
const maxMessage = 4 * maxBytes

// reply is what one relay sent to one question.
type reply struct {
	url    string
	events []nostr.Event
	// ok: the relay said that was all (EOSE), on a connection that was
	// read without loss up to there.
	ok bool
	// odd: something came that could not be read, or more than was kept:
	// an event may be missing from events.
	odd bool
}

// public reports whether ip is an address out on the internet.
func public(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		switch {
		case v4[0] == 0, v4[0] >= 240: // "this network", reserved, broadcast
		case v4[0] == 100 && v4[1]&0xc0 == 64: // shared address space
		case v4[0] == 192 && v4[1] == 0 && v4[2] == 0: // protocol assignments
		case v4[0] == 198 && v4[1]&0xfe == 18: // benchmarking
		default:
			return true
		}
		return false
	}
	for _, inside := range notPublic6 {
		if inside.Contains(ip) {
			return false
		}
	}
	return true
}

// notPublic6 are IPv6 ranges that lead somewhere else than they say: into
// IPv4 through a translator or tunnel, where the address inside was not
// checked, or to site-local addresses.
var notPublic6 = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"::/96", "64:ff9b::/96", "64:ff9b:1::/48", "2002::/16", "2001::/32", "fec0::/10"} {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic(err)
		}
		out = append(out, n)
	}
	return out
}()

// guard refuses a connection to an address that is not public. It runs on
// the address actually connected to, after the name was resolved, so a name
// that resolves to something else the second time gets nowhere.
func guard(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !public(ip) {
		return fmt.Errorf("%s is not a public address", host)
	}
	return nil
}

// client makes the connections. A relay that answers with a redirect has
// not answered: followed, it could lead to an address inside our own
// network. No proxy from the environment, no connection kept for later.
func client(control func(string, string, syscall.RawConn) error) *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second, Control: control}).DialContext,
			TLSHandshakeTimeout: 5 * time.Second,
			DisableKeepAlives:   true,
		},
	}
}

var (
	guarded   = client(guard) // for relays named in somebody's list
	unguarded = client(nil)   // for the lookup relays the operator chose, and tests
)

func (f *Finder) dial(ctx context.Context, own bool, u string) (*ws.Conn, error) {
	c := unguarded
	if own && !f.Private {
		c = guarded
	}
	conn, resp, err := ws.Dial(ctx, u, &ws.DialOptions{HTTPClient: c, HTTPHeader: http.Header{"User-Agent": {"payrelay"}}})
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(maxMessage)
	return conn, nil
}

// wireEvent is an event as a relay sends it, decoded strictly: a number
// written as 2e3 or a tag that is no list of strings is an error, not
// something to make the best of.
type wireEvent struct {
	ID        string          `json:"id"`
	PubKey    string          `json:"pubkey"`
	CreatedAt json.RawMessage `json:"created_at"` // raw: a json.Number would take "2000" in quotes
	Kind      json.RawMessage `json:"kind"`
	Tags      [][]string      `json:"tags"`
	Content   string          `json:"content"`
	Sig       string          `json:"sig"`
}

func decode(raw json.RawMessage) (nostr.Event, error) {
	var w wireEvent
	var e nostr.Event
	if err := json.Unmarshal(raw, &w); err != nil {
		return e, err
	}
	at, err := strconv.ParseUint(string(w.CreatedAt), 10, 62) // digits only: no sign, no quotes, no 2e3
	if err != nil {
		return e, errors.New("created_at is no whole number")
	}
	kind, err := strconv.ParseUint(string(w.Kind), 10, 16)
	if err != nil {
		return e, errors.New("kind is no whole number up to 65535")
	}
	if e.ID, err = nostr.IDFromHex(w.ID); err != nil {
		return e, err
	}
	if e.PubKey, err = nostr.PubKeyFromHex(w.PubKey); err != nil {
		return e, err
	}
	sig, err := hex.DecodeString(w.Sig)
	if err != nil || len(sig) != len(e.Sig) {
		return e, errors.New("sig is not 64 bytes of hex")
	}
	copy(e.Sig[:], sig)
	e.CreatedAt, e.Kind, e.Content = nostr.Timestamp(at), nostr.Kind(kind), w.Content
	e.Tags = make(nostr.Tags, len(w.Tags))
	for i, t := range w.Tags {
		if t == nil {
			return e, errors.New("a tag is no list")
		}
		e.Tags[i] = t
	}
	return e, nil
}

// query asks one relay one question and reads its answer to the end.
func (f *Finder) query(ctx context.Context, own bool, u string, filter nostr.Filter, keep int) (r reply) {
	r.url = u
	defer func() {
		if recover() != nil { // nothing here should, and a lookup must never end the relay
			r.ok, r.odd = false, true
		}
	}()
	conn, err := f.dial(ctx, own, u)
	if err != nil {
		return r
	}
	defer conn.CloseNow()
	const sub = "list"
	req, err := json.Marshal([]any{"REQ", sub, filter})
	if err != nil {
		return r
	}
	if err := conn.Write(ctx, ws.MessageText, req); err != nil {
		return r
	}
	for {
		kind, msg, err := conn.Read(ctx)
		if err != nil {
			return r // hung up, too slow or a message too big: not the end
		}
		if kind != ws.MessageText {
			r.odd = true
			continue
		}
		var parts []json.RawMessage
		var label, id string
		if json.Unmarshal(msg, &parts) != nil || len(parts) < 1 || json.Unmarshal(parts[0], &label) != nil {
			r.odd = true
			continue
		}
		if label != "EVENT" && label != "EOSE" && label != "CLOSED" {
			continue // NOTICE, AUTH and whatever else a relay says besides
		}
		if len(parts) < 2 || json.Unmarshal(parts[1], &id) != nil {
			r.odd = true
			continue
		}
		if id != sub {
			continue
		}
		switch label {
		case "EOSE":
			r.ok = true
			return r
		case "CLOSED":
			return r // refused: it may hold what it did not send
		case "EVENT":
			if len(parts) < 3 {
				r.odd = true
				continue
			}
			e, err := decode(parts[2])
			if err != nil || len(r.events) >= keep {
				r.odd = true
				continue
			}
			r.events = append(r.events, e)
		}
	}
}

// send publishes e to one relay and reports whether the relay said it
// took it.
func (f *Finder) send(ctx context.Context, own bool, u string, e nostr.Event) bool {
	took, _ := f.sendTo(ctx, own, u, e)
	return took
}

// sendTo is send, and it tells apart the two ways of not hearing that a
// relay took e: unsure is true when e went out and no answer came, so the
// relay may hold it; false when it cannot (never connected, could not be
// written to, or the relay said no).
func (f *Finder) sendTo(ctx context.Context, own bool, u string, e nostr.Event) (took, unsure bool) {
	wrote := false
	defer func() {
		if recover() != nil {
			took, unsure = false, wrote
		}
	}()
	conn, err := f.dial(ctx, own, u)
	if err != nil {
		return false, false
	}
	defer conn.CloseNow()
	msg, err := json.Marshal([]any{"EVENT", e})
	if err != nil {
		return false, false
	}
	if err := conn.Write(ctx, ws.MessageText, msg); err != nil {
		// a write that failed half-way may have reached the relay whole
		return false, true
	}
	wrote = true
	for {
		_, msg, err := conn.Read(ctx)
		if err != nil {
			return false, true
		}
		var parts []json.RawMessage
		var label, id string
		var ok bool
		if json.Unmarshal(msg, &parts) != nil || len(parts) < 3 || json.Unmarshal(parts[0], &label) != nil || label != "OK" {
			continue
		}
		if json.Unmarshal(parts[1], &id) != nil || id != e.ID.Hex() {
			continue
		}
		if json.Unmarshal(parts[2], &ok) != nil {
			return false, true // an answer nobody can read: it may have taken it
		}
		return ok, false
	}
}
