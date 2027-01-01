package airplay

import (
	"errors"
	"math"
	"math/cmplx"
	"sync"
)

// This decodes AAC-ELD, the sound that comes with an iPhone's screen: 44.1 kHz
// stereo in frames of 480 samples. It follows ISO/IEC 14496-3 and FFmpeg's
// decoder (LGPL-2.1-or-later), without the parts that ELD can't use.

const eldFrame = 480

var errELD = errors.New("damaged sound")

// codebook is a table of Huffman codes. The index of a code is its value.
type codebook struct {
	codes []uint32
	sizes []uint8
	once  sync.Once
	tree  [][2]int16 // a value v is stored as -v-1
}

func (b *codebook) build() {
	b.tree = make([][2]int16, 1, len(b.codes))
	for value, code := range b.codes {
		at := 0
		for left := int(b.sizes[value]) - 1; left >= 0; left-- {
			bit := code >> left & 1
			if left == 0 {
				b.tree[at][bit] = int16(-value - 1)
				break
			}
			if b.tree[at][bit] == 0 {
				b.tree = append(b.tree, [2]int16{})
				b.tree[at][bit] = int16(len(b.tree) - 1)
			}
			at = int(b.tree[at][bit])
		}
	}
}

// bitReader gives zeros past the end, and remembers that it did.
type bitReader struct {
	data []byte
	at   int
}

func (r *bitReader) over() bool { return r.at > 8*len(r.data) }

func (r *bitReader) bit() int {
	i := r.at >> 3
	if i >= len(r.data) {
		r.at++
		return 0
	}
	v := r.data[i] >> (7 - r.at&7) & 1
	r.at++
	return int(v)
}

func (r *bitReader) bits(n int) (v int) {
	for range n {
		v = v<<1 | r.bit()
	}
	return v
}

func (r *bitReader) code(b *codebook) int {
	b.once.Do(b.build)
	for at := int16(0); ; {
		at = b.tree[at][r.bit()]
		if at < 0 {
			return int(-at - 1)
		}
		if at == 0 { // no such code
			r.at = 8*len(r.data) + 1
			return 0
		}
	}
}

const (
	bandZero       = 0
	bandEscape     = 11
	bandNoise      = 13
	bandIntensity2 = 14 // out of phase
	bandIntensity  = 15
)

type eldNoiseFilter struct {
	length, order int
	backwards     bool
	coef          [32]float64
}

type eldChannel struct {
	kind     [len(eldBands)]int     // of each band
	scale    [len(eldBands)]float64 // of each band
	filters  []eldNoiseFilter
	spectrum [eldFrame]float64
	last     [eldFrame]float64     // the spectrum of the frame before
	saved    [3 * eldFrame]float64 // from the frames before
}

// eldDecoder turns frames into sound.
type eldDecoder struct {
	channels [2]eldChannel
	random   uint32
	lost     int // frames in a row
	out      [2 * eldFrame]int16
}

// decode returns the next 480 stereo samples. They are only valid until the
// next call.
func (d *eldDecoder) decode(frame []byte) ([]int16, error) {
	r := &bitReader{data: frame}
	bands := r.bits(6)
	if bands >= len(eldBands) {
		return nil, errELD
	}
	var both [len(eldBands)]bool // bands that hold the middle and the side
	switch r.bits(2) {
	case 1:
		for i := range bands {
			both[i] = r.bit() == 1
		}
	case 2:
		for i := range bands {
			both[i] = true
		}
	case 3:
		return nil, errELD
	}
	for c := range d.channels {
		if err := d.read(&d.channels[c], r, bands); err != nil {
			return nil, err
		}
	}
	left, right := &d.channels[0], &d.channels[1]
	for i := range bands {
		from, to := eldBands[i], eldBands[i+1]
		switch kind := right.kind[i]; {
		case kind >= bandIntensity2: // the right side is the left one, louder or quieter
			by := right.scale[i]
			if (kind == bandIntensity2) != both[i] {
				by = -by
			}
			for k := from; k < to; k++ {
				right.spectrum[k] = left.spectrum[k] * by
			}
		case both[i] && kind < bandNoise && left.kind[i] < bandNoise:
			for k := from; k < to; k++ {
				m, s := left.spectrum[k], right.spectrum[k]
				left.spectrum[k], right.spectrum[k] = m+s, m-s
			}
		}
	}
	d.lost = 0
	for c := range d.channels {
		d.channels[c].smooth(bands)
		d.channels[c].last = d.channels[c].spectrum
		d.channels[c].sound(d.out[c:])
	}
	return d.out[:], nil
}

// guess covers for a lost frame with more of the one before, which fades away.
// Frames overlap, so there is no click.
func (d *eldDecoder) guess() []int16 {
	d.lost++
	for c := range d.channels {
		ch := &d.channels[c]
		for i := range ch.last {
			ch.last[i] *= 0.6
			if d.lost > 6 {
				ch.last[i] = 0
			}
		}
		ch.spectrum = ch.last
		ch.sound(d.out[c:])
	}
	return d.out[:]
}

// silence lets what came before fade out.
func (d *eldDecoder) silence() []int16 {
	d.lost = 6
	return d.guess()
}

// read parses one channel of a frame.
func (d *eldDecoder) read(c *eldChannel, r *bitReader, bands int) error {
	gain := r.bits(8)
	for i := 0; i < bands; {
		kind, end := r.bits(4), i
		for {
			more := r.bits(5)
			end += more
			if more < 31 || r.over() {
				break
			}
		}
		if kind == 12 || end > bands || r.over() {
			return errELD
		}
		for ; i < end; i++ {
			c.kind[i] = kind
		}
	}

	noise, position, firstNoise := gain-90, 0, true
	for i := range bands {
		switch kind := c.kind[i]; {
		case kind == bandZero:
		case kind >= bandIntensity2:
			position += r.code(&eldScaleCodes) - 60
			c.scale[i] = math.Exp2(-float64(position) / 4)
		case kind == bandNoise && firstNoise:
			firstNoise = false
			noise += r.bits(9) - 256
			c.scale[i] = math.Exp2(float64(noise) / 4)
		case kind == bandNoise:
			noise += r.code(&eldScaleCodes) - 60
			c.scale[i] = math.Exp2(float64(noise) / 4)
		default:
			gain += r.code(&eldScaleCodes) - 60
			if gain < 0 || gain > 255 {
				return errELD
			}
			c.scale[i] = math.Exp2(float64(gain-100) / 4)
		}
	}

	c.filters = c.filters[:0]
	if r.bit() == 1 {
		c.readFilters(r)
	}

	clear(c.spectrum[:])
	for i := range bands {
		part := c.spectrum[eldBands[i]:eldBands[i+1]]
		switch kind := c.kind[i]; {
		case kind == bandNoise:
			energy := 0.0
			for k := range part {
				d.random = d.random*1664525 + 1013904223
				part[k] = float64(int32(d.random))
				energy += part[k] * part[k]
			}
			by := c.scale[i] / math.Sqrt(max(energy, 1))
			for k := range part {
				part[k] *= by
			}
		case kind > bandZero && kind <= bandEscape:
			readSpectrum(r, kind, part)
			for k, v := range part {
				if v != 0 {
					part[k] = v * math.Cbrt(math.Abs(v)) * c.scale[i]
				}
			}
		}
	}
	if r.over() {
		return errELD
	}
	return nil
}

func readSpectrum(r *bitReader, book int, part []float64) {
	// How many values a code holds, how many each can be, and which is zero.
	size, base, zero := 2, 0, 0
	switch {
	case book <= 2:
		size, base, zero = 4, 3, 1
	case book <= 4:
		size, base = 4, 3
	case book <= 6:
		base, zero = 9, 4
	case book <= 8:
		base = 8
	case book <= 10:
		base = 13
	default:
		base = 17
	}
	for k := 0; k < len(part); k += size {
		code := r.code(&eldSpectrumCodes[book-1])
		values := part[k : k+size]
		for i := size - 1; i >= 0; i-- {
			values[i] = float64(code%base - zero)
			code /= base
		}
		if zero > 0 {
			continue
		}
		for i, v := range values {
			if v != 0 && r.bit() == 1 {
				values[i] = -v
			}
		}
		if book != bandEscape {
			continue
		}
		for i, v := range values {
			if math.Abs(v) != 16 {
				continue
			}
			n := 4
			for r.bit() == 1 && n < 13 {
				n++
			}
			values[i] = math.Copysign(float64(1<<n+r.bits(n)), v)
		}
	}
}

// readFilters reads the filters that shape noise in time.
func (c *eldChannel) readFilters(r *bitReader) {
	count := r.bits(2)
	if count == 0 {
		return
	}
	fine := r.bit()
	for range count {
		f := eldNoiseFilter{length: r.bits(6), order: r.bits(5)}
		if f.order > 0 {
			f.backwards = r.bit() == 1
			short := r.bit()
			size := 3 + fine - short
			// Turn the angles into the coefficients of a filter.
			var a [33]float64
			for m := 1; m <= f.order; m++ {
				v := r.bits(size)
				if v >= 1<<(size-1) {
					v -= 1 << size
				}
				half := float64(int(4) << fine)
				step := (half - 0.5) / (math.Pi / 2)
				if v < 0 {
					step = (half + 0.5) / (math.Pi / 2)
				}
				k := math.Sin(float64(v) / step)
				next := a
				for i := 1; i < m; i++ {
					next[i] = a[i] + k*a[m-i]
				}
				next[m] = k
				a = next
			}
			copy(f.coef[:], a[1:])
		}
		c.filters = append(c.filters, f)
	}
}

// smooth applies those filters.
func (c *eldChannel) smooth(bands int) {
	most := min(32, bands)
	bottom := len(eldBands) - 1
	for _, f := range c.filters {
		top := bottom
		bottom = max(0, top-f.length)
		from, to := eldBands[min(bottom, most)], eldBands[min(top, most)]
		if f.order == 0 || to <= from {
			continue
		}
		at, step := from, 1
		if f.backwards {
			at, step = to-1, -1
		}
		for n := range to - from {
			v := c.spectrum[at]
			for i := 1; i <= min(n, f.order); i++ {
				v -= c.spectrum[at-i*step] * f.coef[i-1]
			}
			c.spectrum[at] = v
			at += step
		}
	}
}

// sound turns the spectrum into samples, which it writes to every second
// place of out. The transform is mapped to an ordinary one as Chivukula,
// Reznik and Devarajan describe (ICALIP 2008).
func (c *eldChannel) sound(out []int16) {
	const n, half, quarter = eldFrame, eldFrame / 2, eldFrame / 4
	in, saved, w := &c.spectrum, &c.saved, &eldWindow
	for i := 0; i < half; i += 2 {
		in[i], in[n-1-i] = -in[n-1-i], in[i]
		in[i+1], in[n-2-i] = in[n-2-i], -in[i+1]
	}
	var buf [n]float64
	eldTransform(&buf, in)
	for i := 0; i < n; i += 2 {
		buf[i] = -buf[i]
	}
	put := func(i int, v float64) {
		out[2*i] = int16(min(max(math.RoundToEven(v), -32768), 32767))
	}
	win := func(i int) float64 { return float64(w[i-quarter]) }
	for i := quarter; i < half; i++ {
		put(i-quarter, buf[half-1-i]*win(i)+saved[i+half]*win(i+n)-saved[n+half-1-i]*win(i+2*n)-saved[2*n+half+i]*win(i+3*n))
	}
	for i := range half {
		put(quarter+i, buf[i]*win(i+half)-saved[n-1-i]*win(i+half+n)-saved[n+i]*win(i+half+2*n)+saved[3*n-1-i]*win(i+half+3*n))
	}
	for i := range quarter {
		put(half+quarter+i, buf[i+half]*win(i+n)-saved[half-1-i]*win(i+2*n)-saved[n+half+i]*win(i+3*n))
	}
	copy(saved[n:], saved[:2*n])
	copy(saved[:], buf[:])
}

// eldTurns are the points of a circle that the transform needs.
var eldTurns = sync.OnceValue(func() *struct{ edge, circle [eldFrame / 2]complex128 } {
	var t struct{ edge, circle [eldFrame / 2]complex128 }
	for i := range t.edge {
		t.edge[i] = cmplx.Rect(1, -math.Pi*float64(8*i+1)/(8*eldFrame))
		t.circle[i] = cmplx.Rect(1, -4*math.Pi*float64(i)/eldFrame)
	}
	return &t
})

// eldTransform is the middle half of an inverse MDCT, by way of a Fourier
// transform of half the size.
func eldTransform(out, in *[eldFrame]float64) {
	const n = eldFrame
	t := eldTurns()
	var a, b [n / 2]complex128
	for i := range a {
		a[i] = complex(in[2*i], in[n-1-2*i]) * t.edge[i]
	}
	fourier(b[:], a[:], 1, t.circle[:])
	for i, v := range b {
		v *= t.edge[i]
		out[n-1-2*i] = -real(v) / n
		out[2*i] = imag(v) / n
	}
}

// fourier transforms every step-th value of in. circle has as many points as
// the whole transform.
func fourier(out, in []complex128, step int, circle []complex128) {
	n := len(out)
	if n == 1 {
		out[0] = in[0]
		return
	}
	p := 5
	switch {
	case n%4 == 0:
		p = 4
	case n%3 == 0:
		p = 3
	}
	m := n / p
	for i := range p {
		fourier(out[i*m:(i+1)*m], in[i*step:], step*p, circle)
	}
	var part [5]complex128
	for k := range m {
		for i := range p {
			part[i] = out[i*m+k] * circle[i*k*step]
		}
		if p == 4 {
			a, b, c, d := part[0]+part[2], part[0]-part[2], part[1]+part[3], part[1]-part[3]
			d = complex(imag(d), -real(d))
			out[k], out[m+k], out[2*m+k], out[3*m+k] = a+c, b+d, a-c, b-d
			continue
		}
		for j := range p {
			sum := part[0]
			for i := 1; i < p; i++ {
				sum += part[i] * circle[i*j*m*step%len(circle)]
			}
			out[j*m+k] = sum
		}
	}
}
