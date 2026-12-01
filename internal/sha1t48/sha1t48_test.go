package sha1t48

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"strings"
	"testing"
)

// Test vector from the Rust crate hibp-bin-fetch (conversion.rs).
func TestParseRangeCrateVector(t *testing.T) {
	got, err := ParseRange(0xCBFDA, []byte("C6008F9CAB4083784CBD1874F76618D2A97:2254650\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0xAC, 0x60, 0x08, 0xF9, 0xCA, 0xB4}
	if !bytes.Equal(got, want) {
		t.Fatalf("got % X, want % X", got, want)
	}
}

// A record must equal raw SHA-1 bytes [2:8] of the full hash.
func TestRecordIsSHA1Bytes2to8(t *testing.T) {
	sum := sha1.Sum([]byte("password")) // 5BAA61E4C9B93F3F0682250B6CF8331B7EE68FD8
	h := strings.ToUpper(hex.EncodeToString(sum[:]))
	prefix, err := ParsePrefix(h[:5])
	if err != nil {
		t.Fatal(err)
	}
	data, err := ParseRange(prefix, []byte(h[5:]+":10434004\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, sum[2:8]) {
		t.Fatalf("record % X != sha1[2:8] % X", data, sum[2:8])
	}
}

func TestParseRangeSortsDedupesDropsPadding(t *testing.T) {
	body := "FFFFF00000000000000000000000000000A:1\n" +
		"00000000000000000000000000000000001:3\n" +
		"0000000000000000000000000000000000F:2\n" + // same first 11 chars -> dup
		"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA:0\n" // padding
	data, err := ParseRange(0x00001, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 2*RecordSize {
		t.Fatalf("got %d records, want 2", len(data)/RecordSize)
	}
	if err := Validate(data); err != nil {
		t.Fatal(err)
	}
}

func TestParseRangeRejectsGarbage(t *testing.T) {
	if _, err := ParseRange(0, []byte("not a hash line\n")); err == nil {
		t.Fatal("expected error")
	}
}
