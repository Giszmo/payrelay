package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"

	"github.com/Giszmo/payrelay/internal/pay"
	"github.com/Giszmo/payrelay/internal/watch"
	"github.com/Giszmo/payrelay/internal/web"
)

const (
	// answersMost is how large the file of answers may get: past that
	// nothing is added, and the log says so.
	answersMost = 1 << 20
	// answersOfOne is how many answers of one key wait at a time: a key
	// that writes on and on fills no list.
	answersOfOne = 5
	// answersShown is how many the message to the admin spells out, and
	// answerShown how much of each, in characters.
	answersShown = 5
	answerShown  = 160
	// answerName is how long the lookup of one name may take.
	answerName = 5 * time.Second
)

// answerLog keeps the private answers of keys the relay wrote to. Each of
// them ended the notes to its key, whatever it said, so somebody should
// read it: what is in the file and not done is the admin's to-do list.
//
// Path is only ever added to, one JSON object a line. The operator says
// that answers are dealt with in Path + ".done", a line "<hex key or npub>
// <unix time>" each: the answers of that key up to that time ("at" of the
// newest one that was read) are done.
// Both files are read whenever they are asked, and the relay never writes
// the second, so it can be added to while the relay runs.
type answerLog struct {
	Path string
	Now  func() time.Time
	// Name, when set, looks up what a key calls itself ("": nothing).
	// NameWait is how long an answer waits for it (0: answerName).
	Name     func(ctx context.Context, pk nostr.PubKey) string
	NameWait time.Duration

	mu sync.Mutex
}

// answer is one line of the file.
type answer struct {
	At   int64  `json:"at"`   // when the relay read it
	From string `json:"from"` // hex key
	Npub string `json:"npub"`
	Name string `json:"name,omitempty"` // what the key called itself then
	Text string `json:"text"`
}

func (a *answerLog) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// all reads the file: what is in it, how large it is, and whether its last
// line lacks its end (cut is then true: what is added must start a line of
// its own). A line that cannot be read is left out. No file is no answers.
func (a *answerLog) all() (list []answer, size int64, cut bool, err error) {
	b, err := os.ReadFile(a.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	cut = len(b) > 0 && b[len(b)-1] != '\n'
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var one answer
		if json.Unmarshal(sc.Bytes(), &one) == nil && one.From != "" {
			list = append(list, one)
		}
	}
	return list, int64(len(b)), cut, nil
}

// done reads the operator's file: up to when the answers of each key (hex)
// are dealt with. No file is nothing done; a line that does not name a key
// and a time counts for nothing.
func (a *answerLog) done() map[string]int64 {
	out := map[string]int64{}
	b, err := os.ReadFile(a.Path + ".done")
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("answers: %v: nothing counts as done", err)
		}
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		at, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			continue
		}
		hex := strings.ToLower(f[0])
		if strings.HasPrefix(hex, "npub1") {
			prefix, v, err := nip19.Decode(hex)
			pk, ok := v.(nostr.PubKey)
			if err != nil || prefix != "npub" || !ok {
				continue
			}
			hex = pk.Hex()
		} else if _, err := nostr.PubKeyFromHex(hex); err != nil {
			continue
		}
		out[hex] = max(out[hex], at)
	}
	return out
}

// Open are the answers nobody has dealt with, the oldest first.
func (a *answerLog) Open() ([]answer, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	open, _, _, err := a.open()
	return open, err
}

func (a *answerLog) open() (open []answer, size int64, cut bool, err error) {
	list, size, cut, err := a.all()
	if err != nil {
		return nil, 0, false, err
	}
	done := a.done()
	for _, one := range list {
		if one.At > done[one.From] {
			open = append(open, one)
		}
	}
	return open, size, cut, nil
}

// Add keeps what from answered. It is not kept when answersOfOne of its
// answers wait already or the file is full; the log has every private
// message anyway ("watch:").
func (a *answerLog) Add(from nostr.PubKey, text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	open, size, cut, err := a.open()
	if err != nil {
		log.Printf("answers: %s answered, and that could not be kept: %v", from.Hex(), err)
		return
	}
	if size >= answersMost {
		log.Printf("answers: %s answered, and that is not kept: %s is full", from.Hex(), a.Path)
		return
	}
	hex, waiting := from.Hex(), 0
	for _, one := range open {
		if one.From == hex {
			waiting++
		}
	}
	if waiting >= answersOfOne {
		log.Printf("answers: %s answered again, and that is not kept: %d of its answers wait already", hex, waiting)
		return
	}
	one := answer{At: a.now().Unix(), From: hex, Npub: nip19.EncodeNpub(from), Text: text}
	if a.Name != nil {
		// the lookup is not trusted to stop when its time is over (see
		// pay.Book's label): the other answers of the pass wait for this
		wait := a.NameWait
		if wait <= 0 {
			wait = answerName
		}
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		name := make(chan string, 1)
		go func() { name <- a.Name(ctx, from) }()
		select {
		case n := <-name:
			one.Name = answerClean(n, 60)
		case <-ctx.Done():
		}
		cancel()
	}
	line, err := json.Marshal(one)
	if err == nil {
		line = append(line, '\n')
		if cut {
			line = append([]byte{'\n'}, line...)
		}
		var f *os.File
		if f, err = os.OpenFile(a.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_, err = f.Write(line)
			if err == nil {
				err = f.Sync()
			}
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
	}
	if err != nil {
		log.Printf("answers: %s answered, and that could not be kept: %v", hex, err)
		return
	}
	log.Printf("answers: %s answered in private: kept in %s, %d wait to be looked into", hex, a.Path, len(open)+1)
}

// Foot is the to-do list for the message to the admin: the answers that
// wait, the oldest first; "" when none does.
func (a *answerLog) Foot() string {
	open, err := a.Open()
	if err != nil {
		log.Printf("answers: %v", err)
		return ""
	}
	if len(open) == 0 {
		return ""
	}
	var b strings.Builder
	if len(open) == 1 {
		b.WriteString("To look into: 1 answer of a key the relay wrote to. It ended the notes to that key.")
	} else {
		fmt.Fprintf(&b, "To look into: %d answers of keys the relay wrote to. Each ended the notes to its key.", len(open))
	}
	now := a.now()
	for i, one := range open {
		if i == answersShown {
			fmt.Fprintf(&b, "\nand %d more, in %s.", len(open)-answersShown, a.Path)
			break
		}
		who := "?"
		if pk, err := nostr.PubKeyFromHex(one.From); err == nil {
			who = pay.ShortNpub(pk)
		}
		// a name is whatever its owner typed, and a text whatever the key
		// wrote: neither leaves its quotes
		if n := answerClean(one.Name, 60); n != "" {
			who = `"` + n + `" (` + who + ")"
		}
		fmt.Fprintf(&b, "\n- %s, %s: \"%s\"", who, web.Ago(now.Sub(time.Unix(one.At, 0))), answerClean(one.Text, answerShown))
	}
	return b.String()
}

// answerClean makes s fit to be shown inside double quotes on one line:
// printable characters only, white space as single spaces, quotation
// marks as ', and at most the given number of characters.
func answerClean(s string, most int) string {
	var out []rune
	space := false
	for _, r := range strings.ToValidUTF8(s, "") {
		switch {
		case unicode.IsSpace(r):
			space = len(out) > 0
			continue
		case !unicode.IsPrint(r):
			continue
		case unicode.Is(unicode.Quotation_Mark, r):
			r = '\''
		}
		if space {
			out, space = append(out, ' '), false
		}
		out = append(out, r)
	}
	if len(out) > most {
		out = append(out[:most], '…')
	}
	return string(out)
}

// keepAnswers makes w hand every private message of a key the relay wrote
// to (w.Told) to kept, after the hook that was there, and puts what waits
// under every message to the admin. It is called when the other hooks are
// set. A nil w, or one that knows no key the relay wrote to, is left as it
// is.
func keepAnswers(w *watch.Watcher, kept *answerLog) {
	if w == nil || w.Told == nil {
		return
	}
	private := w.OnPrivate
	w.OnPrivate = func(from nostr.PubKey, text string) {
		// asked first: the hook that was there may change the answer
		wrote := w.Told(from)
		if private != nil {
			private(from, text)
		}
		if wrote {
			kept.Add(from, text)
		}
	}
	w.Foot = kept.Foot
}
