package watch

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	ws "github.com/coder/websocket"

	"github.com/Giszmo/payrelay/internal/relaylist"
)

// The relays are asked with a few lines of our own, like relay lists are
// (internal/relaylist/wire.go says why): one connection per question, read
// to the end by one loop, every message bounded, every event decoded
// strictly. A relay that asks who is reading gets an AUTH signed by the
// relay's key, since some hand out gift wraps only to the key they are for.

const (
	// inboxMessage is the largest message read while asking for messages,
	// notes and reports: an event larger than that is nothing a person
	// wrote to the relay.
	inboxMessage = 128 << 10
	// mutesMessage is the same for mute lists, which grow long.
	mutesMessage = 1 << 20
	// maxChallenge bounds the AUTH challenge a relay may send.
	maxChallenge = 256
)

// answer is what one relay sent to one question.
type answer struct {
	url    string
	events []nostr.Event
	// ok: the relay said that was all.
	ok bool
	// more: it sent more than is kept, or something that could not be
	// read: an event may be missing.
	more bool
}

// client makes the connections: no redirects, no proxy from the
// environment, nothing kept for later.
var client = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport: &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		DisableKeepAlives:   true,
	},
}

// ask puts one question to one relay and reads the answer to its end, for
// as long as ctx allows. No more than keep events are taken and no message
// larger than limit bytes is read.
func (w *Watcher) ask(ctx context.Context, url string, filters []nostr.Filter, limit int64, keep int) (a answer) {
	a.url = url
	defer func() {
		if recover() != nil { // a relay's answer is never worth the relay
			a.ok, a.more = false, true
		}
	}()
	conn, resp, err := ws.Dial(ctx, url, &ws.DialOptions{HTTPClient: client, HTTPHeader: http.Header{"User-Agent": {"payrelay"}}})
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err != nil {
		return a
	}
	defer conn.CloseNow()
	conn.SetReadLimit(limit)
	req := func(sub string) bool {
		msg := []any{"REQ", sub}
		for _, f := range filters {
			msg = append(msg, f)
		}
		b, err := json.Marshal(msg)
		return err == nil && conn.Write(ctx, ws.MessageText, b) == nil
	}
	// The question goes out as "w1". A relay that sends a challenge gets
	// an AUTH and, once it took that, the question again as "w2": what it
	// held back from a stranger it may hand to the key. Events count from
	// both, the end only from the one that is current.
	sub := "w1"
	if !req(sub) {
		return a
	}
	var (
		authID   string // id of the AUTH event that went out
		authDone bool   // the relay answered it
		ended    bool   // w1 ended (EOSE) while the AUTH was not answered
		refused  bool   // w1 was closed for want of an AUTH
	)
	for {
		kind, msg, err := conn.Read(ctx)
		if err != nil {
			return a // hung up, too slow or a message too big: not the end
		}
		if kind != ws.MessageText {
			a.more = true
			continue
		}
		var parts []json.RawMessage
		var label, id string
		if json.Unmarshal(msg, &parts) != nil || len(parts) < 2 || json.Unmarshal(parts[0], &label) != nil {
			a.more = true
			continue
		}
		switch label {
		case "AUTH":
			var challenge string
			if w.Sign == nil || authID != "" || json.Unmarshal(parts[1], &challenge) != nil || challenge == "" || len(challenge) > maxChallenge {
				continue
			}
			e := nostr.Event{Kind: 22242, CreatedAt: nostr.Timestamp(w.now().Unix()),
				Tags: nostr.Tags{{"relay", url}, {"challenge", challenge}}}
			if w.Sign(&e) != nil {
				continue
			}
			b, err := json.Marshal([]any{"AUTH", e})
			if err != nil || conn.Write(ctx, ws.MessageText, b) != nil {
				return a
			}
			authID = e.ID.Hex()
			continue
		case "OK":
			var took bool
			if authID == "" || authDone || json.Unmarshal(parts[1], &id) != nil || id != authID {
				continue
			}
			authDone = true
			if len(parts) >= 3 && json.Unmarshal(parts[2], &took) == nil && took {
				sub = "w2"
				if !req(sub) {
					return a
				}
				continue
			}
			// the relay does not want our AUTH: what w1 gave is all
			if ended {
				a.ok = true
			}
			if ended || refused {
				return a
			}
			continue
		case "EVENT", "EOSE", "CLOSED":
		default:
			continue // NOTICE and whatever else a relay says besides
		}
		if json.Unmarshal(parts[1], &id) != nil {
			a.more = true
			continue
		}
		if id != "w1" && id != "w2" {
			continue
		}
		switch label {
		case "EVENT":
			if len(parts) < 3 {
				a.more = true
				continue
			}
			if len(a.events) >= keep {
				a.more = true
				return a // it sends more than was asked for: enough of it
			}
			e, err := relaylist.Decode(parts[2])
			if err != nil {
				a.more = true
				continue
			}
			a.events = append(a.events, e)
		case "EOSE":
			if id != sub {
				continue
			}
			if sub == "w1" && authID != "" && !authDone {
				ended = true // the answer to our AUTH decides whether to ask again
				continue
			}
			a.ok = true
			return a
		case "CLOSED":
			if id != sub {
				continue
			}
			var why string
			if len(parts) >= 3 {
				_ = json.Unmarshal(parts[2], &why)
			}
			if sub == "w1" && w.Sign != nil && !authDone && strings.Contains(why, "auth-required") {
				refused = true // the challenge, or the answer to our AUTH, is still to come
				continue
			}
			return a // refused: it may hold what it did not send
		}
	}
}
