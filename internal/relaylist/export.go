package relaylist

import (
	"encoding/json"

	"fiatjaf.com/nostr"
)

// Decode reads an event as a relay sends it, strictly: whatever is not
// written the way NIP-01 says is an error, not something to make the best
// of. It checks neither the id nor the signature.
func Decode(raw json.RawMessage) (nostr.Event, error) { return decode(raw) }
