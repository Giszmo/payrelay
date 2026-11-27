// Seed: writes allow.txt (one paying user plus 100k filler pubkeys) and
// 20k kind-1 events into the LMDB store. Prints the paying user's secret key.
package main

import (
	"fmt"
	"os"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/lmdb"
)

func main() {
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)
	f, _ := os.Create("/work/carol/payrelay/allow.txt")
	fmt.Fprintln(f, pk.Hex())
	for i := 0; i < 100000; i++ {
		fmt.Fprintln(f, nostr.GetPublicKey(nostr.Generate()).Hex())
	}
	f.Close()

	db := &lmdb.LMDBBackend{Path: "/work/carol/payrelay/data"}
	os.MkdirAll(db.Path, 0o755)
	if err := db.Init(); err != nil {
		panic(err)
	}
	for i := 0; i < 20000; i++ {
		evt := nostr.Event{Kind: 1, CreatedAt: nostr.Now() - nostr.Timestamp(i), Content: fmt.Sprintf("note %d", i), Tags: nostr.Tags{}}
		evt.Sign(sk)
		if err := db.SaveEvent(evt); err != nil {
			panic(err)
		}
	}
	db.Close()
	fmt.Println(sk.Hex())
}
