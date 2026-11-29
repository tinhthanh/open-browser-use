package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
)

// Chrome keeps `chrome.storage.local` in a LevelDB per profile. A value is
// written verbatim to the write-ahead log (*.log), but once LevelDB compacts
// the log into a sorted table (*.ldb) its data blocks are usually
// Snappy-compressed: Snappy replaces repeated byte runs with back-references,
// so a UUID such as "fe7757cc-85f3-47c1-…" may no longer appear as one
// contiguous string. levelDBFileContains therefore falls back to reading the
// table's blocks and searching their decompressed content.

const (
	levelDBTableMagic       = 0xdb4775248b80fb57
	levelDBFooterLen        = 48
	levelDBBlockTrailerLen  = 5 // 1-byte compression type + 4-byte CRC
	levelDBNoCompression    = 0
	levelDBSnappyCompressed = 1
	maxSnappyDecodedLen     = 64 << 20
)

// levelDBFileContains reports whether needle occurs in a LevelDB file, looking
// inside compressed table blocks when a raw byte search misses.
func levelDBFileContains(name string, payload, needle []byte) bool {
	if bytes.Contains(payload, needle) {
		return true
	}
	if !strings.HasSuffix(name, ".ldb") && !strings.HasSuffix(name, ".sst") {
		return false
	}
	found, err := levelDBTableContains(payload, needle)
	return err == nil && found
}

// levelDBTableContains walks a LevelDB sorted table (footer → index block →
// data blocks) and searches every data block after decompression.
func levelDBTableContains(table, needle []byte) (bool, error) {
	if len(table) < levelDBFooterLen {
		return false, errors.New("leveldb table too short")
	}
	footer := table[len(table)-levelDBFooterLen:]
	if binary.LittleEndian.Uint64(footer[levelDBFooterLen-8:]) != levelDBTableMagic {
		return false, errors.New("not a leveldb table")
	}
	_, rest, err := readLevelDBBlockHandle(footer) // metaindex handle (unused)
	if err != nil {
		return false, err
	}
	indexHandle, _, err := readLevelDBBlockHandle(rest)
	if err != nil {
		return false, err
	}
	index, err := readLevelDBBlock(table, indexHandle)
	if err != nil {
		return false, err
	}
	handles, err := levelDBBlockValues(index)
	if err != nil {
		return false, err
	}
	for _, raw := range handles {
		handle, _, err := readLevelDBBlockHandle(raw)
		if err != nil {
			return false, err
		}
		block, err := readLevelDBBlock(table, handle)
		if err != nil {
			return false, err
		}
		if bytes.Contains(block, needle) {
			return true, nil
		}
	}
	return false, nil
}

type levelDBBlockHandle struct {
	offset uint64
	size   uint64
}

func readLevelDBBlockHandle(src []byte) (levelDBBlockHandle, []byte, error) {
	offset, n := binary.Uvarint(src)
	if n <= 0 {
		return levelDBBlockHandle{}, nil, errors.New("bad leveldb block handle")
	}
	size, m := binary.Uvarint(src[n:])
	if m <= 0 {
		return levelDBBlockHandle{}, nil, errors.New("bad leveldb block handle")
	}
	return levelDBBlockHandle{offset: offset, size: size}, src[n+m:], nil
}

// readLevelDBBlock returns a block's content, decompressed when needed.
func readLevelDBBlock(table []byte, handle levelDBBlockHandle) ([]byte, error) {
	end := handle.offset + handle.size
	if end < handle.offset || end+levelDBBlockTrailerLen > uint64(len(table)) {
		return nil, errors.New("leveldb block out of range")
	}
	data := table[handle.offset:end]
	switch table[end] {
	case levelDBNoCompression:
		return data, nil
	case levelDBSnappyCompressed:
		return snappyDecode(data)
	default:
		return nil, errors.New("unsupported leveldb block compression")
	}
}

// levelDBBlockValues returns the values of a block's entries (keys are
// prefix-compressed and not needed here).
func levelDBBlockValues(block []byte) ([][]byte, error) {
	if len(block) < 4 {
		return nil, errors.New("leveldb block too short")
	}
	restarts := int(binary.LittleEndian.Uint32(block[len(block)-4:]))
	limit := len(block) - 4 - 4*restarts
	if restarts < 0 || limit < 0 {
		return nil, errors.New("bad leveldb block restarts")
	}
	var values [][]byte
	for p := 0; p < limit; {
		var fields [3]uint64 // shared key bytes, non-shared key bytes, value length
		for i := range fields {
			v, n := binary.Uvarint(block[p:limit])
			if n <= 0 {
				return nil, errors.New("bad leveldb block entry")
			}
			fields[i] = v
			p += n
		}
		keyEnd := uint64(p) + fields[1]
		valueEnd := keyEnd + fields[2]
		if keyEnd < uint64(p) || valueEnd < keyEnd || valueEnd > uint64(limit) {
			return nil, errors.New("leveldb block entry out of range")
		}
		values = append(values, block[keyEnd:valueEnd])
		p = int(valueEnd)
	}
	return values, nil
}

// snappyDecode decodes a Snappy block (the raw format LevelDB uses, without
// the framing of snappy streams).
func snappyDecode(src []byte) ([]byte, error) {
	decodedLen, n := binary.Uvarint(src)
	if n <= 0 || decodedLen > maxSnappyDecodedLen {
		return nil, errors.New("bad snappy length")
	}
	dst := make([]byte, 0, decodedLen)
	for s := n; s < len(src); {
		tag := src[s]
		var length, offset int
		switch tag & 3 {
		case 0: // literal
			x := int(tag >> 2)
			s++
			if x >= 60 {
				extra := x - 59
				if s+extra > len(src) {
					return nil, errors.New("snappy literal out of range")
				}
				x = 0
				for i := 0; i < extra; i++ {
					x |= int(src[s+i]) << (8 * i)
				}
				s += extra
			}
			length = x + 1
			if length <= 0 || s+length > len(src) {
				return nil, errors.New("snappy literal out of range")
			}
			dst = append(dst, src[s:s+length]...)
			s += length
			continue
		case 1: // copy, 1-byte offset
			if s+2 > len(src) {
				return nil, errors.New("snappy copy out of range")
			}
			length = 4 + int(tag>>2&7)
			offset = int(tag&0xe0)<<3 | int(src[s+1])
			s += 2
		case 2: // copy, 2-byte offset
			if s+3 > len(src) {
				return nil, errors.New("snappy copy out of range")
			}
			length = 1 + int(tag>>2)
			offset = int(binary.LittleEndian.Uint16(src[s+1:]))
			s += 3
		case 3: // copy, 4-byte offset
			if s+5 > len(src) {
				return nil, errors.New("snappy copy out of range")
			}
			length = 1 + int(tag>>2)
			offset = int(binary.LittleEndian.Uint32(src[s+1:]))
			s += 5
		}
		if offset <= 0 || offset > len(dst) || uint64(len(dst)+length) > decodedLen {
			return nil, errors.New("snappy copy out of range")
		}
		for i := 0; i < length; i++ { // byte by byte: a copy may overlap its own output
			dst = append(dst, dst[len(dst)-offset])
		}
	}
	if uint64(len(dst)) != decodedLen {
		return nil, errors.New("snappy length mismatch")
	}
	return dst, nil
}
