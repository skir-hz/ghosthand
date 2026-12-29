package ops

import (
	"strings"
	"unicode/utf8"
)

// UTF8Decoder decodes a byte stream that arrives in arbitrary chunks. Like Python errors="replace", each
// maximal subpart of an ill-formed sequence becomes one U+FFFD, whereas Go itself replaces every byte.
// The output is always valid UTF-8. The zero value is ready to use.
type UTF8Decoder struct {
	pending []byte // Start of a sequence that the next chunk may still complete; at most 3 bytes.
}

// Decode returns the text completed by chunk.
func (d *UTF8Decoder) Decode(chunk []byte) string {
	data := chunk
	if len(d.pending) > 0 {
		data = append(d.pending, chunk...)
		d.pending = nil
	}
	if utf8.Valid(data) {
		return string(data)
	}
	var out strings.Builder
	out.Grow(len(data))
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		if r == utf8.RuneError && size == 1 {
			var complete bool
			if size, complete = malformedPrefix(data); !complete {
				d.pending = append([]byte(nil), data...)
				break
			}
			out.WriteRune(utf8.RuneError)
		} else {
			out.Write(data[:size])
		}
		data = data[size:]
	}
	return out.String()
}

// Flush ends the stream and returns U+FFFD if it was cut off inside a sequence.
func (d *UTF8Decoder) Flush() string {
	if len(d.pending) == 0 {
		return ""
	}
	d.pending = nil
	return string(utf8.RuneError)
}

// malformedPrefix returns the length of the maximal subpart at the start of data, which must not start
// with a valid sequence. complete is false when data ends before the sequence is known to be malformed.
func malformedPrefix(data []byte) (size int, complete bool) {
	need, low, high := 0, byte(0x80), byte(0xbf) // Continuation count and range of the second byte.
	switch lead := data[0]; {
	case lead >= 0xc2 && lead <= 0xdf:
		need = 1
	case lead >= 0xe0 && lead <= 0xef:
		need = 2
		if lead == 0xe0 {
			low = 0xa0 // Overlong.
		} else if lead == 0xed {
			high = 0x9f // Surrogates.
		}
	case lead >= 0xf0 && lead <= 0xf4:
		need = 3
		if lead == 0xf0 {
			low = 0x90 // Overlong.
		} else if lead == 0xf4 {
			high = 0x8f // Beyond U+10FFFF.
		}
	}
	for size = 1; size <= need; size++ {
		if size == len(data) {
			return size, false
		}
		if data[size] < low || data[size] > high {
			break
		}
		low, high = 0x80, 0xbf
	}
	return size, true
}
