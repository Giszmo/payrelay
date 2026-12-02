package khatru

import (
	"container/heap"
	"context"
	"iter"
	"slices"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip40"
)

type expiringEvent struct {
	id        nostr.ID
	expiresAt nostr.Timestamp
}

type expiringEventHeap []expiringEvent

func (h expiringEventHeap) Len() int           { return len(h) }
func (h expiringEventHeap) Less(i, j int) bool { return h[i].expiresAt < h[j].expiresAt }
func (h expiringEventHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }

func (h *expiringEventHeap) Push(x interface{}) {
	*h = append(*h, x.(expiringEvent))
}

func (h *expiringEventHeap) Pop() interface{} {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[0 : n-1]
	return x
}

type expirationManager struct {
	events expiringEventHeap
	mu     sync.Mutex

	// a function to query the relay database, generally the same as relay.queryStored
	queryStored func(ctx context.Context, filter nostr.Filter) iter.Seq[nostr.Event]

	// every stored event, for the scan at the start; without it the scan
	// asks queryStored, which returns its one page
	scanAll func() iter.Seq[nostr.Event]

	// a function to delete an event from the relay database, generally the same as relay.DeleteEvent
	deleteEvent func(ctx context.Context, id nostr.ID) error

	// a function to call after an event has been deleted, generally the same as relay.OnEventDeleted
	deleteCallback func(ctx context.Context, id nostr.Event)

	interval        time.Duration
	initialScanDone bool
	kill            chan struct{} // used for manually killing this
	killonce        *sync.Once
}

func (em *expirationManager) stop() {
	em.killonce.Do(func() {
		close(em.kill)
	})
}

func (em *expirationManager) start(ctx context.Context) {
	ticker := time.NewTicker(em.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-em.kill:
			return
		case <-ticker.C:
			if !em.initialScanDone {
				em.initialScan(ctx)
				em.initialScanDone = true
			}

			em.checkExpiredEvents(ctx)
		}
	}
}

// initialScan finds the stored events that expire. It has to see all of
// them: queryStored returns one page, the newest events, and with that alone
// an older event's expiration was forgotten at every restart, for good.
func (em *expirationManager) initialScan(ctx context.Context) {
	ctx = context.WithValue(ctx, internalCallKey, struct{}{})
	src := em.queryStored(ctx, nostr.Filter{})
	if em.scanAll != nil {
		src = em.scanAll()
	}
	// the scan takes its time, and trackEvent must not wait for it
	var found []expiringEvent
	for evt := range src {
		if expiresAt := nip40.GetExpiration(evt.Tags); expiresAt != -1 {
			found = append(found, expiringEvent{
				id:        evt.ID,
				expiresAt: expiresAt,
			})
		}
	}

	em.mu.Lock()
	defer em.mu.Unlock()
	em.events = append(em.events, found...)
	heap.Init(&em.events)
}

func (em *expirationManager) checkExpiredEvents(ctx context.Context) {
	now := nostr.Now()

	// take what is due off the heap first. Deleting takes its time, a store
	// write per event, and every event that arrives with an expiration and
	// every deletion request waits for this lock before it is answered.
	em.mu.Lock()
	var due []nostr.ID
	for em.events.Len() > 0 && em.events[0].expiresAt <= now {
		due = append(due, heap.Pop(&em.events).(expiringEvent).id)
	}
	em.mu.Unlock()

	ctx = context.WithValue(ctx, internalCallKey, struct{}{})
	for _, id := range due {
		if ctx.Err() != nil {
			return
		}
		if nil == em.deleteEvent(ctx, id) && em.deleteCallback != nil {
			for evt := range em.queryStored(ctx, nostr.Filter{IDs: []nostr.ID{id}}) {
				em.deleteCallback(ctx, evt)
			}
		}
	}
}

func (em *expirationManager) trackEvent(id nostr.ID, expiration nostr.Timestamp) {
	if expiration <= 0 {
		return
	}

	em.mu.Lock()
	heap.Push(&em.events, expiringEvent{
		id:        id,
		expiresAt: expiration,
	})
	em.mu.Unlock()
}

func (em *expirationManager) removeEvent(id nostr.ID) {
	em.mu.Lock()
	defer em.mu.Unlock()

	// Find and remove the event from the heap
	for i := 0; i < len(em.events); i++ {
		if em.events[i].id == id {
			heap.Remove(&em.events, i)
			break
		}
	}
}

func (rl *Relay) StartExpirationManager(
	queryStored func(ctx context.Context, filter nostr.Filter) iter.Seq[nostr.Event],
	deleteEvent func(ctx context.Context, id nostr.ID) error,
	onDeleteCallback func(ctx context.Context, evt nostr.Event),
) {
	rl.startExpirationManager(queryStored, deleteEvent, onDeleteCallback, nil)
}

// startExpirationManager is StartExpirationManager with a way to walk every
// stored event for the scan at the start (see initialScan), or nil.
func (rl *Relay) startExpirationManager(
	queryStored func(ctx context.Context, filter nostr.Filter) iter.Seq[nostr.Event],
	deleteEvent func(ctx context.Context, id nostr.ID) error,
	onDeleteCallback func(ctx context.Context, evt nostr.Event),
	scanAll func() iter.Seq[nostr.Event],
) {
	rl.expirationManager = &expirationManager{
		events: make(expiringEventHeap, 0),

		queryStored:    queryStored,
		deleteEvent:    deleteEvent,
		deleteCallback: onDeleteCallback,
		scanAll:        scanAll,

		interval: time.Hour,
		kill:     make(chan struct{}),
		killonce: &sync.Once{},
	}

	go rl.expirationManager.start(rl.ctx)
	rl.Info.AddSupportedNIP("40")
}

func (rl *Relay) DisableExpirationManager() {
	rl.expirationManager.stop()
	rl.expirationManager = nil

	idx := slices.Index(rl.Info.SupportedNIPs, "40")
	if idx != -1 {
		rl.Info.SupportedNIPs[idx] = rl.Info.SupportedNIPs[len(rl.Info.SupportedNIPs)-1]
		rl.Info.SupportedNIPs = rl.Info.SupportedNIPs[0 : len(rl.Info.SupportedNIPs)-1]
	}
}
