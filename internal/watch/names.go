package watch

import (
	"context"
	"log"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/pay"
)

const (
	// nameWait is how long a message to the admin waits for the profile
	// names of the keys it spells out, all of them together.
	nameWait = 5 * time.Second
	// nameKeep is how long a name that was found is used without asking
	// again, maxNames how many are kept.
	nameKeep = 24 * time.Hour
	maxNames = 1000
	// maxLooking bounds the lookups that have not come back: a lookup that
	// never returns is not started a second time, and past this many
	// nobody is looked up until some return.
	maxLooking = 50
)

// named is a profile name that was found, cleaned, and when.
type named struct {
	name string
	at   time.Time
}

func (w *Watcher) nameWait() time.Duration {
	if w.NameWait > 0 {
		return w.NameWait
	}
	return nameWait
}

// spelled are the items one message to the admin spells out, in its order:
// see Item.rank.
func spelled(items []Item) []Item {
	items = slices.Clone(items)
	sort.SliceStable(items, func(i, j int) bool { return items[i].rank() < items[j].rank() })
	return items[:min(len(items), alertItems)]
}

// names looks up the profile names of the keys a message about items spells
// out, by hex key, cleaned: all at once, and for no longer than nameWait
// together. A key that has no profile, or whose lookup did not come back
// in time, is not in the answer; a name that comes late is kept for the
// next message.
func (w *Watcher) names(items []Item) map[string]string {
	out := map[string]string{}
	if w.Name == nil {
		return out
	}
	type res struct{ hex, name string }
	ch := make(chan res, alertItems) // room for all: a late lookup never blocks
	ctx, cancel := context.WithTimeout(context.Background(), w.nameWait())
	defer cancel()
	now := time.Now()
	n := 0
	// the lock is held for the whole loop, so a key that comes twice finds
	// its lookup on its way and is not asked for twice
	w.nameMu.Lock()
	for _, it := range spelled(items) {
		if c, ok := w.named[it.From]; ok && now.Sub(c.at) < nameKeep {
			out[it.From] = c.name
			continue
		}
		pk, err := nostr.PubKeyFromHex(it.From)
		if err != nil || w.looking[it.From] || len(w.looking) >= maxLooking {
			continue
		}
		if w.looking == nil {
			w.looking = map[string]bool{}
		}
		w.looking[it.From] = true
		n++
		go func(hex string) {
			name := ""
			defer func() {
				if r := recover(); r != nil {
					log.Printf("watch: name of %s: %v", hex, r)
				}
				w.nameMu.Lock()
				delete(w.looking, hex)
				if name != "" {
					if w.named == nil || len(w.named) >= maxNames {
						w.named = map[string]named{}
					}
					w.named[hex] = named{name, time.Now()}
				}
				w.nameMu.Unlock()
				ch <- res{hex, name}
			}()
			name = cleanName(w.Name(ctx, pk))
		}(it.From)
	}
	w.nameMu.Unlock()
	for ; n > 0; n-- {
		select {
		case r := <-ch:
			if r.name != "" {
				out[r.hex] = r.name
			}
		case <-ctx.Done():
			return out
		}
	}
	return out
}

// cleanName is a profile name as a message may show it between double
// quotes: printable characters only, no line breaks, cut short
// (pay.CleanName), and every kind of quotation mark made a plain
// apostrophe, so that no name can end its own quotes and go on in the
// relay's words.
func cleanName(s string) string {
	s = pay.CleanName(strings.ToValidUTF8(s, ""))
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Quotation_Mark, r) {
			return '\''
		}
		return r
	}, s)
}

// short is a key the way the admin reads it when it has no profile name:
// npub1abcd…wxyz.
func short(hex string) string {
	pk, err := nostr.PubKeyFromHex(hex)
	if err != nil {
		return "?"
	}
	return pay.ShortNpub(pk)
}

// by names who an item is from for the admin: the profile name of the key
// in double quotes, or its short npub when names has none. What the relay
// itself says of the key comes first and outside the quotes: a profile
// name is whatever its owner typed, and it cannot leave its quotes.
func (it Item) by(names map[string]string) string {
	who := short(it.From)
	if n := cleanName(names[it.From]); n != "" {
		who = `"` + n + `"`
	}
	if it.Told {
		return "a key the relay wrote to, " + who
	}
	return who
}
