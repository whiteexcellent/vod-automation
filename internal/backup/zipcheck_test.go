package backup

import (
	"encoding/binary"
	"io"
	"testing"
)

// Metadata-only sparse fixture: exercise 4GiB ZIP64 boundaries without
// creating or reading gigabytes of media on the user's computer.
type sparseArchive struct {
	size   int64
	blocks map[int64][]byte
}

func (s sparseArchive) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= s.size {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > s.size-off {
		n = int(s.size - off)
	}
	clear(p[:n])
	for start, b := range s.blocks {
		lo := max(off, start)
		hi := min(off+int64(n), start+int64(len(b)))
		if lo < hi {
			copy(p[lo-off:hi-off], b[lo-start:hi-start])
		}
	}
	if n != len(p) {
		return n, io.EOF
	}
	return n, nil
}
func put16(b []byte, v uint16) { binary.LittleEndian.PutUint16(b, v) }
func put32(b []byte, v uint32) { binary.LittleEndian.PutUint32(b, v) }
func put64(b []byte, v uint64) { binary.LittleEndian.PutUint64(b, v) }
func sparseZIP64(mediaSize uint64, descriptor64, oldExtra bool) (sparseArchive, int64) {
	name := []byte("media/" + assetFile)
	local := make([]byte, 30+len(name))
	put32(local, 0x04034b50)
	put16(local[6:], 8)
	put16(local[26:], uint16(len(name)))
	copy(local[30:], name)
	ddLen := 16
	if descriptor64 {
		ddLen = 24
	}
	dd := make([]byte, ddLen)
	put32(dd, 0x08074b50)
	put32(dd[4:], 1234)
	if descriptor64 {
		put64(dd[8:], mediaSize)
		put64(dd[16:], mediaSize)
	} else {
		put32(dd[8:], uint32(mediaSize))
		put32(dd[12:], uint32(mediaSize))
	}
	ddOffset := int64(len(local)) + int64(mediaSize)
	centralOffset := ddOffset + int64(ddLen)
	extraLen := 20
	if oldExtra {
		extraLen = 28
	}
	central := make([]byte, 46+len(name)+extraLen)
	put32(central, 0x02014b50)
	put16(central[8:], 8)
	put32(central[16:], 1234)
	put32(central[20:], 0xffffffff)
	put32(central[24:], 0xffffffff)
	put16(central[28:], uint16(len(name)))
	put16(central[30:], uint16(extraLen))
	copy(central[46:], name)
	extra := central[46+len(name):]
	put16(extra, 1)
	put16(extra[2:], uint16(extraLen-4))
	put64(extra[4:], mediaSize)
	put64(extra[12:], mediaSize)
	recordOffset := centralOffset + int64(len(central))
	end := make([]byte, 56+20+22)
	put32(end, 0x06064b50)
	put64(end[4:], 44)
	put64(end[24:], 1)
	put64(end[32:], 1)
	put64(end[40:], uint64(len(central)))
	put64(end[48:], uint64(centralOffset))
	loc := end[56:]
	put32(loc, 0x07064b50)
	put64(loc[8:], uint64(recordOffset))
	put32(loc[16:], 1)
	eocd := end[76:]
	put32(eocd, 0x06054b50)
	put16(eocd[8:], 1)
	put16(eocd[10:], 1)
	put32(eocd[12:], uint32(len(central)))
	put32(eocd[16:], 0xffffffff)
	return sparseArchive{size: recordOffset + int64(len(end)), blocks: map[int64][]byte{0: local, ddOffset: dd, centralOffset: central, recordOffset: end}}, centralOffset
}

func TestZIP64MetadataBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		size                   uint64
		descriptor64, oldExtra bool
	}{
		{"over4GiB", 0x100000001, true, false},
		{"exact boundary 32-bit descriptor", 0xffffffff, false, false},
		{"exact boundary 64-bit descriptor", 0xffffffff, true, true},
		{"older writer redundant offset", 0x100000001, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive, offset := sparseZIP64(tc.size, tc.descriptor64, tc.oldExtra)
			count, central, err := preflightZIP(archive, archive.size)
			if err != nil || count != 1 || central != offset {
				t.Fatalf("preflight got count=%d offset=%d err=%v", count, central, err)
			}
		})
	}
	t.Run("oversize", func(t *testing.T) {
		archive, _ := sparseZIP64(uint64(maxMediaBytes)+1, true, false)
		if _, _, err := preflightZIP(archive, archive.size); err == nil {
			t.Fatal("accepted media beyond configured cap")
		}
	})
}
