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

	if _, err := b.Invoice(context.Background(), pk, 100); err != nil {
		t.Fatal(err)
	}
	if want := "test: 100 sats prepaid for " + ShortNpub(pk); d.desc != want || strings.Contains(d.desc, pk.Hex()[:8]) {
		t.Errorf("without a name: %q, want %q", d.desc, want)
	}

	b.Name = func(context.Context, nostr.PubKey) string { return "  Alice‮\x07 in\n Wonderland " }
	if _, err := b.Invoice(context.Background(), pk, 200); err != nil {
		t.Fatal(err)
	}
	if want := "test: 200 sats prepaid for Alice in Wonderland"; d.desc != want {
		t.Errorf("with a name: %q, want %q", d.desc, want)
	}

	// a lookup that hangs is cut off and falls back to the npub
	b.Name = func(ctx context.Context, _ nostr.PubKey) string { <-ctx.Done(); return "" }
	start := time.Now()
	if _, err := b.Invoice(context.Background(), pk, 300); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > NameTimeout+time.Second {
		t.Errorf("hanging lookup took %v", took)
	}
	if !strings.HasSuffix(d.desc, ShortNpub(pk)) {
		t.Errorf("after a hanging lookup: %q", d.desc)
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
