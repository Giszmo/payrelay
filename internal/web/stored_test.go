package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
)

type fakeStored struct {
	list          StoredList
	who           nostr.PubKey
	removed, lets []nostr.ID
}

func (f *fakeStored) List(pk nostr.PubKey) (StoredList, error) { f.who = pk; return f.list, nil }
func (f *fakeStored) RemoveOwn(pk nostr.PubKey, ids []nostr.ID) (int, int64, error) {
	f.who, f.removed = pk, ids
	return len(ids), 10, nil
}
func (f *fakeStored) LetGo(pk nostr.PubKey, ids []nostr.ID) (int, int64, error) {
	f.who, f.lets = pk, ids
	return len(ids), 20, nil
}

// The member's list comes compact and only to its signer, and the ids it
// sends back reach the book as the signer's, for the action it names.
func TestStoredAPI(t *testing.T) {
	_, _, _, s := newSite(t)
	f := &fakeStored{}
	s.Stored = f
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)
	other := nostr.GetPublicKey(nostr.Generate())
	var id1, id2 nostr.ID
	id1[0], id2[0] = 1, 2
	at := time.Unix(1_800_000_000, 0)
	f.list = StoredList{Keep: 30 * 24 * time.Hour, Events: []StoredEvent{
		{ID: id1, Author: pk, Kind: 1, CreatedAt: 5, Size: 100, Stored: at},
		{ID: id2, Author: other, Kind: 3, CreatedAt: 6, Size: 200, Asked: at, Free: true, Dropped: true},
	}}
	n := 0
	sign := func(method, path string, body []byte) *http.Request {
		n++
		return signed(t, sk, method, srv.URL+path, body, func(e *nostr.Event) { e.Tags = append(e.Tags, nostr.Tag{"nonce", strconv.Itoa(n)}) })
	}

	if code, _ := do(t, must(http.NewRequest("GET", srv.URL+"/api/stored", nil))); code != 401 {
		t.Fatalf("unsigned list: %d", code)
	}
	resp, err := http.DefaultClient.Do(sign("GET", "/api/stored", nil))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Authors []string `json:"authors"`
		Events  [][]any  `json:"events"`
		Keep    int      `json:"keep_days"`
	}
	json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if f.who != pk || got.Keep != 30 || len(got.Authors) != 2 || got.Authors[0] != pk.Hex() || len(got.Events) != 2 {
		t.Fatalf("list: %+v", got)
	}
	want := fmt.Sprint([]any{id2.Hex(), 1.0, 3.0, 6.0, 200.0, 0.0, float64(at.Unix()), 3.0})
	if fmt.Sprint(got.Events[1]) != want {
		t.Fatalf("row %v, want %v", got.Events[1], want)
	}

	body := []byte(`{"ids":["` + id1.Hex() + `","` + id2.Hex() + `"]}`)
	if code, m := do(t, sign("POST", "/api/stored/remove", body)); code != 200 || m["done"] != 2.0 || len(f.removed) != 2 || f.lets != nil {
		t.Fatalf("remove: %d %v", code, m)
	}
	if code, m := do(t, sign("POST", "/api/stored/let-go", body)); code != 200 || m["bytes"] != 20.0 || len(f.lets) != 2 {
		t.Fatalf("let go: %d %v", code, m)
	}
	for _, b := range []string{`{"ids":[]}`, `{"ids":["xyz"]}`, `nope`,
		`{"ids":["` + strings.Repeat(id1.Hex()+`","`, storedMostIDs) + id1.Hex() + `"]}`} {
		if code, _ := do(t, sign("POST", "/api/stored/let-go", []byte(b))); code != 400 {
			t.Errorf("%.40s: %d", b, code)
		}
	}
	// the body is what was signed
	req := sign("POST", "/api/stored/let-go", body)
	req2, _ := http.NewRequest("POST", srv.URL+"/api/stored/let-go", strings.NewReader(`{"ids":["`+id1.Hex()+`"]}`))
	req2.Header = req.Header
	if code, _ := do(t, req2); code != 401 {
		t.Fatalf("a body that was not signed: %d", code)
	}
}

func must(r *http.Request, err error) *http.Request {
	if err != nil {
		panic(err)
	}
	return r
}

// Only the two actions exist, and a relay that keeps what nobody pays for
// lets nothing go.
func TestStoredActions(t *testing.T) {
	_, _, _, s := newSite(t)
	f := &fakeStored{}
	s.Stored = noLetGo{f}
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	sk := nostr.Generate()
	var id nostr.ID
	body := []byte(`{"ids":["` + id.Hex() + `"]}`)
	for i, c := range []struct {
		path string
		code int
	}{{"/api/stored/letgo", 404}, {"/api/stored/delete", 404}, {"/api/stored/let-go", 400}, {"/api/stored/remove", 200}} {
		req := signed(t, sk, "POST", srv.URL+c.path, body, func(e *nostr.Event) { e.Tags = append(e.Tags, nostr.Tag{"nonce", strconv.Itoa(i)}) })
		if code, m := do(t, req); code != c.code {
			t.Errorf("%s: %d %v", c.path, code, m)
		}
	}
	if len(f.removed) != 1 || f.lets != nil {
		t.Fatalf("removed %v, let go of %v", f.removed, f.lets)
	}
}

type noLetGo struct{ *fakeStored }

func (noLetGo) LetGo(nostr.PubKey, []nostr.ID) (int, int64, error) { return 0, 0, ErrNoLetGo }
