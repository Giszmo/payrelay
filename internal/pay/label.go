package pay

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"
)

// NameTimeout caps the profile lookup an invoice waits for.
const NameTimeout = 2 * time.Second

// maxName is the most runes of a profile name an invoice shows.
const maxName = 32

// label names pk in an invoice description: its profile name, cleaned up,
// or a short npub when it has none or the lookup is not done in time. The
// lookup is not trusted to stop when its context ends: the relay's waits for
// every lookup relay it has to connect to first, for up to 7 s each, and
// that time would come off what the node has to make the invoice.
func (b *Book) label(ctx context.Context, pk nostr.PubKey) string {
	if b.Name != nil {
		ctx, cancel := context.WithTimeout(ctx, NameTimeout)
		defer cancel()
		name := make(chan string, 1)
		go func() { name <- CleanName(b.Name(ctx, pk)) }()
		select {
		case n := <-name:
			if n != "" {
				return n
			}
		case <-ctx.Done():
		}
	}
	return ShortNpub(pk)
}

// CleanName keeps a profile name's printable characters (no control, format
// or bidi characters, which a wallet could render misleadingly), collapses
// whitespace and cuts it to maxName runes.
func CleanName(s string) string {
	var out []rune
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			space = len(out) > 0
			continue
		}
		if !unicode.IsPrint(r) {
			continue
		}
		if space {
			out = append(out, ' ')
			space = false
		}
		out = append(out, r)
	}
	if len(out) > maxName {
		out = append([]rune(strings.TrimSpace(string(out[:maxName-1]))), '…')
	}
	return string(out)
}

// ShortNpub is pk's npub as npub1abcd…wxyz.
func ShortNpub(pk nostr.PubKey) string {
	n := nip19.EncodeNpub(pk)
	return n[:9] + "…" + n[len(n)-4:]
}

// ProfileName is a kind 0's display_name, or its name when that is empty.
func ProfileName(e nostr.Event) string {
	var p struct {
		Name        string `json:"name"`
		DisplayName string `json:"display_name"`
	}
	if json.Unmarshal([]byte(e.Content), &p) != nil {
		return ""
	}
	if CleanName(p.DisplayName) != "" {
		return p.DisplayName
	}
	return p.Name
}
