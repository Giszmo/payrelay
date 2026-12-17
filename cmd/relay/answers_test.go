package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"

	"github.com/Giszmo/payrelay/internal/watch"
)

func TestAnswersAreKeptUntilDone(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	path := filepath.Join(t.TempDir(), "answers.jsonl")
	a, b := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	kept := &answerLog{Path: path, Now: func() time.Time { return now },
		Name: func(_ context.Context, pk nostr.PubKey) string {
			if pk == a {
				return "Ma\"ciek\n\x1b[31m the  first of his name and of many more names than fit"
			}
			return ""
		}}
	if foot := kept.Foot(); foot != "" {
		t.Fatalf("a foot without a file: %q", foot)
	}
	kept.Add(a, `I did not ask to be able to "publish" on this relay.`)
	now = now.Add(3 * time.Hour)
	kept.Add(b, strings.Repeat("why ", 100))
	now = now.Add(26 * time.Hour)

	open, err := kept.Open()
	if err != nil || len(open) != 2 || open[0].From != a.Hex() || open[0].Npub != nip19.EncodeNpub(a) || open[1].Name != "" {
		t.Fatalf("open: %+v, %v", open, err)
	}
	foot := kept.Foot()
	lines := strings.Split(foot, "\n")
	if len(lines) != 3 || lines[0] != "To look into: 2 answers of keys the relay wrote to. Each ended the notes to its key." {
		t.Fatalf("foot:\n%s", foot)
	}
	// the name and the text stay inside their quotes, on one line
	if !strings.HasPrefix(lines[1], `- "Ma'ciek [31m the first of his name and of many more names than fit`[:40]) ||
		!strings.HasSuffix(lines[1], `), 29 hours ago: "I did not ask to be able to 'publish' on this relay."`) ||
		strings.Count(lines[1], `"`) != 4 {
		t.Errorf("first line: %s", lines[1])
	}
	if !strings.HasPrefix(lines[2], "- npub1") || !strings.Contains(lines[2], ", 26 hours ago: \"why why ") || !strings.HasSuffix(lines[2], "…\"") ||
		len([]rune(lines[2])) > answerShown+60 {
		t.Errorf("second line: %s", lines[2])
	}

	// the operator says the first is dealt with, by npub; lines that say nothing are passed over
	done := "junk\n" + nip19.EncodeNpub(a) + " " + strconv.FormatInt(now.Unix(), 10) + "\n" + b.Hex() + " soon\n" + b.Hex() + " 5\n"
	if err := os.WriteFile(path+".done", []byte(done), 0o600); err != nil {
		t.Fatal(err)
	}
	if foot := kept.Foot(); !strings.HasPrefix(foot, "To look into: 1 answer of a key the relay wrote to. It ended the notes to that key.\n- npub1") || strings.Count(foot, "\n") != 1 {
		t.Fatalf("foot after one was done:\n%s", foot)
	}
	// what the same key answers later waits again
	now = now.Add(time.Hour)
	kept.Add(a, "and another thing")
	if open, _ := kept.Open(); len(open) != 2 || open[1].Text != "and another thing" {
		t.Fatalf("open after a later answer: %+v", open)
	}
	// both done, by hex
	now = now.Add(time.Hour)
	stamp := strconv.FormatInt(now.Unix(), 10)
	if err := os.WriteFile(path+".done", []byte(a.Hex()+" "+stamp+"\n"+strings.ToUpper(b.Hex())+" "+stamp+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if foot := kept.Foot(); foot != "" {
		t.Fatalf("a foot when all is done: %q", foot)
	}
	// the file itself is never cut: it has all three
	if raw, _ := os.ReadFile(path); strings.Count(string(raw), "\n") != 3 {
		t.Fatalf("the file:\n%s", raw)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("the file can be read by others: %v", fi.Mode())
	}
}

func TestAnswersOfOneKeyAndAFullFile(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	path := filepath.Join(t.TempDir(), "answers.jsonl")
	kept := &answerLog{Path: path, Now: func() time.Time { return now }}
	loud := nostr.GetPublicKey(nostr.Generate())
	for i := 0; i < answersOfOne+3; i++ {
		kept.Add(loud, "again "+strconv.Itoa(i))
	}
	for i := 0; i < answersShown; i++ {
		kept.Add(nostr.GetPublicKey(nostr.Generate()), "hello")
	}
	open, _ := kept.Open()
	if len(open) != answersOfOne+answersShown {
		t.Fatalf("%d wait, want %d of the loud key and %d of others", len(open), answersOfOne, answersShown)
	}
	foot := kept.Foot()
	if strings.Count(foot, "\n- ") != answersShown || !strings.HasSuffix(foot, "\nand 5 more, in "+path+".") {
		t.Fatalf("foot:\n%s", foot)
	}
	// a line that is no answer does not hide the others
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("{not json\n\n")
	f.Close()
	if again, _ := kept.Open(); len(again) != len(open) {
		t.Fatalf("%d wait after a broken line, want %d", len(again), len(open))
	}
	// a full file takes no more
	if err := os.WriteFile(path, []byte(strings.Repeat(" ", answersMost)), 0o600); err != nil {
		t.Fatal(err)
	}
	kept.Add(nostr.GetPublicKey(nostr.Generate()), "one too many")
	if fi, _ := os.Stat(path); fi.Size() != answersMost {
		t.Fatalf("the full file grew to %d bytes", fi.Size())
	}
	// a file that cannot be read is no reason to fail, and nothing to show
	kept.Path = t.TempDir() // a folder
	kept.Add(loud, "x")
	if foot := kept.Foot(); foot != "" {
		t.Fatalf("a foot from a folder: %q", foot)
	}
}

func TestKeepAnswers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.jsonl")
	kept := &answerLog{Path: path}
	told, stranger := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	// the hook that was there ends the notes, and after that the key may
	// not count as written to any more: its answer is kept all the same
	stopped := false
	var before []string
	w := &watch.Watcher{Told: func(pk nostr.PubKey) bool { return pk == told && !stopped }}
	w.OnPrivate = func(from nostr.PubKey, text string) {
		before = append(before, text)
		if from == told {
			stopped = true
		}
	}
	keepAnswers(w, kept)
	w.OnPrivate(stranger, "buy followers")
	w.OnPrivate(told, "who is this?")
	if len(before) != 2 {
		t.Fatalf("the hook that was there was called %d times", len(before))
	}
	open, err := kept.Open()
	if err != nil || len(open) != 1 || open[0].From != told.Hex() || open[0].Text != "who is this?" {
		t.Fatalf("kept: %+v, %v", open, err)
	}
	if w.Foot == nil || !strings.Contains(w.Foot(), `: "who is this?"`) {
		t.Fatal("the answer is not under the message to the admin")
	}
	// without a hook before it, and without anybody the relay wrote to
	w2 := &watch.Watcher{Told: func(nostr.PubKey) bool { return true }}
	keepAnswers(w2, kept)
	w2.OnPrivate(stranger, "hi")
	if open, _ := kept.Open(); len(open) != 2 {
		t.Fatalf("%d kept, want 2", len(open))
	}
	w3 := &watch.Watcher{}
	keepAnswers(w3, kept)
	keepAnswers(nil, kept)
	if w3.OnPrivate != nil || w3.Foot != nil {
		t.Fatal("a watcher that knows nobody the relay wrote to got hooks")
	}
}

func TestAnAnswerAfterACutLineAndASlowName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.jsonl")
	a, b := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	kept := &answerLog{Path: path}
	kept.Add(a, "first")
	// somebody edited the file and left the last line without its end
	raw, _ := os.ReadFile(path)
	if err := os.WriteFile(path, raw[:len(raw)-1], 0o600); err != nil {
		t.Fatal(err)
	}
	// and the lookup of the name does not come back when its time is over
	release := make(chan struct{})
	defer close(release)
	kept.Name = func(context.Context, nostr.PubKey) string { <-release; return "late" }
	kept.NameWait = 50 * time.Millisecond
	start := time.Now()
	kept.Add(b, "second")
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("the answer waited %s for its name, want 50 ms", took)
	}
	open, err := kept.Open()
	if err != nil || len(open) != 2 || open[0].Text != "first" || open[1].Text != "second" || open[1].Name != "" {
		t.Fatalf("open: %+v, %v", open, err)
	}
}
