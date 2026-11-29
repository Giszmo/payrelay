package betterbinary

import (
	"encoding/binary"
	"slices"
)

func TagMatches(evtb []byte, key string, vals []string) bool {
	matches := make([][]byte, 0, len(vals))
	for _, val := range vals {
		match := append([]byte{1, 0, key[0], uint8(len(val)), 0}, val...)
		matches = append(matches, match)
	}

	// walk the tags in sequence: the stored 16-bit offsets wrap past 64 KB
	ntags := int(binary.LittleEndian.Uint16(evtb[137:]))
	curr := 139 + ntags*2
	for t := 0; t < ntags; t++ {
		start := curr
		nitems := int(evtb[curr])
		curr++
		for i := 0; i < nitems; i++ {
			curr += 2 + int(binary.LittleEndian.Uint16(evtb[curr:]))
		}
		if nitems >= 2 {
			for _, match := range matches {
				if len(evtb) >= start+1+len(match) && slices.Equal(evtb[start+1:start+1+len(match)], match) {
					return true
				}
			}
		}
	}
	return false
}
