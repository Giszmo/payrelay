// authprobe connects to a relay, answers its AUTH challenge with a key (a
// fresh one by default), sends a REQ and an event, and prints every message
// the relay sends back, raw. Used to see what paid relays tell a non-member.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip42"
)

func main() {
	url := flag.String("url", "wss://inbox.nostr.wine", "relay")
	skHex := flag.String("sec", "", "secret key hex (default: fresh)")
	reqKind := flag.Int("kind", 1, "kind to REQ (4 and 1059 add a #p for the key)")
	write := flag.Bool("write", false, "publish a kind 1 before AUTH too")
	wait := flag.Duration("wait", 8*time.Second, "how long to listen")
	flag.Parse()
	sk := nostr.Generate()
	if *skHex != "" {
		var err error
		if sk, err = nostr.SecretKeyFromHex(*skHex); err != nil {
			log.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), *wait)
	defer cancel()
	c, _, err := websocket.Dial(ctx, *url, &websocket.DialOptions{HTTPHeader: http.Header{"User-Agent": {"Mozilla/5.0 (Linux; Android 14) Amethyst"}, "Origin": {"https://amethyst.social"}}})
	if err != nil {
		log.Fatal(err)
	}
	c.SetReadLimit(1 << 22)
	send := func(v any) {
		b, _ := v.(interface{ MarshalJSON() ([]byte, error) }).MarshalJSON()
		fmt.Printf(">> %s\n", b)
		c.Write(ctx, websocket.MessageText, b)
	}
	kind := nostr.Kind(*reqKind)
	f := nostr.Filter{Kinds: []nostr.Kind{kind}, Limit: 1}
	if kind == 1059 || kind == 4 {
		f.Tags = nostr.TagMap{"p": {sk.Public().Hex()}}
	}
	req := nostr.ReqEnvelope{SubscriptionID: "p", Filters: []nostr.Filter{f}}
	send(req)
	if *write {
		e := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: "probe"}
		e.Sign(sk)
		send(nostr.EventEnvelope{Event: e})
	}
	authed := false
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			fmt.Println("end:", err)
			return
		}
		fmt.Printf("<< %.600s\n", b)
		env, _ := nostr.ParseMessage(string(b))
		if a, ok := env.(*nostr.AuthEnvelope); ok && a.Challenge != nil && !authed {
			authed = true
			evt := nip42.CreateUnsignedAuthEvent(*a.Challenge, sk.Public(), *url)
			evt.Sign(sk)
			send(nostr.AuthEnvelope{Event: evt})
			time.Sleep(500 * time.Millisecond)
			e := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: "probe"}
			e.Sign(sk)
			send(nostr.EventEnvelope{Event: e})
			send(req)
		}
	}
}
