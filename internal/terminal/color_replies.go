package terminal

import (
	"bytes"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	escapeDelay            = 50 * time.Millisecond
	colorReplyFragmentWait = time.Second
	lateColorReplyWait     = 2 * time.Second
	// A reply can contain up to 16 index/RGB pairs, with four digits per component.
	maxColorReplyBody = PaletteSize * len(";255;rgb:ffff/ffff/ffff")
)

var rgbReply = regexp.MustCompile(`^rgb:[0-9a-fA-F]{1,4}/[0-9a-fA-F]{1,4}/[0-9a-fA-F]{1,4}$`)

type colorMask uint32

const (
	foregroundBit colorMask = 1 << PaletteSize
	backgroundBit colorMask = foregroundBit << 1
	dynamicBits             = foregroundBit | backgroundBit
	paletteBits   colorMask = foregroundBit - 1
)

var replyHeaders = [...]struct {
	prefix []byte
	mask   colorMask
}{
	{[]byte("\x1b]10;"), foregroundBit},
	{[]byte("\x1b]11;"), backgroundBit},
	{[]byte("\x1b]4;"), paletteBits},
}

// colorReplyMask follows the order in which the query frames are written.
func colorReplyMask(frames int) colorMask {
	switch frames {
	case 0:
		return 0
	case 1:
		return foregroundBit
	default:
		return foregroundBit | backgroundBit | (1<<uint(frames-2) - 1)
	}
}

type colorReplies struct {
	colors       Colors
	requested    colorMask
	seen         colorMask
	partial      []byte
	partialUntil time.Time
	lateUntil    time.Time
}

func (r *colorReplies) outstanding() colorMask {
	return r.requested &^ r.seen
}

func (r *colorReplies) needsRelay() bool {
	outstanding := r.outstanding()
	// Keep the original TTY for groups of queries that received no replies at all.
	// A buffered fragment already contains input that the relay must handle.
	return len(r.partial) != 0 ||
		r.seen&dynamicBits != 0 && outstanding&dynamicBits != 0 ||
		r.seen&paletteBits != 0 && outstanding&paletteBits != 0
}

// filter consumes replies matching the session's pending queries and keeps the
// remaining input in order. The same parser spans the query and relay.
func (r *colorReplies) filter(input []byte, probing bool, now time.Time) []byte {
	if r == nil {
		return input
	}
	if !probing && (r.outstanding() == 0 || !now.Before(r.lateUntil)) {
		if len(r.partial) == 0 {
			return input
		}
		return append(r.flushPartial(), input...)
	}
	if len(r.partial) != 0 {
		input = append(r.flushPartial(), input...)
	}
	var keys []byte
	for len(input) != 0 {
		start := bytes.IndexByte(input, '\x1b')
		if start < 0 {
			return append(keys, input...)
		}
		keys = append(keys, input[:start]...)
		input = input[start:]

		allowed := r.requested
		if !probing {
			allowed = r.outstanding()
		}
		length, mask, value := readColorReply(input, allowed)
		switch {
		case length == 0:
			r.partial = bytes.Clone(input)
			wait := colorReplyFragmentWait
			// A lone Escape or Alt+] can also begin a reply. Keep it only briefly.
			if mask == 0 {
				wait = escapeDelay
			}
			r.partialUntil = now.Add(wait)
			return keys
		case length < 0:
			keys = append(keys, input[0])
			input = input[1:]
		default:
			if !r.save(mask, allowed, value) {
				keys = append(keys, input[:length]...)
			}
			input = input[length:]
		}
	}
	return keys
}

func (r *colorReplies) flushPartial() []byte {
	partial := r.partial
	r.partial = nil
	r.partialUntil = time.Time{}
	return partial
}

func (r *colorReplies) flushExpired(now time.Time) []byte {
	if r != nil && len(r.partial) != 0 && (!now.Before(r.partialUntil) || !now.Before(r.lateUntil)) {
		return r.flushPartial()
	}
	return nil
}

// readColorReply returns a positive length for a complete frame, -1 for unrelated
// input, and zero for a prefix. A zero mask indicates that its OSC channel is unknown.
func readColorReply(input []byte, allowed colorMask) (int, colorMask, string) {
	for _, header := range replyHeaders {
		if header.mask&allowed == 0 {
			continue
		}
		if bytes.HasPrefix(input, header.prefix) {
			return readColorReplyBody(input[len(header.prefix):], len(header.prefix), header.mask)
		}
		if bytes.HasPrefix(header.prefix, input) {
			return 0, 0, ""
		}
	}
	return -1, 0, ""
}

func readColorReplyBody(input []byte, headerLength int, mask colorMask) (int, colorMask, string) {
	end := bytes.IndexAny(input, "\x07\x1b")
	if end < 0 || (input[end] == '\x1b' && end+1 == len(input)) {
		body := input
		if end >= 0 {
			body = body[:end]
		}
		if len(body) <= maxColorReplyBody && bytes.IndexFunc(body, invalidColorReplyByte) < 0 {
			return 0, mask, ""
		}
		return -1, 0, ""
	}
	length := headerLength + end + 1
	if input[end] == '\x1b' {
		if input[end+1] != '\\' {
			return -1, 0, ""
		}
		length++
	}
	return length, mask, string(input[:end])
}

func invalidColorReplyByte(c rune) bool {
	return !strings.ContainsRune("0123456789abcdefABCDEFgr:/;", c)
}

func (r *colorReplies) save(mask, allowed colorMask, value string) bool {
	if mask == paletteBits {
		return r.savePaletteReply(allowed, value)
	}
	if !rgbReply.MatchString(value) {
		return false
	}
	if r.seen&mask == 0 {
		if mask == foregroundBit {
			r.colors.Foreground = value
		} else {
			r.colors.Background = value
		}
		r.seen |= mask
	}
	return true
}

func (r *colorReplies) savePaletteReply(allowed colorMask, value string) bool {
	pairs := strings.Split(value, ";")
	if len(pairs)%2 != 0 {
		return false
	}
	palette, seen := r.colors.Palette, r.seen
	var returned colorMask
	for i := 0; i < len(pairs); i += 2 {
		index, err := strconv.ParseUint(pairs[i], 10, 8)
		color := pairs[i+1]
		if err != nil || index >= PaletteSize || !rgbReply.MatchString(color) {
			return false
		}
		bit := colorMask(1 << index)
		returned |= bit
		if seen&bit == 0 {
			palette[index] = color
			seen |= bit
		}
	}
	if returned&r.requested != returned || returned&allowed == 0 {
		return false
	}
	r.colors.Palette, r.seen = palette, seen
	return true
}
