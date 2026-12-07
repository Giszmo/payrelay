//go:build !js

package nostr

import (
	"context"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

// payrelay: a relay may send anything. A message the parsers cannot handle
// ends that connection and nothing else.
func TestMalformedMessageEndsTheConnectionNotTheProcess(t *testing.T) {
	for _, msg := range []string{
		`"EVENT""`,
		`["OK",`,
		`["OK","x"`,
		`["EVENT"`,
		`["EVENT","`,
		`["EOSE"`,
		`["CLOSED","`,
		`["NOTICE"`,
		`["AUTH"`,
		`["COUNT","`,
		`["EVENT","a",{"id":"`,
		`["EVENT","a",{"created_at":`,
		`["EVENT","a",{"pubkey":"ab`,
	} {
		ws := newWebsocketServer(func(conn *websocket.Conn) {
			websocket.Message.Send(conn, msg)
			var in string
			websocket.Message.Receive(conn, &in) // until the client is gone
		})
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		rl, err := RelayConnect(ctx, ws.URL, RelayOptions{})
		if err == nil {
			sub, err := rl.Subscribe(ctx, Filter{Kinds: []Kind{1}}, SubscriptionOptions{})
			if err == nil {
				select {
				case <-sub.EndOfStoredEvents:
				case <-sub.ClosedReason:
				case <-rl.Context().Done():
				case <-ctx.Done():
				}
			}
			rl.Close()
		}
		cancel()
		ws.Close()
	}
}
