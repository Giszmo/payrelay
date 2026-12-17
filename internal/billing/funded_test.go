package billing

import (
	"testing"
	"time"
)

func TestFundedKeysAreTheMembersWithABalance(t *testing.T) {
	l, now := newTestLedger()
	paid, old, sponsored, out := key(), key(), key(), key()
	l.Credit(paid, 5*PerUSD)
	l.Credit(out, PerUSD)
	// one that paid long ago: the ledger keeps payments for Period only
	l.Credit(old, PerUSD)
	l.mu.Lock()
	l.accounts[old].Payments = Days{}
	l.accounts[out].Balance = 0
	l.accountLocked(sponsored) // an account, and nothing in it
	l.mu.Unlock()
	*now = now.Add(3 * 24 * time.Hour)

	got := map[string]time.Time{}
	for _, p := range l.FundedKeys() {
		got[p.Key.Hex()] = p.LastPaid
	}
	if len(got) != 2 {
		t.Fatalf("%d keys, want the two with a balance", len(got))
	}
	// the end of the day of the payment, so that nothing counted from it starts early
	want := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	if at, ok := got[paid.Hex()]; !ok || !at.Equal(want) {
		t.Errorf("last payment of the key that paid on 2026-11-27: %v, want %v", at, want)
	}
	if at, ok := got[old.Hex()]; !ok || !at.IsZero() {
		t.Errorf("last payment of the key that paid long ago: %v (%v), want none", at, ok)
	}
}
