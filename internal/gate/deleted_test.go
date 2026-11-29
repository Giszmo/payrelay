package gate

import (
	"strings"
	"testing"

	"fiatjaf.com/nostr"
)

// addMember makes a second T1 for the env.
func (e *env) addMember() nostr.SecretKey {
	sk := nostr.Generate()
	e.gate.members.(StaticMembers)[nostr.GetPublicKey(sk)] = T1
	return sk
}

func signed(sk nostr.SecretKey, e nostr.Event) nostr.Event {
	e.Sign(sk)
	return e
}

func mustPublish(t *testing.T, cl *client, e nostr.Event) {
	t.Helper()
	if ok, msg := cl.publishEvent(e); !ok {
		t.Fatalf("kind %d refused: %s", e.Kind, msg)
	}
}

func refusedAsDeleted(t *testing.T, cl *client, e nostr.Event, what string) {
	t.Helper()
	if ok, msg := cl.publishEvent(e); ok || !strings.HasPrefix(msg, deletedMsg) {
		t.Fatalf("%s: ok=%v %q, want refused as deleted", what, ok, msg)
	}
}

func TestDeletedEventStaysDeleted(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	cl := e.dial()
	cl.auth(e.member)
	now := nostr.Now()
	note := signed(e.member, nostr.Event{Kind: 1, CreatedAt: now, Content: "oops"})
	mustPublish(t, cl, note)
	mustPublish(t, cl, signed(e.member, nostr.Event{Kind: 5, CreatedAt: now, Tags: nostr.Tags{{"e", note.ID.Hex()}}}))
	waitFor(t, "note deleted", func() bool { return !e.stored(note.ID) })
	refusedAsDeleted(t, cl, note, "re-upload by its author")

	// anyone else delivering it, such as a stranger's client, is refused too
	other := e.dial()
	other.auth(e.addMember())
	refusedAsDeleted(t, other, note, "re-upload by another member")
	if e.stored(note.ID) {
		t.Fatal("deleted note stored again")
	}
}

// a kind 5 from someone else must not block an event the relay does not
// have yet
func TestOthersDeletionDoesNotPreBlock(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	gsk := e.addMember()
	griefer := e.dial()
	griefer.auth(gsk)
	now := nostr.Now()
	note := signed(e.member, nostr.Event{Kind: 1, CreatedAt: now, Content: "mine"})
	article := signed(e.member, nostr.Event{Kind: 30023, CreatedAt: now, Tags: nostr.Tags{{"d", "post"}}, Content: "text"})
	addr := "30023:" + nostr.GetPublicKey(e.member).Hex() + ":post"
	mustPublish(t, griefer, signed(gsk, nostr.Event{Kind: 5, CreatedAt: now + 365*24*3600,
		Tags: nostr.Tags{{"e", note.ID.Hex()}, {"a", addr}}}))

	cl := e.dial()
	cl.auth(e.member)
	mustPublish(t, cl, note)
	mustPublish(t, cl, article)
	if !e.stored(note.ID) || !e.stored(article.ID) {
		t.Fatal("author's events not stored")
	}
}

// deleting an address deletes the versions up to the kind 5's created_at;
// a newer version is welcome
func TestDeletedAddressKeepsNewerVersions(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	cl := e.dial()
	cl.auth(e.member)
	now := nostr.Now()
	v1 := signed(e.member, nostr.Event{Kind: 30023, CreatedAt: now - 20, Tags: nostr.Tags{{"d", "post"}}, Content: "v1"})
	mustPublish(t, cl, v1)
	addr := "30023:" + nostr.GetPublicKey(e.member).Hex() + ":post"
	mustPublish(t, cl, signed(e.member, nostr.Event{Kind: 5, CreatedAt: now - 10, Tags: nostr.Tags{{"a", addr}}}))
	waitFor(t, "v1 deleted", func() bool { return !e.stored(v1.ID) })
	refusedAsDeleted(t, cl, v1, "deleted version")
	same := signed(e.member, nostr.Event{Kind: 30023, CreatedAt: now - 10, Tags: nostr.Tags{{"d", "post"}}, Content: "v1b"})
	refusedAsDeleted(t, cl, same, "version as old as the deletion")
	v2 := signed(e.member, nostr.Event{Kind: 30023, CreatedAt: now, Tags: nostr.Tags{{"d", "post"}}, Content: "v2"})
	mustPublish(t, cl, v2)
	if !e.stored(v2.ID) {
		t.Fatal("newer version not stored")
	}

	// a replaceable kind's address has an empty d
	p1 := signed(e.member, nostr.Event{Kind: 0, CreatedAt: now - 20, Content: `{}`})
	mustPublish(t, cl, p1)
	mustPublish(t, cl, signed(e.member, nostr.Event{Kind: 5, CreatedAt: now - 10,
		Tags: nostr.Tags{{"a", "0:" + nostr.GetPublicKey(e.member).Hex() + ":"}}}))
	waitFor(t, "profile deleted", func() bool { return !e.stored(p1.ID) })
	refusedAsDeleted(t, cl, p1, "deleted profile")
}

// a gift wrap is signed by a throwaway key, so its recipient deletes it
func TestRecipientDeletesGiftWrap(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	rsk := e.addMember()
	osk := e.addMember()
	wrap := signed(nostr.Generate(), nostr.Event{Kind: nostr.KindGiftWrap, CreatedAt: nostr.Now(),
		Tags: nostr.Tags{{"p", nostr.GetPublicKey(rsk).Hex()}}, Content: "sealed"})
	cl := e.dial()
	cl.auth(e.member)
	mustPublish(t, cl, wrap)

	// a third key can neither delete it nor block it
	other := e.dial()
	other.auth(osk)
	if ok, _ := other.publishEvent(signed(osk, nostr.Event{Kind: 5, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"e", wrap.ID.Hex()}}})); ok {
		t.Fatal("a stranger to the wrap deleted it")
	}
	if !e.stored(wrap.ID) {
		t.Fatal("wrap deleted by a third key")
	}

	rcl := e.dial()
	rcl.auth(rsk)
	mustPublish(t, rcl, signed(rsk, nostr.Event{Kind: 5, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"e", wrap.ID.Hex()}}}))
	waitFor(t, "wrap deleted", func() bool { return !e.stored(wrap.ID) })
	refusedAsDeleted(t, cl, wrap, "re-uploaded wrap")
}
