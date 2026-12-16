package pay

import (
	"context"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
)

// descBackend remembers the last invoice description.
type descBackend struct {
	*Fake
	desc string
}

func (d *descBackend) Create(ctx context.Context, sats int64, desc, ext string, expiry time.Duration) (Invoice, error) {
	d.desc = desc
	return d.Fake.Create(ctx, sats, desc, ext, expiry)
}

func TestInvoiceNamesThePayer(t *testing.T) {
	b, f, _ := newBook(t)
	d := &descBackend{Fake: f}
	b.Backend = d
	pk := nostr.GetPublicKey(nostr.Generate())

	if _, err := b.Invoice(context.Background(), pk, 100, 100_000_000); err != nil {
		t.Fatal(err)
	}
	if want := "test: $0.10 prepaid for " + ShortNpub(pk); d.desc != want || strings.Contains(d.desc, pk.Hex()[:8]) {
		t.Errorf("without a name: %q, want %q", d.desc, want)
	}

	b.Name = func(context.Context, nostr.PubKey) string { return "  Alice‮\x07 in\n Wonderland " }
	if _, err := b.Invoice(context.Background(), pk, 200, 200_000_000); err != nil {
		t.Fatal(err)
	}
	if want := "test: $0.20 prepaid for Alice in Wonderland"; d.desc != want {
		t.Errorf("with a name: %q, want %q", d.desc, want)
	}

	// a lookup that hangs is cut off and falls back to the npub
	b.Name = func(ctx context.Context, _ nostr.PubKey) string { <-ctx.Done(); return "" }
	start := time.Now()
	if _, err := b.Invoice(context.Background(), pk, 300, 300*1000); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > NameTimeout+time.Second {
		t.Errorf("hanging lookup took %v", took)
	}
	if !strings.HasSuffix(d.desc, ShortNpub(pk)) {
		t.Errorf("after a hanging lookup: %q", d.desc)
	}
}

// A lookup that goes on after its context ended (the relay's does, while a
// lookup relay does not take the connection) must not use up the time the
// node has for the invoice: an invitation has 5 s for all of it.
func TestInvoiceDoesNotWaitForALookupThatIgnoresItsLimit(t *testing.T) {
	b, f, _ := newBook(t)
	d := &descBackend{Fake: f}
	b.Backend = d
	b.InvitePerMinute = 100
	pk := nostr.GetPublicKey(nostr.Generate())
	done := make(chan struct{})
	defer close(done)
	b.Name = func(context.Context, nostr.PubKey) string {
		select {
		case <-done:
		case <-time.After(7 * time.Second):
		}
		return "too late"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := b.InviteInvoice(ctx, pk, 300, 300*1000); err != nil {
		t.Fatalf("no invoice after %v: %v", time.Since(start), err)
	}
	if took := time.Since(start); took > NameTimeout+time.Second {
		t.Errorf("the invoice took %v", took)
	}
	if !strings.HasSuffix(d.desc, ShortNpub(pk)) {
		t.Errorf("description %q, want the short npub", d.desc)
	}
}

func TestCleanName(t *testing.T) {
	for in, want := range map[string]string{
		"Leo":                              "Leo",
		"​‮\x1b[31m":                       "[31m",
		"   ":                              "",
		"a\tb\r\nc":                        "a b c",
		strings.Repeat("ü", 40):            strings.Repeat("ü", 31) + "…",
		"🦣 Mammut":                         "🦣 Mammut",
		"padded" + strings.Repeat(" ", 40): "padded",
	} {
		if got := CleanName(in); got != want {
			t.Errorf("CleanName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProfileName(t *testing.T) {
	for content, want := range map[string]string{
		`{"name":"leo","display_name":"Leo W"}`: "Leo W",
		`{"name":"leo","display_name":" "}`:     "leo",
		`{"name":"leo"}`:                        "leo",
		`not json`:                              "",
	} {
		if got := ProfileName(nostr.Event{Kind: 0, Content: content}); got != want {
			t.Errorf("%s: %q, want %q", content, got, want)
		}
	}
}
