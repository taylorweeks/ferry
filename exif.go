package main

import (
	"bytes"
	"encoding/binary"
)

// exifFromHEIC finds the photo details (date, place, camera) inside a HEIC file.
// It returns just the TIFF block, with rotation cleared because the JPG is
// already drawn the right way up. It returns nil if there's nothing usable.
func exifFromHEIC(b []byte) []byte {
	for off := 0; ; {
		i := bytes.Index(b[off:], []byte("Exif\x00\x00"))
		if i < 0 {
			return nil
		}
		off += i + 6
		if t := tiffBlock(b[off:]); t != nil {
			return t
		}
	}
}

func tiffBlock(b []byte) []byte {
	if len(b) < 8 {
		return nil
	}
	var o binary.ByteOrder
	switch string(b[:4]) {
	case "II*\x00":
		o = binary.LittleEndian
	case "MM\x00*":
		o = binary.BigEndian
	default:
		return nil
	}
	const limit = 65000 // must fit in one JPG segment
	size := []int64{0, 1, 1, 2, 4, 8, 1, 1, 2, 4, 8, 4, 8, 4}
	end := int64(8)
	var orient []int64
	todo := []int64{int64(o.Uint32(b[4:]))}
	for n := 0; len(todo) > 0 && n < 16; n++ {
		p := todo[0]
		todo = todo[1:]
		if p == 0 {
			continue
		}
		if p+2 > int64(len(b)) {
			return nil
		}
		count := int64(o.Uint16(b[p:]))
		stop := p + 2 + count*12 + 4
		if stop > int64(len(b)) || stop > limit {
			return nil
		}
		end = max(end, stop)
		for k := int64(0); k < count; k++ {
			e := p + 2 + k*12
			tag, typ := o.Uint16(b[e:]), o.Uint16(b[e+2:])
			num, val := int64(o.Uint32(b[e+4:])), int64(o.Uint32(b[e+8:]))
			if typ == 0 || int(typ) >= len(size) {
				continue
			}
			if l := num * size[typ]; l > 4 {
				if val+l > int64(len(b)) || val+l > limit {
					return nil
				}
				end = max(end, val+l)
			}
			switch tag {
			case 0x8769, 0x8825, 0xA005: // camera details, GPS, interoperability
				todo = append(todo, val)
			case 0x0112:
				if typ == 3 {
					orient = append(orient, e+8)
				}
			}
		}
		todo = append(todo, int64(o.Uint32(b[stop-4:])))
	}
	t := bytes.Clone(b[:end])
	for _, p := range orient {
		o.PutUint16(t[p:], 1)
	}
	return t
}

// withExif puts a TIFF block at the front of a JPG.
func withExif(jpg, tiff []byte) []byte {
	if len(tiff) == 0 || len(tiff) > 65000 || len(jpg) < 4 || jpg[0] != 0xFF || jpg[1] != 0xD8 {
		return jpg
	}
	rest := jpg[2:]
	// Drop the browser's JFIF header; EXIF should come first.
	if rest[0] == 0xFF && rest[1] == 0xE0 && len(rest) > 4 {
		if l := 2 + int(binary.BigEndian.Uint16(rest[2:])); l < len(rest) {
			rest = rest[l:]
		}
	}
	out := []byte{0xFF, 0xD8, 0xFF, 0xE1}
	out = binary.BigEndian.AppendUint16(out, uint16(len(tiff)+8))
	out = append(out, "Exif\x00\x00"...)
	out = append(out, tiff...)
	return append(out, rest...)
}
