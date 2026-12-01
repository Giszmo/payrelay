package pay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Fake is a backend for tests and demos: its invoices are not payable, and
// Settle marks one paid and pushes it like phoenixd's websocket would.
type Fake struct {
	mu      sync.Mutex
	paid    map[string]bool
	known   map[string]int64
	watches []func(string)
	refuse  string
}

// Refuse makes Receivable refuse every payment with why, as a node without
// capacity would; "" lets payments in again.
func (f *Fake) Refuse(why string) {
	f.mu.Lock()
	f.refuse = why
	f.mu.Unlock()
}

func (f *Fake) Receivable(context.Context, int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refuse != "" {
		return errors.New(f.refuse)
	}
	return nil
}

func (f *Fake) Create(_ context.Context, sats int64, _, _ string, expiry time.Duration) (Invoice, error) {
	b := make([]byte, 32)
	rand.Read(b)
	h := hex.EncodeToString(b)
	f.mu.Lock()
	if f.known == nil {
		f.known, f.paid = map[string]int64{}, map[string]bool{}
	}
	f.known[h] = sats
	f.mu.Unlock()
	return Invoice{Bolt11: fmt.Sprintf("lnbcfake%dn1%s", sats, h[:20]), Hash: h, Sats: sats, Expires: time.Now().Add(expiry)}, nil
}

func (f *Fake) Lookup(_ context.Context, hash string) (bool, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paid[hash] {
		return true, f.known[hash], nil
	}
	return false, 0, nil
}

func (f *Fake) Watch(ctx context.Context, paid func(string)) error {
	f.mu.Lock()
	f.watches = append(f.watches, paid)
	f.mu.Unlock()
	<-ctx.Done()
	return ctx.Err()
}

// Settle pays the invoice and pushes the payment to watchers.
func (f *Fake) Settle(hash string) bool {
	f.mu.Lock()
	if _, ok := f.known[hash]; !ok {
		f.mu.Unlock()
		return false
	}
	f.paid[hash] = true
	ws := append([]func(string){}, f.watches...)
	f.mu.Unlock()
	for _, w := range ws {
		w(hash)
	}
	return true
}
