package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/billing"
	"github.com/Giszmo/payrelay/internal/notify"
	"github.com/Giszmo/payrelay/internal/relaylist"
	"github.com/Giszmo/payrelay/internal/watch"
)

func TestRemindTextNamesTheStepAndHowToStop(t *testing.T) {
	subject, text := remindText("Mammut", "wss://mammut.example/", "https://mammut.example/member", nostr.PubKey{}, 7*24*time.Hour, 0, true)
	if subject != "Mammut: one step is left" {
		t.Errorf("subject %q", subject)
	}
	for _, want := range []string{
		"Your relay list does not name Mammut yet.",
		"add wss://mammut.example as a relay you write to and read from.",
		"More: https://mammut.example/member#add",
		"What you pay for, and tools to remove big, old or other people's events or stop paying for them (sign in first): https://mammut.example/member?npub=",
		"at most once a week, until the relay is in your list.",
		`Answer "stop" to this key on Nostr and these reminders stop, or choose "Don't notify me" on https://mammut.example/member`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the reminder lacks %q:\n%s", want, text)
		}
	}
	// nobody reads answers: it must not say that stop works
	_, text = remindText("Mammut", "wss://mammut.example/", "https://mammut.example/member", nostr.PubKey{}, 36*time.Hour, 0, false)
	if strings.Contains(text, `"stop"`) || !strings.Contains(text, `choose "Don't notify me" on https://mammut.example/member`) || !strings.Contains(text, "at most once in 36 hours") {
		t.Errorf("without a watcher:\n%s", text)
	}
	if _, text = remindText("Mammut", "wss://mammut.example/", "", nostr.PubKey{}, 3*24*time.Hour, 0, false); strings.Contains(text, "More:") || strings.Contains(text, "notify") || !strings.Contains(text, "once in 3 days") {
		t.Errorf("without a page:\n%s", text)
	}
	if _, text = remindText("Mammut", "wss://mammut.example/", "", nostr.PubKey{}, 7*24*time.Hour, 3, true); !strings.Contains(text, "at most once a week and 3 times in all, until the relay is in your list.") {
		t.Errorf("with an end:\n%s", text)
	}
}

func TestListReminderGoesOnlyWhereItIsNeeded(t *testing.T) {
	pk := nostr.GetPublicKey(nostr.Generate())
	lacking := nostr.Event{Kind: 10002, Tags: nostr.Tags{{"r", "wss://other.example/"}}}
	naming := nostr.Event{Kind: 10002, Tags: nostr.Tags{{"r", "wss://mammut.example/"}}}
	for name, c := range map[string]struct {
		found     relaylist.Found
		commitErr error
		refuses   bool
		want      notify.Outcome
		commits   int
		greets    int
	}{
		"lookup relays down":      {found: relaylist.Found{}, want: notify.NotSent},
		"list names the relay":    {found: relaylist.Found{Looked: true, Listed: true, List: &naming}, want: notify.NoNeed},
		"list lacks the relay":    {found: relaylist.Found{Looked: true, List: &lacking}, want: notify.Sent, commits: 1, greets: 1},
		"no list at all":          {found: relaylist.Found{Looked: true}, want: notify.Sent, commits: 1, greets: 1},
		"cannot be written down":  {found: relaylist.Found{Looked: true}, commitErr: errors.New("disk full"), want: notify.NotSent, commits: 1},
		"chose not to be written": {found: relaylist.Found{Looked: true}, refuses: true, want: notify.NotSent, commits: 1, greets: 1},
	} {
		t.Run(name, func(t *testing.T) {
			commits, greets := 0, 0
			var order []string
			var gotText string
			s := &listReminder{Relay: "Mammut", Address: "wss://mammut.example/", JoinURL: "https://mammut.example/member", Every: 7 * 24 * time.Hour, Stop: true,
				Find: func(context.Context, nostr.PubKey) relaylist.Found { return c.found },
				Greet: func(to nostr.PubKey, subject, text string) bool {
					greets++
					order = append(order, "greet")
					gotText = text
					return to == pk && !c.refuses
				}}
			got := s.send(pk, func() error { commits++; order = append(order, "commit"); return c.commitErr })
			if got != c.want || commits != c.commits || greets != c.greets {
				t.Fatalf("outcome %v with %d commits and %d messages, want %v with %d and %d", got, commits, greets, c.want, c.commits, c.greets)
			}
			if greets == 1 && (order[0] != "commit" || !strings.Contains(gotText, "add wss://mammut.example as a relay")) {
				t.Errorf("order %v, text %q", order, gotText)
			}
		})
	}
}

// The lookup has a limit that holds also when what looks up does not mind
// its context: that is what the library behind such lookups does.
func TestListReminderDoesNotWaitForALookupThatOverruns(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	s := &listReminder{Relay: "Mammut", Address: "wss://mammut.example/", Wait: 50 * time.Millisecond,
		Find: func(context.Context, nostr.PubKey) relaylist.Found {
			<-release // never minds the context
			return relaylist.Found{Looked: true}
		},
		Greet: func(nostr.PubKey, string, string) bool {
			t.Error("a reminder left without an answer about the list")
			return true
		}}
	start := time.Now()
	got := s.send(nostr.GetPublicKey(nostr.Generate()), func() error { t.Error("written down without an answer about the list"); return nil })
	if took := time.Since(start); got != notify.NotSent || took > 2*time.Second {
		t.Fatalf("outcome %v after %s, want NotSent after about 50 ms", got, took)
	}
}

func TestReminderHearsStopReportsAndKeepsTheOtherHooks(t *testing.T) {
	member, stranger, refuser := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	var toldBefore, privBefore, reportBefore int
	w := &watch.Watcher{
		Told:      func(pk nostr.PubKey) bool { toldBefore++; return pk == stranger },
		OnPrivate: func(nostr.PubKey, string) { privBefore++ },
		OnReport:  func(nostr.PubKey) { reportBefore++ },
	}
	now := time.Unix(1_800_000_000, 0)
	var sent []nostr.PubKey
	note := &listReminder{Relay: "Mammut", Address: "wss://mammut.example/", Every: 7 * 24 * time.Hour,
		Find: func(context.Context, nostr.PubKey) relaylist.Found { return relaylist.Found{Looked: true} },
		Greet: func(to nostr.PubKey, _, text string) bool {
			sent = append(sent, to)
			return strings.Contains(text, `Answer "stop"`)
		}}
	members := []billing.Payer{{Key: member}, {Key: refuser}}
	r, err := newReminder(filepath.Join(t.TempDir(), "reminded.json"), 7*24*time.Hour, 5, note,
		&notify.Reminder{Members: func() []billing.Payer { return members }, Now: func() time.Time { return now }}, w,
		func(pk nostr.PubKey) bool { return pk == refuser }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := r.Pass(); n != 1 || len(sent) != 1 || sent[0] != member {
		t.Fatalf("%d reminders to %v, want one to the member that is not skipped, saying that stop works", n, sent)
	}
	if !w.Told(member) || !w.Told(stranger) || w.Told(refuser) {
		t.Errorf("Told: member %v, key the other hook knows %v, key never written to %v", w.Told(member), w.Told(stranger), w.Told(refuser))
	}
	// a stranger's stop and report mean nothing here, and reach the hooks that were there
	w.OnPrivate(refuser, "stop")
	w.OnReport(refuser)
	if r.Stopped() != 0 || privBefore != 1 || reportBefore != 1 {
		t.Fatalf("stopped %d, other hooks called %d and %d times", r.Stopped(), privBefore, reportBefore)
	}
	// whatever a reminded member answers ends its reminders, not only the word
	w.OnPrivate(member, "I did not ask for this.")
	if r.Stopped() != 1 || privBefore != 2 {
		t.Fatalf("stopped %d after the member's answer, other hook called %d times", r.Stopped(), privBefore)
	}
	now = now.Add(30 * 24 * time.Hour)
	if n := r.Pass(); n != 0 {
		t.Fatalf("%d reminders after its stop", n)
	}
	// a report ends them like a stop
	other := nostr.GetPublicKey(nostr.Generate())
	members = append(members, billing.Payer{Key: other})
	if n := r.Pass(); n != 1 {
		t.Fatalf("%d reminders to the new member", n)
	}
	w.OnReport(other)
	if r.Stopped() != 2 {
		t.Fatal("the report did not end the reminders")
	}
}
