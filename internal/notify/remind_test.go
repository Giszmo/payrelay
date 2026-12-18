package notify

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/billing"
)

const week = 7 * 24 * time.Hour

type remindEnv struct {
	r       *Reminder
	path    string
	now     time.Time
	members []billing.Payer
	out     map[nostr.PubKey]Outcome // what the look at a key comes to (Sent when not named)
	looks   []nostr.PubKey           // calls of Send
	sent    []nostr.PubKey
	// onFile is what the file said of the key when its reminder left
	onFile map[nostr.PubKey]reminded
	// after commit: what Send then does instead of sending
	lost      bool
	boom      bool
	noCommit  bool
	commitErr error
	midway    func()
}

func newRemindEnv(t *testing.T) *remindEnv {
	e := &remindEnv{now: time.Unix(1_800_000_000, 0), out: map[nostr.PubKey]Outcome{}, onFile: map[nostr.PubKey]reminded{}}
	e.path = filepath.Join(t.TempDir(), "reminded.json")
	e.r = e.reminder()
	if err := e.r.Load(); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *remindEnv) reminder() *Reminder {
	return &Reminder{Path: e.path, Now: func() time.Time { return e.now },
		Members: func() []billing.Payer { return e.members },
		Send: func(pk nostr.PubKey, commit func() error) Outcome {
			e.looks = append(e.looks, pk)
			if out, ok := e.out[pk]; ok && out != Sent {
				return out
			}
			if !e.noCommit {
				if e.commitErr = commit(); e.commitErr != nil {
					return NotSent
				}
			}
			if e.midway != nil {
				e.midway()
			}
			if e.boom {
				panic("boom")
			}
			if e.lost {
				return NotSent
			}
			e.onFile[pk] = e.file()[pk.Hex()]
			e.sent = append(e.sent, pk)
			return Sent
		}}
}

func (e *remindEnv) file() map[string]reminded {
	m := map[string]reminded{}
	b, err := os.ReadFile(e.path)
	if err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

// member adds a member whose last payment was ago before now (0: long ago,
// the ledger no longer knows when).
func (e *remindEnv) member(ago time.Duration) nostr.PubKey {
	pk := nostr.GetPublicKey(nostr.Generate())
	p := billing.Payer{Key: pk}
	if ago > 0 {
		p.LastPaid = e.now.Add(-ago)
	}
	e.members = append(e.members, p)
	return pk
}

func TestReminderComesAWeekAfterThePaymentAndThenWeekly(t *testing.T) {
	e := newRemindEnv(t)
	old := e.member(0)                    // paid long ago: due at once
	fresh := e.member(week - time.Minute) // paid not quite a week ago
	if n := e.r.Pass(); n != 1 || !slices.Equal(e.sent, []nostr.PubKey{old}) {
		t.Fatalf("first pass sent %d to %v, want one to the member that paid long ago", n, e.sent)
	}
	e.now = e.now.Add(time.Minute)
	if n := e.r.Pass(); n != 1 || e.sent[1] != fresh {
		t.Fatalf("a week after its payment the other member got %d reminders (%v)", n, e.sent)
	}
	// nothing for a week less a moment, counted from each one's reminder
	e.now = e.now.Add(week - time.Minute - time.Second)
	if n := e.r.Pass(); n != 0 {
		t.Fatalf("%d reminders within a week of the last one", n)
	}
	e.now = e.now.Add(time.Second)
	if n := e.r.Pass(); n != 1 || e.sent[2] != old {
		t.Fatalf("a week after its reminder the first member got %d (%v)", n, e.sent)
	}
	e.now = e.now.Add(time.Minute)
	if n := e.r.Pass(); n != 1 || e.sent[3] != fresh {
		t.Fatalf("a week after its reminder the second member got %d (%v)", n, e.sent)
	}
	if e.r.Sent() != 4 || !e.r.Wrote(old) || !e.r.Wrote(fresh) {
		t.Errorf("Sent() = %d, Wrote = %v %v", e.r.Sent(), e.r.Wrote(old), e.r.Wrote(fresh))
	}
	if got := e.file()[old.Hex()]; got.N != 2 || got.At != e.now.Add(-time.Minute).Unix() {
		t.Errorf("the file says %+v of the first member", got)
	}
}

func TestAPaymentPutsTheReminderOff(t *testing.T) {
	e := newRemindEnv(t)
	pk := e.member(0)
	e.r.Pass()
	e.now = e.now.Add(week + time.Hour)
	e.members[0].LastPaid = e.now.Add(-time.Hour) // it topped up an hour ago
	if n := e.r.Pass(); n != 0 {
		t.Fatalf("%d reminders an hour after a payment", n)
	}
	e.now = e.now.Add(week - time.Hour)
	if n := e.r.Pass(); n != 1 || e.sent[1] != pk {
		t.Fatalf("a week after the payment: %d reminders", n)
	}
}

func TestReminderIsWrittenDownBeforeItLeaves(t *testing.T) {
	e := newRemindEnv(t)
	pk := e.member(0)
	e.r.Pass()
	if got := e.onFile[pk]; got.At != e.now.Unix() || got.N != 1 {
		t.Fatalf("when the reminder left, the file said %+v of its key", got)
	}
}

func TestARestartDoesNotRemindAgain(t *testing.T) {
	e := newRemindEnv(t)
	pk := e.member(0)
	e.r.Pass()
	for i := 0; i < 3; i++ { // restarts, a day apart
		e.now = e.now.Add(24 * time.Hour)
		e.r = e.reminder()
		if err := e.r.Load(); err != nil {
			t.Fatal(err)
		}
		if n := e.r.Pass(); n != 0 {
			t.Fatalf("restart %d: %d reminders, %s after the last", i+1, n, time.Duration(i+1)*24*time.Hour)
		}
		if !e.r.Wrote(pk) {
			t.Fatalf("restart %d: the key no longer counts as written to", i+1)
		}
	}
	e.now = e.now.Add(4 * 24 * time.Hour)
	e.r = e.reminder()
	e.r.Load()
	if n := e.r.Pass(); n != 1 {
		t.Fatalf("a week later, after a restart: %d reminders", n)
	}
}

func TestAProcessThatDiesMidwayDoesNotRemindAgain(t *testing.T) {
	e := newRemindEnv(t)
	e.member(0)
	// the file as it was right after the write, when the relay died: the
	// reminder may have left or not
	var atDeath []byte
	e.midway = func() { atDeath, _ = os.ReadFile(e.path) }
	e.lost = true
	e.r.Pass()
	if err := os.WriteFile(e.path, atDeath, 0o600); err != nil || len(atDeath) < 10 {
		t.Fatalf("no file from the moment of the write: %q, %v", atDeath, err)
	}
	e.midway, e.lost = nil, false
	e.r = e.reminder()
	e.r.Load()
	if n := e.r.Pass(); n != 0 {
		t.Fatalf("%d reminders after a restart that followed the write", n)
	}
}

func TestStopEndsTheReminders(t *testing.T) {
	e := newRemindEnv(t)
	pk, other := e.member(0), e.member(0)
	e.r.Pass()
	if fresh, err := e.r.Stop(pk); !fresh || err != nil {
		t.Fatalf("Stop = %v, %v", fresh, err)
	}
	if fresh, _ := e.r.Stop(pk); fresh {
		t.Error("a second stop counts as new")
	}
	e.now = e.now.Add(5 * week)
	e.sent, e.looks = nil, nil
	if n := e.r.Pass(); n != 1 || e.sent[0] != other {
		t.Fatalf("after its stop: %d reminders, to %v", n, e.sent)
	}
	if slices.Contains(e.looks, pk) {
		t.Error("the relay list of a key that said stop is still looked up")
	}
	if e.r.Stopped() != 1 || !e.file()[pk.Hex()].Stop {
		t.Errorf("Stopped() = %d, file %+v", e.r.Stopped(), e.file()[pk.Hex()])
	}
	// and it holds over a restart
	e.now = e.now.Add(5 * week)
	e.r = e.reminder()
	e.r.Load()
	e.sent = nil
	if e.r.Pass(); slices.Contains(e.sent, pk) {
		t.Error("reminded after a stop and a restart")
	}
}

func TestAStopWhileTheReminderIsMadeCallsItOff(t *testing.T) {
	e := newRemindEnv(t)
	pk := e.member(0)
	e.r.Pass()
	e.now = e.now.Add(week)
	e.sent = nil
	inner := e.r.Send
	e.r.Send = func(k nostr.PubKey, commit func() error) Outcome {
		e.r.Stop(k) // the answer came while the relay list was looked up
		return inner(k, commit)
	}
	if n := e.r.Pass(); n != 0 || len(e.sent) != 0 || !errors.Is(e.commitErr, errStopped) {
		t.Fatalf("sent %d (%v), commit said %v", n, e.sent, e.commitErr)
	}
	if got := e.file()[pk.Hex()]; !got.Stop || got.N != 1 {
		t.Errorf("the file says %+v", got)
	}
}

func TestWhatDidNotLeaveIsTakenBack(t *testing.T) {
	for name, set := range map[string]func(e *remindEnv){
		"no way to send":   func(e *remindEnv) { e.lost = true },
		"a panic":          func(e *remindEnv) { e.boom = true },
		"stopped meantime": func(e *remindEnv) { e.lost = true; e.midway = func() { e.r.Stop(e.members[0].Key) } },
	} {
		t.Run(name, func(t *testing.T) {
			e := newRemindEnv(t)
			pk := e.member(0)
			set(e)
			if n := e.r.Pass(); n != 0 || e.r.Sent() != 0 {
				t.Fatalf("counts %d as sent", n)
			}
			got, has := e.file()[pk.Hex()]
			if e.r.Wrote(pk) || got.At != 0 || got.N != 0 {
				t.Fatalf("the key counts as written to: %+v", got)
			}
			if stopped := e.midway != nil; stopped != (has && got.Stop) {
				t.Fatalf("stop on file: %v, want %v", has && got.Stop, stopped)
			}
			if e.midway != nil {
				return
			}
			// asked again a day later, not before
			e.lost, e.boom = false, false
			e.now = e.now.Add(24*time.Hour - time.Second)
			if n := e.r.Pass(); n != 0 || len(e.looks) != 1 {
				t.Fatalf("looked at again within a day: %d looks", len(e.looks))
			}
			e.now = e.now.Add(time.Second)
			if n := e.r.Pass(); n != 1 {
				t.Fatalf("a day later: %d reminders", n)
			}
		})
	}
}

func TestNoReminderWhenTheFileCannotBeWritten(t *testing.T) {
	e := newRemindEnv(t)
	pk := e.member(0)
	e.r.Path = filepath.Join(filepath.Dir(e.path), "gone", "reminded.json")
	if n := e.r.Pass(); n != 0 || len(e.sent) != 0 || e.commitErr == nil {
		t.Fatalf("sent %d although the file could not be written (commit: %v)", n, e.commitErr)
	}
	if e.r.Wrote(pk) {
		t.Error("the key counts as written to")
	}
}

func TestASendThatSkipsTheWriteDoesNotCount(t *testing.T) {
	e := newRemindEnv(t)
	pk := e.member(0)
	e.noCommit = true
	if n := e.r.Pass(); n != 0 || e.r.Sent() != 0 || e.r.Wrote(pk) {
		t.Fatalf("a reminder that was not written down counts: %d", n)
	}
}

func TestAMemberWhoseListNamesTheRelayIsLeftAlone(t *testing.T) {
	e := newRemindEnv(t)
	pk := e.member(0)
	e.out[pk] = NoNeed
	if n := e.r.Pass(); n != 0 || e.r.Wrote(pk) || len(e.file()) != 0 {
		t.Fatalf("sent %d, file %v", n, e.file())
	}
	// not looked up again for a week, then again: it may have taken the relay off
	e.now = e.now.Add(week - time.Second)
	e.r.Pass()
	if len(e.looks) != 1 {
		t.Fatalf("%d looks within a week", len(e.looks))
	}
	e.now = e.now.Add(time.Second)
	delete(e.out, pk)
	if n := e.r.Pass(); n != 1 {
		t.Fatalf("after a week, its list lacking the relay now: %d reminders", n)
	}
}

func TestAPassIsBounded(t *testing.T) {
	e := newRemindEnv(t)
	var keys []nostr.PubKey
	for i := 0; i < 12; i++ {
		// the higher i, the longer ago the payment
		keys = append(keys, e.member(week+time.Duration(i+1)*24*time.Hour))
	}
	e.r.PerPass, e.r.Looks = 3, 5
	e.out[keys[11]], e.out[keys[10]] = NotSent, NoNeed
	if n := e.r.Pass(); n != 3 || len(e.looks) != 5 {
		t.Fatalf("sent %d with %d looks, want 3 with 5", n, len(e.looks))
	}
	// those that waited longest first
	if want := []nostr.PubKey{keys[11], keys[10], keys[9], keys[8], keys[7]}; !slices.Equal(e.looks, want) {
		t.Errorf("looked at them in another order than by how long they waited")
	}
	// the next pass goes on with the rest
	e.looks = nil
	if n := e.r.Pass(); n != 3 || e.looks[0] != keys[6] {
		t.Errorf("second pass sent %d, began with another key than the next in line", n)
	}
}

func TestSkipAndHold(t *testing.T) {
	e := newRemindEnv(t)
	skipped, pk := e.member(0), e.member(0)
	e.r.Skip = func(k nostr.PubKey) bool { return k == skipped }
	held := true
	e.r.Hold = func() bool { return held }
	if n := e.r.Pass(); n != 0 || len(e.looks) != 0 {
		t.Fatalf("on hold: %d sent, %d looks", n, len(e.looks))
	}
	held = false
	if n := e.r.Pass(); n != 1 || !slices.Equal(e.sent, []nostr.PubKey{pk}) {
		t.Fatalf("sent %d to %v, want one to the key that is not skipped", n, e.sent)
	}
}

func TestLoadRefusesABrokenFile(t *testing.T) {
	e := newRemindEnv(t)
	os.WriteFile(e.path, []byte(`{"ab": {"at": `), 0o600)
	if err := e.reminder().Load(); err == nil || !strings.Contains(err.Error(), "reminded.json") {
		t.Fatalf("Load of a broken file: %v", err)
	}
	// and an unwritable place, which would mean a reminder after every restart
	r := e.reminder()
	r.Path = filepath.Join(filepath.Dir(e.path), "gone", "reminded.json")
	if err := r.Load(); err == nil {
		t.Fatal("Load where nothing can be written: no error")
	}
}

func TestRemindersEndAfterMax(t *testing.T) {
	e := newRemindEnv(t)
	e.r.Max = 3
	pk := e.member(0)
	for i := range 3 {
		if n := e.r.Pass(); n != 1 {
			t.Fatalf("reminder %d: %d sent", i+1, n)
		}
		e.now = e.now.Add(week)
	}
	// a payment does not start the count again
	e.members[0].LastPaid = e.now.Add(-2 * week)
	for range 3 {
		if n := e.r.Pass(); n != 0 {
			t.Fatalf("%d more after the third", n)
		}
		e.now = e.now.Add(week)
	}
	if got := e.file()[pk.Hex()]; got.N != 3 || len(e.sent) != 3 {
		t.Errorf("the file says %+v, %d sent", got, len(e.sent))
	}
	// a restart keeps the count
	e.r = e.reminder()
	e.r.Max = 3
	if err := e.r.Load(); err != nil {
		t.Fatal(err)
	}
	if n := e.r.Pass(); n != 0 {
		t.Errorf("%d after a restart", n)
	}
}
