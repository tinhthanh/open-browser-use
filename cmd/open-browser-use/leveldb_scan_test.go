package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// testLevelDBBlock builds an uncompressed LevelDB block (no key sharing, one
// restart point) from key/value pairs.
func testLevelDBBlock(pairs ...[2]string) []byte {
	var b []byte
	for _, kv := range pairs {
		b = binary.AppendUvarint(b, 0)
		b = binary.AppendUvarint(b, uint64(len(kv[0])))
		b = binary.AppendUvarint(b, uint64(len(kv[1])))
		b = append(b, kv[0]...)
		b = append(b, kv[1]...)
	}
	b = binary.LittleEndian.AppendUint32(b, 0) // restart offset
	b = binary.LittleEndian.AppendUint32(b, 1) // restart count
	return b
}

// testSnappyWithCopy Snappy-encodes raw as literal + one 2-byte-offset copy +
// literal: raw[at:at+n] must equal the n bytes `back` positions earlier. This
// mimics how a compressor splits a repeated run out of a UUID.
func testSnappyWithCopy(t *testing.T, raw []byte, at, n, back int) []byte {
	t.Helper()
	if !bytes.Equal(raw[at:at+n], raw[at-back:at-back+n]) {
		t.Fatalf("copy source mismatch: %q vs %q", raw[at:at+n], raw[at-back:at-back+n])
	}
	out := binary.AppendUvarint(nil, uint64(len(raw)))
	literal := func(p []byte) {
		for len(p) > 0 {
			chunk := p
			if len(chunk) > 60 {
				chunk = chunk[:60]
			}
			out = append(out, byte(len(chunk)-1)<<2)
			out = append(out, chunk...)
			p = p[len(chunk):]
		}
	}
	literal(raw[:at])
	out = append(out, byte(n-1)<<2|2)
	out = binary.LittleEndian.AppendUint16(out, uint16(back))
	literal(raw[at+n:])
	return out
}

// testLevelDBTable wraps one Snappy-compressed data block in a minimal sorted
// table: data block, index block, empty metaindex block, footer.
func testLevelDBTable(compressedData []byte) []byte {
	trailer := func(b []byte, kind byte) []byte { return append(append(b, kind), 0, 0, 0, 0) }
	var table []byte
	table = trailer(append(table, compressedData...), levelDBSnappyCompressed)
	dataHandle := binary.AppendUvarint(binary.AppendUvarint(nil, 0), uint64(len(compressedData)))

	indexOffset := len(table)
	index := testLevelDBBlock([2]string{"zzz", string(dataHandle)})
	table = trailer(append(table, index...), levelDBNoCompression)

	metaOffset := len(table)
	meta := testLevelDBBlock()
	table = trailer(append(table, meta...), levelDBNoCompression)

	var footer []byte
	footer = binary.AppendUvarint(footer, uint64(metaOffset))
	footer = binary.AppendUvarint(footer, uint64(len(meta)))
	footer = binary.AppendUvarint(footer, uint64(indexOffset))
	footer = binary.AppendUvarint(footer, uint64(len(index)))
	footer = append(footer, make([]byte, 40-len(footer))...)
	footer = binary.LittleEndian.AppendUint64(footer, levelDBTableMagic)
	return append(table, footer...)
}

// compactedInstanceTable is an .ldb table whose compressed block stores the
// instance id with "-bbbb-" replaced by a back-reference, so the raw file does
// not contain the UUID.
func compactedInstanceTable(t *testing.T, instanceID string) []byte {
	t.Helper()
	block := testLevelDBBlock(
		[2]string{"OPEN_BROWSER_USE_PING", `"x-bbbb-x"`},
		[2]string{"extensionInstanceId", `"` + instanceID + `"`},
	)
	at := bytes.Index(block, []byte(instanceID)) + bytes.Index([]byte(instanceID), []byte("-bbbb-"))
	back := at - bytes.Index(block, []byte("-bbbb-"))
	return testLevelDBTable(testSnappyWithCopy(t, block, at, len("-bbbb-"), back))
}

func TestSnappyDecodeLiteralAndCopies(t *testing.T) {
	// "abcabcabcab": literal "abc", then an overlapping 1-byte-offset copy of 8.
	src := []byte{11, 2 << 2, 'a', 'b', 'c', (8-4)<<2 | 1, 3}
	got, err := snappyDecode(src)
	if err != nil || string(got) != "abcabcabcab" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := snappyDecode([]byte{5, 0, 'a'}); err == nil {
		t.Fatal("expected a length mismatch error")
	}
	if _, err := snappyDecode([]byte{4, 0, 'a', 2<<2 | 1, 9}); err == nil {
		t.Fatal("expected an out-of-range copy error")
	}
}

func TestLevelDBTableContainsCompressedUUID(t *testing.T) {
	id := "22222222-aaaa-bbbb-cccc-1234567890ab"
	table := compactedInstanceTable(t, id)
	if bytes.Contains(table, []byte(id)) {
		t.Fatal("test table should not contain the UUID verbatim")
	}
	if !levelDBFileContains("000005.ldb", table, []byte(id)) {
		t.Fatal("expected the UUID inside the compressed table block")
	}
	if levelDBFileContains("000005.ldb", table, []byte("ffffffff-ffff-ffff-ffff-ffffffffffff")) {
		t.Fatal("unexpected match for another UUID")
	}
	if levelDBFileContains("000003.log", table, []byte(id)) {
		t.Fatal("a .log file is only searched raw")
	}
	if levelDBFileContains("000005.ldb", []byte("not a table"), []byte(id)) {
		t.Fatal("garbage must not match")
	}
}

// A profile whose storage was compacted into a Snappy-compressed table (the
// profile used most, so its LevelDB flushes first) must still resolve.
func TestResolveProfileForInstanceIDCompactedTable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Chrome profile detection is not implemented on windows")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeChromeLocalState(t, home, `{"profile":{"info_cache":{"Default":{"name":"Eva"},"Profile 1":{"name":"Work"}}}}`)
	writeChromeExtensionStorage(t, home, "Default", defaultChromeExtensionID, "11111111-aaaa-bbbb-cccc-1234567890ab")

	id := "22222222-aaaa-bbbb-cccc-1234567890ab"
	base := filepath.Join(home, "Library/Application Support/Google/Chrome")
	if runtime.GOOS == "linux" {
		base = filepath.Join(home, ".config/google-chrome")
	}
	storageDir := filepath.Join(base, "Profile 1", "Local Extension Settings", defaultChromeExtensionID)
	if err := os.MkdirAll(storageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storageDir, "000004.log"), []byte("recent writes without the id"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storageDir, "000005.ldb"), compactedInstanceTable(t, id), 0o600); err != nil {
		t.Fatal(err)
	}

	_, _, _, dir, name, ok := resolveProfileForInstanceID(defaultChromeExtensionID, id)
	if !ok || dir != "Profile 1" || name != "Work" {
		t.Fatalf("expected Profile 1 / Work, got ok=%v dir=%q name=%q", ok, dir, name)
	}
}
