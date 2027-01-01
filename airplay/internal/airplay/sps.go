package airplay

import (
	"bytes"
	"encoding/binary"
)

// showAtOnce changes a decoder's configuration (avcC) to say that pictures
// arrive in the order they are shown. That's always so for a phone's screen,
// but it doesn't say so, and decoders then hold several pictures back.
func showAtOnce(config []byte) []byte {
	if len(config) < 8 || config[5]&31 != 1 {
		return config
	}
	size := int(binary.BigEndian.Uint16(config[6:]))
	if len(config) < 8+size || size < 5 {
		return config
	}
	sps := inOrder(config[8 : 8+size])
	if sps == nil {
		return config
	}
	out := binary.BigEndian.AppendUint16(bytes.Clone(config[:6]), uint16(len(sps)))
	return append(append(out, sps...), config[8+size:]...)
}

// expGolomb reads the numbers that H.264 headers are made of.
func (r *bitReader) expGolomb() int {
	n := 0
	for r.bit() == 0 {
		if n++; n > 31 || r.over() {
			return 0
		}
	}
	return 1<<n - 1 + r.bits(n)
}

// inOrder rewrites a sequence parameter set, or returns nil if it can't.
func inOrder(sps []byte) []byte {
	plain := bytes.ReplaceAll(sps, []byte{0, 0, 3}, []byte{0, 0})
	r := &bitReader{data: plain}
	skip := func(numbers int) {
		for i := 0; i < numbers && !r.over(); i++ { // a phone can claim billions
			r.expGolomb()
		}
	}
	r.bits(8)
	profile := r.bits(8)
	r.bits(16)
	skip(1)
	switch profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		lists := 8
		if r.expGolomb() == 3 {
			lists = 12
			r.bit()
		}
		skip(2)
		r.bit()
		if r.bit() == 1 {
			for i := range lists {
				if r.bit() == 0 {
					continue
				}
				count, last, next := 16, 8, 8
				if i >= 6 {
					count = 64
				}
				for range count {
					if next != 0 {
						v := r.expGolomb() // signed: 0, 1, -1, 2, -2
						if v&1 == 1 {
							v = (v + 1) / 2
						} else {
							v = -v / 2
						}
						next = (last + v + 256) & 255
					}
					if next != 0 {
						last = next
					}
				}
			}
		}
	}
	skip(1)
	switch r.expGolomb() {
	case 0:
		skip(1)
	case 1:
		r.bit()
		skip(2)
		skip(r.expGolomb())
	}
	references := r.expGolomb()
	r.bit()
	skip(2)
	if r.bit() == 0 {
		r.bit()
	}
	r.bit()
	if r.bit() == 1 {
		skip(4)
	}

	// Copy up to here, and end it in our own way.
	extra := r.bit() == 1
	keep := r.at - 1
	if extra {
		if r.bit() == 1 && r.bits(8) == 255 {
			r.bits(32)
		}
		if r.bit() == 1 {
			r.bit()
		}
		if r.bit() == 1 {
			r.bits(4)
			if r.bit() == 1 {
				r.bits(24)
			}
		}
		if r.bit() == 1 {
			skip(2)
		}
		if r.bit() == 1 {
			r.bits(32)
			r.bits(33)
		}
		timed := false
		for range 2 {
			if r.bit() == 1 {
				timed = true
				count := r.expGolomb() + 1
				r.bits(8)
				for i := 0; i < count && !r.over(); i++ {
					skip(2)
					r.bit()
				}
				r.bits(20)
			}
		}
		if timed {
			r.bit()
		}
		r.bit()
		keep = r.at
	}
	if r.over() || references > 16 {
		return nil
	}
	w := bitWriter{}
	from := &bitReader{data: plain}
	for range keep {
		w.write(uint32(from.bit()), 1)
	}
	if !extra {
		w.write(1<<8, 9) // more follows, but not the first eight things
	}
	number := func(v int) {
		n := 0
		for (v+1)>>(n+1) > 0 {
			n++
		}
		w.write(0, uint32(n))
		w.write(uint32(v+1), uint32(n+1))
	}
	w.write(3, 2) // limits follow; motion may cross the edges
	for _, v := range []int{0, 0, 15, 15, 0, max(references, 1)} {
		number(v)
	}
	w.write(1, 1)
	w.finish()
	var out []byte
	zeros := 0
	for _, b := range w.buf {
		if zeros == 2 && b <= 3 {
			out, zeros = append(out, 3), 0
		}
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
		out = append(out, b)
	}
	return out
}
