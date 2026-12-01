// Package sha1t48 implements the "sha1t48" on-disk format used by the Rust
// crate hibp-bin-fetch, so both tools produce byte-identical files.
//
// Layout: one file per 5-hex-char SHA-1 prefix, named "{PREFIX}.bin"
// (uppercase, e.g. "CBFDA.bin"). Each file is a flat array of 6-byte records,
// no header, sorted ascending, no duplicates. A record is SHA-1 hex chars
// 4..15, i.e. raw SHA-1 bytes [2:8]. The first 4 hex chars are implied by the
// file name; the 5th (low nibble of the prefix) is repeated as the high
// nibble of byte 0.
package sha1t48

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
)

const (
	RecordSize  = 6
	NumPrefixes = 1 << 20 // 00000..FFFFF
	SuffixLen   = 35      // hex chars after the 5-char prefix in a range response
)

// FileName returns the file name for a prefix, e.g. 0xCBFDA -> "CBFDA.bin".
func FileName(prefix uint32) string { return fmt.Sprintf("%05X.bin", prefix) }

// PrefixHex returns the 5-char uppercase hex form of a prefix.
func PrefixHex(prefix uint32) string { return fmt.Sprintf("%05X", prefix) }

// ParsePrefix parses a 5-char hex prefix (any case).
func ParsePrefix(s string) (uint32, error) {
	if len(s) != 5 {
		return 0, fmt.Errorf("prefix %q: want 5 hex chars", s)
	}
	var p uint32
	for i := 0; i < 5; i++ {
		v, ok := hexVal(s[i])
		if !ok {
			return 0, fmt.Errorf("prefix %q: invalid hex", s)
		}
		p = p<<4 | uint32(v)
	}
	return p, nil
}

// ParseRange converts a HIBP range response body ("SUFFIX:COUNT" lines) for
// the given prefix into sorted, de-duplicated sha1t48 records. Lines with
// count 0 (padding entries) are dropped.
func ParseRange(prefix uint32, body []byte) ([]byte, error) {
	if prefix >= NumPrefixes {
		return nil, fmt.Errorf("prefix %X out of range", prefix)
	}
	p4 := byte(prefix & 0xF)
	out := make([]byte, 0, (bytes.Count(body, []byte{'\n'})+1)*RecordSize)

	for len(body) > 0 {
		var line []byte
		if i := bytes.IndexByte(body, '\n'); i >= 0 {
			line, body = body[:i], body[i+1:]
		} else {
			line, body = body, nil
		}
		line = bytes.TrimRight(line, "\r ")
		if len(line) == 0 {
			continue
		}
		colon := bytes.IndexByte(line, ':')
		if colon != SuffixLen {
			return nil, fmt.Errorf("prefix %05X: malformed line %q", prefix, line)
		}
		if cnt := line[colon+1:]; len(cnt) == 1 && cnt[0] == '0' {
			continue // padding entry
		}
		var rec [RecordSize]byte
		h0, ok := hexVal(line[0])
		if !ok {
			return nil, fmt.Errorf("prefix %05X: invalid hex in %q", prefix, line)
		}
		rec[0] = p4<<4 | h0
		for i := 1; i < RecordSize; i++ {
			hi, ok1 := hexVal(line[2*i-1])
			lo, ok2 := hexVal(line[2*i])
			if !ok1 || !ok2 {
				return nil, fmt.Errorf("prefix %05X: invalid hex in %q", prefix, line)
			}
			rec[i] = hi<<4 | lo
		}
		out = append(out, rec[:]...)
	}

	recs := records(out)
	if !sort.IsSorted(recs) {
		sort.Sort(recs)
	}
	return dedupe(out), nil
}

// Validate checks that data is a well-formed, non-empty, strictly ascending
// sha1t48 file.
func Validate(data []byte) error {
	if len(data) == 0 {
		return errors.New("empty file")
	}
	if len(data)%RecordSize != 0 {
		return fmt.Errorf("size %d is not a multiple of %d", len(data), RecordSize)
	}
	for i := RecordSize; i < len(data); i += RecordSize {
		if bytes.Compare(data[i-RecordSize:i], data[i:i+RecordSize]) >= 0 {
			return fmt.Errorf("records not strictly ascending at index %d", i/RecordSize)
		}
	}
	return nil
}

type records []byte

func (r records) Len() int { return len(r) / RecordSize }
func (r records) Less(i, j int) bool {
	return bytes.Compare(r[i*RecordSize:(i+1)*RecordSize], r[j*RecordSize:(j+1)*RecordSize]) < 0
}
func (r records) Swap(i, j int) {
	var tmp [RecordSize]byte
	a, b := r[i*RecordSize:(i+1)*RecordSize], r[j*RecordSize:(j+1)*RecordSize]
	copy(tmp[:], a)
	copy(a, b)
	copy(b, tmp[:])
}

// dedupe removes adjacent duplicate records in place (input must be sorted).
// Truncating to 48 bits can, rarely, collide within one prefix.
func dedupe(data []byte) []byte {
	if len(data) <= RecordSize {
		return data
	}
	w := RecordSize
	for r := RecordSize; r < len(data); r += RecordSize {
		if !bytes.Equal(data[r:r+RecordSize], data[w-RecordSize:w]) {
			copy(data[w:w+RecordSize], data[r:r+RecordSize])
			w += RecordSize
		}
	}
	return data[:w]
}

func hexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	}
	return 0, false
}
