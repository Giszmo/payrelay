package betterbinary

import (
	"encoding/binary"
	"fmt"
	"math"

	"fiatjaf.com/nostr"
)

const (
	MaxKind        = math.MaxUint16
	MaxCreatedAt   = math.MaxUint32
	MaxContentSize = math.MaxUint32
	// LongContent in the first byte marks content longer than MaxUint16,
	// whose length takes 4 bytes instead of 2. Records without it read as
	// before, but a reader that predates the flag misreads records with it.
	LongContent     = 1
	MaxTagCount     = math.MaxUint16
	MaxTagItemCount = math.MaxUint8
	MaxTagItemSize  = math.MaxUint16
)

func Measure(evt nostr.Event) int {
	n := 135 // static base

	n += 2 + // tag section length
		2 + // number of tags
		len(evt.Tags)*3 // each tag offset + each tag item count
	for _, tag := range evt.Tags {
		n += len(tag) * 2 // item length for each item in this tag
		for _, item := range tag {
			n += len(item) // actual tag item
		}
	}

	// content length and actual content
	n += 2 + len(evt.Content)
	if len(evt.Content) > math.MaxUint16 {
		n += 2
	}

	return n
}

func Marshal(evt nostr.Event, buf []byte) error {
	buf[0] = 0

	if evt.Kind > MaxKind {
		return fmt.Errorf("kind is too big: %d, max is %d", evt.Kind, uint16(MaxKind))
	}
	binary.LittleEndian.PutUint16(buf[1:3], uint16(evt.Kind))

	if evt.CreatedAt > MaxCreatedAt {
		return fmt.Errorf("created_at is too big: %d, max is %d", evt.CreatedAt, uint32(MaxCreatedAt))
	}
	binary.LittleEndian.PutUint32(buf[3:7], uint32(evt.CreatedAt))

	copy(buf[7:39], evt.ID[:])
	copy(buf[39:71], evt.PubKey[:])
	copy(buf[71:135], evt.Sig[:])

	tagBase := 135
	// buf[135:137] (tagsSectionLength) will be set later when we know the absolute size of the tags section

	ntags := len(evt.Tags)
	if ntags > MaxTagCount {
		return fmt.Errorf("can't encode too many tags: %d, max is %d", ntags, uint16(MaxTagCount))
	}
	binary.LittleEndian.PutUint16(buf[137:139], uint16(ntags))

	tagOffset := 2 + 2 + ntags*2
	for t, tag := range evt.Tags {
		binary.LittleEndian.PutUint16(buf[tagBase+2+2+t*2:], uint16(tagOffset))

		itemCount := len(tag)
		if itemCount > MaxTagItemCount {
			return fmt.Errorf("can't encode a tag with so many items: %d, max is %d", itemCount, uint8(MaxTagItemCount))
		}
		buf[tagBase+tagOffset] = uint8(itemCount)

		itemOffset := 1
		for _, item := range tag {
			itemSize := len(item)
			if itemSize > MaxTagItemSize {
				return fmt.Errorf("tag item is too large: %d, max is %d", itemSize, uint16(MaxTagItemSize))
			}

			binary.LittleEndian.PutUint16(buf[tagBase+tagOffset+itemOffset:], uint16(itemSize))
			copy(buf[tagBase+tagOffset+itemOffset+2:], []byte(item))
			itemOffset += 2 + len(item)
		}
		tagOffset += itemOffset
	}

	tagsSectionLength := tagOffset
	binary.LittleEndian.PutUint16(buf[tagBase:], uint16(tagsSectionLength))

	// content
	contentLength := len(evt.Content)
	if uint64(contentLength) > MaxContentSize {
		return fmt.Errorf("content is too large: %d, max is %d", contentLength, uint32(MaxContentSize))
	}
	if contentLength > math.MaxUint16 {
		buf[0] = LongContent
		binary.LittleEndian.PutUint32(buf[tagBase+tagsSectionLength:], uint32(contentLength))
		copy(buf[tagBase+tagsSectionLength+4:], []byte(evt.Content))
		return nil
	}
	binary.LittleEndian.PutUint16(buf[tagBase+tagsSectionLength:], uint16(contentLength))
	copy(buf[tagBase+tagsSectionLength+2:], []byte(evt.Content))

	return nil
}

func Unmarshal(data []byte, evt *nostr.Event) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("failed to decode binary: %v", r)
		}
	}()

	evt.Kind = nostr.Kind(binary.LittleEndian.Uint16(data[1:3]))
	evt.CreatedAt = nostr.Timestamp(binary.LittleEndian.Uint32(data[3:7]))
	evt.ID = nostr.ID(data[7:39])
	evt.PubKey = nostr.PubKey(data[39:71])
	evt.Sig = [64]byte(data[71:135])

	// tags are read in sequence from the end of the offset table: the
	// stored offsets and section length are 16 bits and wrap once the tags
	// pass 64 KB, which no counting of wraps recovers in every case (a last
	// tag crossing a boundary, or one tag over 64 KB)
	const tagbase = 135
	ntags := int(binary.LittleEndian.Uint16(data[tagbase+2:]))
	evt.Tags = make(nostr.Tags, ntags)
	curr := tagbase + 4 + ntags*2
	for t := range evt.Tags {
		nitems := int(data[curr])
		tag := make(nostr.Tag, nitems)
		curr++
		for i := range tag {
			length := int(binary.LittleEndian.Uint16(data[curr:]))
			tag[i] = string(data[curr+2 : curr+2+length])
			curr += 2 + length
		}
		evt.Tags[t] = tag
	}
	contentStart := curr

	if data[0]&LongContent != 0 {
		contentLength := int(binary.LittleEndian.Uint32(data[contentStart:]))
		evt.Content = string(data[contentStart+4 : contentStart+4+contentLength])
		return err
	}
	contentLength := int(binary.LittleEndian.Uint16(data[contentStart:]))
	evt.Content = string(data[contentStart+2 : contentStart+2+contentLength])

	return err
}
