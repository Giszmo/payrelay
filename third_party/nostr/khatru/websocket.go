package khatru

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"fiatjaf.com/nostr"
	"github.com/fasthttp/websocket"
	"github.com/puzpuzpuz/xsync/v3"
)

type WebSocket struct {
	conn  *websocket.Conn
	mutex sync.Mutex

	writeWait time.Duration

	// original request
	Request *http.Request

	// this Context will be canceled whenever the connection is closed from the client side or server-side.
	Context context.Context
	cancel  context.CancelFunc

	// nip42
	Challenge        string
	AuthedPublicKeys []nostr.PubKey
	authLock         sync.Mutex

	// readLimit caps each incoming message; see SetReadLimit
	readLimit atomic.Int64
	receiving atomic.Bool

	// nip77
	negentropySessions *xsync.MapOf[string, *NegentropySession]
	negentropySem      chan struct{}
}

func (ws *WebSocket) dropNegentropySession(id string) {
	if old, loaded := ws.negentropySessions.LoadAndDelete(id); loaded {
		old.releaseSlot()
	}
}

// SetReadLimit sets the largest message this connection may send from its
// next message on (it starts at the relay's MaxMessageSize). A message over
// the limit closes the connection, as the websocket read limit would.
func (ws *WebSocket) SetReadLimit(n int64) { ws.readLimit.Store(n) }

// Receiving tells whether a message has begun to arrive and is not read to
// its end yet: the client is busy sending, not idle.
func (ws *WebSocket) Receiving() bool { return ws.receiving.Load() }

var errReadLimit = errors.New("websocket: read limit exceeded")

// tooLarge is a message over the read limit that was discarded, with the
// event id found in it, if any.
type tooLarge struct{ id string }

// eventID finds an EVENT's id key: an unescaped quote after { or , can only
// be structural, so this never matches inside a string.
var eventID = regexp.MustCompile(`[{,]\s*"id"\s*:\s*"([0-9a-f]{64})"`)

// idWindow is kept from one chunk to the next while draining, so an id key
// split between chunks is still found: longer than any eventID match.
const idWindow = 128

// findID searches what is drained for the id: clients such as nostr-tools
// write it after the content, so it is often past the kept part.
type findID struct {
	id   string
	tail []byte
}

func (f *findID) Write(p []byte) (int, error) {
	if f.id == "" {
		buf := append(f.tail, p...)
		if m := eventID.FindSubmatch(buf); m != nil {
			f.id = string(m[1])
		}
		f.tail = append(f.tail[:0], buf[max(0, len(buf)-idWindow):]...)
	}
	return len(p), nil
}

// readMessage is the websocket's ReadMessage, but checking the limit that
// holds when the message starts, so SetReadLimit needs no lock against the
// read loop. A message over the limit but within drain is read to the end
// without being kept and returned as a *tooLarge, so the client hears why;
// past drain (or with drain 0) the connection closes, as the websocket read
// limit would.
func (ws *WebSocket) readMessage(drain int64) (int, []byte, *tooLarge, error) {
	typ, r, err := ws.conn.NextReader()
	if err != nil {
		return typ, nil, nil, err
	}
	ws.receiving.Store(true)
	defer ws.receiving.Store(false)
	limit := ws.readLimit.Load()
	if limit <= 0 {
		b, err := io.ReadAll(r)
		return typ, b, nil, err
	}
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || int64(len(b)) <= limit {
		return typ, b, nil, err
	}
	if drain > limit {
		f := &findID{}
		f.Write(b)
		b = nil
		n, err := io.Copy(f, io.LimitReader(r, drain-limit))
		if err == nil && limit+1+n <= drain {
			return typ, nil, &tooLarge{id: f.id}, nil
		}
	}
	ws.mutex.Lock()
	ws.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseMessageTooBig, ""), time.Now().Add(time.Second))
	ws.mutex.Unlock()
	return typ, nil, nil, errReadLimit
}

func (ws *WebSocket) GetID() string {
	ptr := uintptr(unsafe.Pointer(ws))
	var id [8]byte
	binary.LittleEndian.PutUint64(id[:], uint64(ptr))
	return base64.RawURLEncoding.EncodeToString(id[:])
}

func (ws *WebSocket) WriteJSON(any any) error {
	if ws == nil {
		return fmt.Errorf("connection doesn't exist")
	}
	ws.mutex.Lock()
	if ws.writeWait > 0 {
		ws.conn.SetWriteDeadline(time.Now().Add(ws.writeWait))
	}
	err := ws.conn.WriteJSON(any)
	ws.mutex.Unlock()
	return err
}

func (ws *WebSocket) WriteMessage(t int, b []byte) error {
	ws.mutex.Lock()
	if ws.writeWait > 0 {
		ws.conn.SetWriteDeadline(time.Now().Add(ws.writeWait))
	}
	err := ws.conn.WriteMessage(t, b)
	ws.mutex.Unlock()
	return err
}
