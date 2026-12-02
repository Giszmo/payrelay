package eventstore

import (
	"iter"

	"fiatjaf.com/nostr"
)

// Store is a persistence layer for nostr events handled by a relay.
type Store interface {
	// Init is called at the very beginning by [Server.Start], after [Relay.Init],
	// allowing a storage to initialize its internal resources.
	Init() error

	// Close must be called after you're done using the store, to free up resources and so on.
	Close()

	// QueryEvents returns events that match the filter
	QueryEvents(filter nostr.Filter, maxLimit int) iter.Seq[nostr.Event]

	// DeleteEvent deletes an event atomically by ID
	DeleteEvent(nostr.ID) error

	// SaveEvent just saves an event, no side-effects.
	SaveEvent(nostr.Event) error

	// ReplaceEvent atomically replaces a replaceable or addressable event.
	// Conceptually it is like a Query->Delete->Save, but streamlined.
	ReplaceEvent(nostr.Event) (deleted []nostr.Event, err error)

	// CountEvents counts all events that match a given filter
	CountEvents(nostr.Filter) (uint32, error)
}

// Tx is a write transaction that takes several events: what it stores and
// deletes is committed together, with one sync of the disk, or not at all.
type Tx interface {
	// SaveEvent is Store.SaveEvent.
	SaveEvent(nostr.Event) error

	// ReplaceEvent is Store.ReplaceEvent, and tells whether evt was stored:
	// it is not when the store has it already or holds a newer version.
	ReplaceEvent(evt nostr.Event) (deleted []nostr.Event, stored bool, err error)

	// DeleteEvent is Store.DeleteEvent, and returns the event it deleted,
	// if there was one.
	DeleteEvent(nostr.ID) (deleted nostr.Event, found bool, err error)

	// HasEvent tells whether the event is stored, as of this transaction.
	HasEvent(nostr.ID) (bool, error)
}

// A Batcher is a Store that can take several writes in one transaction.
// When fn returns an error, or the commit fails, nothing of it is kept.
// After an operation of the Tx failed with anything but ErrDupEvent, fn must
// return an error: the transaction may hold half of that operation.
type Batcher interface {
	Batch(fn func(Tx) error) error
}
