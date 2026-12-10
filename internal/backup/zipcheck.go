package backup

import (
	"encoding/binary"
	"io"
	"sort"
)

// The stdlib ZIP reader allocates central directory entries eagerly. Check the
// end records, central directory size/count and local record ranges first.
// Our format deliberately uses Store, data descriptors, no comments and only
// the ZIP64 extension when required. This excludes compression bombs.
func preflightZIP(r io.ReaderAt, size int64) (int, int64, error) {
	fail := func() (int, int64, error) { return 0, 0, ErrArchive }
	if size < 22 {
		return fail()
	}
	eocd := make([]byte, 22)
	end := size - 22
	if _, err := r.ReadAt(eocd, end); err != nil || u32(eocd) != 0x06054b50 || u16(eocd[4:]) != 0 || u16(eocd[6:]) != 0 || u16(eocd[8:]) != u16(eocd[10:]) || u16(eocd[20:]) != 0 {
		return fail()
	}
	count := uint64(u16(eocd[10:]))
	centralSize, central := uint64(u32(eocd[12:])), uint64(u32(eocd[16:]))
	centralEnd := uint64(end)
	if count == 0xffff || centralSize == 0xffffffff || central == 0xffffffff {
		if end < 76 {
			return fail()
		}
		loc := make([]byte, 20)
		if _, err := r.ReadAt(loc, end-20); err != nil || u32(loc) != 0x07064b50 || u32(loc[4:]) != 0 || u32(loc[16:]) != 1 {
			return fail()
		}
		off := u64(loc[8:])
		if off != uint64(end-76) {
			return fail()
		}
		record := make([]byte, 56)
		if _, err := r.ReadAt(record, int64(off)); err != nil || u32(record) != 0x06064b50 || u64(record[4:]) != 44 || u32(record[16:]) != 0 || u32(record[20:]) != 0 || u64(record[24:]) != u64(record[32:]) {
			return fail()
		}
		if count != 0xffff && count != u64(record[32:]) || centralSize != 0xffffffff && centralSize != u64(record[40:]) || central != 0xffffffff && central != u64(record[48:]) {
			return fail()
		}
		count = u64(record[32:])
		centralSize = u64(record[40:])
		central = u64(record[48:])
		centralEnd = off
	}
	if count == 0 || count > maxEntries || centralSize > maxCentralBytes || central > centralEnd || centralSize != centralEnd-central || centralSize < count*46 {
		return fail()
	}
	// Validate actual records too, so a forged entry count cannot cause
	// unbounded stdlib allocations or conceal overlapping/local-name records.
	type span struct{ start, end uint64 }
	spans := make([]span, 0, int(count))
	pos := central
	for i := uint64(0); i < count; i++ {
		header := make([]byte, 46)
		if pos > centralEnd || centralEnd-pos < 46 {
			return fail()
		}
		if _, err := r.ReadAt(header, int64(pos)); err != nil || u32(header) != 0x02014b50 {
			return fail()
		}
		flags := u16(header[8:])
		if flags&^uint16(0x0808) != 0 || flags&8 == 0 || u16(header[10:]) != 0 || u16(header[32:]) != 0 || u16(header[34:]) != 0 {
			return fail()
		}
		nameLen, extraLen := uint64(u16(header[28:])), uint64(u16(header[30:]))
		if nameLen < 1 || nameLen > 128 || extraLen > 256 || nameLen+extraLen > centralEnd-pos-46 {
			return fail()
		}
		tail := make([]byte, int(nameLen+extraLen))
		if _, err := r.ReadAt(tail, int64(pos+46)); err != nil {
			return fail()
		}
		name := string(tail[:nameLen])
		extra := tail[nameLen:]
		if name != "manifest.json" && entryLimit(name) == 0 {
			return fail()
		}
		compressed, uncompressed, local := uint64(u32(header[20:])), uint64(u32(header[24:])), uint64(u32(header[42:]))
		needU, needC, needL := uncompressed == 0xffffffff, compressed == 0xffffffff, local == 0xffffffff
		if needU || needC || needL {
			n := 0
			for _, v := range []bool{needU, needC, needL} {
				if v {
					n += 8
				}
			}
			// Older Go writers append a redundant offset after both ZIP64
			// sizes even when that offset already fits in the 32-bit field.
			redundantOffset := needU && needC && !needL && len(extra) == n+12
			if (len(extra) != n+4 && !redundantOffset) || u16(extra) != 1 || int(u16(extra[2:])) != len(extra)-4 {
				return fail()
			}
			v := extra[4:]
			if needU {
				uncompressed = u64(v)
				v = v[8:]
			}
			if needC {
				compressed = u64(v)
				v = v[8:]
			}
			if needL {
				local = u64(v)
			} else if redundantOffset && u64(v) != local {
				return fail()
			}
		} else if len(extra) != 0 {
			return fail()
		}
		limit := entryLimit(name)
		if name == "manifest.json" {
			limit = maxManifestBytes
		}
		if compressed == 0 || compressed != uncompressed || compressed > uint64(limit) || local > central || central-local < 30 {
			return fail()
		}
		lh := make([]byte, 30)
		if _, err := r.ReadAt(lh, int64(local)); err != nil || u32(lh) != 0x04034b50 || u16(lh[6:]) != flags || u16(lh[8:]) != 0 || u32(lh[14:]) != 0 || u32(lh[18:]) != 0 || u32(lh[22:]) != 0 || uint64(u16(lh[26:])) != nameLen {
			return fail()
		}
		le := uint64(u16(lh[28:]))
		if le > 256 || nameLen+le > central-local-30 {
			return fail()
		}
		lt := make([]byte, int(nameLen+le))
		if _, err := r.ReadAt(lt, int64(local+30)); err != nil || string(lt[:nameLen]) != name {
			return fail()
		}
		// Current Go writer emits no local extras for streaming Store.
		// Accept a well-formed local ZIP64 size extension only.
		if le != 0 {
			lx := lt[nameLen:]
			if len(lx) != 20 || u16(lx) != 1 || u16(lx[2:]) != 16 {
				return fail()
			}
		}
		data := local + 30 + nameLen + le
		if data > central || compressed > central-data {
			return fail()
		}
		ddOffset := data + compressed
		// The exact 0xffffffff boundary used 64-bit descriptors in some
		// Go releases and 32-bit descriptors in others.
		candidates := []uint64{16}
		if compressed > 0xffffffff {
			candidates = []uint64{24}
		} else if compressed == 0xffffffff {
			candidates = []uint64{16, 24}
		}
		ddSize := uint64(0)
		for _, candidate := range candidates {
			if ddOffset > central || candidate > central-ddOffset {
				continue
			}
			dd := make([]byte, int(candidate))
			if _, err := r.ReadAt(dd, int64(ddOffset)); err != nil || u32(dd) != 0x08074b50 || u32(dd[4:]) != u32(header[16:]) {
				continue
			}
			if candidate == 16 {
				if uint64(u32(dd[8:])) != compressed || uint64(u32(dd[12:])) != uncompressed {
					continue
				}
			} else if u64(dd[8:]) != compressed || u64(dd[16:]) != uncompressed {
				continue
			}
			ddSize = candidate
			break
		}
		if ddSize == 0 {
			return fail()
		}
		spans = append(spans, span{local, ddOffset + ddSize})
		pos += 46 + nameLen + extraLen
	}
	if pos != centralEnd {
		return fail()
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	next := uint64(0)
	for _, s := range spans {
		if s.start != next || s.end <= s.start {
			return fail()
		}
		next = s.end
	}
	if next != central {
		return fail()
	}
	return int(count), int64(central), nil
}

func u16(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }
func u32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }
func u64(b []byte) uint64 { return binary.LittleEndian.Uint64(b) }
