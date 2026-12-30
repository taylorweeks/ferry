package airplay

import (
	"encoding/binary"
	"math/bits"
)

// Sound is sent as ALAC, a lossless format. Each frame holds 352 samples of
// 16-bit stereo.
const (
	alacBits = 17 // the difference of two channels needs one bit more

	alacShift    = 4 // predictions are in sixteenths
	alacMaxOrder = 4
	alacMixShift = 2 // the channels can be mixed in quarters

	alacHistoryStart = 10
	alacHistoryRate  = 40
	alacHistoryBits  = 9
	alacHistoryMax   = 0xffff
	alacRiceMax      = 14
	alacEscape       = 9 // ones in a row before a number written in full
)

type alacChannel [frameSize]int32

// alacResidual is what a predictor got wrong for one channel.
type alacResidual struct {
	alacChannel
	order int
	bits  int
}

type alacEncoder struct {
	left, right, mixed, trial alacChannel
	first, other, best, rest  alacResidual
}

// Encode writes one frame to out, which needs 4 KB, and returns its size.
func (e *alacEncoder) Encode(out, pcm []byte) int {
	for i := range e.left {
		both := binary.LittleEndian.Uint32(pcm[i*sampleBytes:])
		e.left[i], e.right[i] = int32(int16(both)), int32(int16(both>>16))
	}

	// Try sending left and right, or their difference with a mix of the two,
	// and keep whichever is shortest.
	e.predict(&e.best, &e.left)
	e.predict(&e.rest, &e.right)
	all := e.best // the full mix is the left channel again
	mix, size := int32(0), alacSize(&e.best, &e.rest)
	for i := range e.mixed {
		e.mixed[i] = e.left[i] - e.right[i]
	}
	e.predict(&e.other, &e.mixed)
	for m := int32(1); m <= 1<<alacMixShift; m++ {
		if m == 1<<alacMixShift {
			e.first = all
		} else {
			for i := range e.mixed {
				e.mixed[i] = e.right[i] + (e.left[i]-e.right[i])*m>>alacMixShift
			}
			e.predict(&e.first, &e.mixed)
		}
		if n := alacSize(&e.first, &e.other); n < size {
			mix, size = m, n
			e.best = e.first
		}
	}
	if mix != 0 {
		e.rest = e.other
	}

	w := bitWriter{buf: out[:0]}
	w.write(1, 3) // a pair of channels
	w.write(0, 4+12)
	const plainSize = (3 + 4 + 12 + 4 + 32 + frameSize*32 + 3 + 7) / 8
	if size >= plainSize { // noise gets longer, so send it as it is
		w.write(9, 4)
		w.write(frameSize, 32)
		for i := range e.left {
			w.write(uint32(uint16(e.left[i])), 16)
			w.write(uint32(uint16(e.right[i])), 16)
		}
	} else {
		w.write(8, 4)
		w.write(frameSize, 32)
		w.write(alacMixShift, 8)
		w.write(uint32(mix), 8)
		for _, r := range []*alacResidual{&e.best, &e.rest} {
			w.write(alacShift, 8)
			w.write(4<<5|uint32(r.order), 8)
			coefficients := alacCoefficients(r.order)
			for _, c := range coefficients[:r.order] {
				w.write(uint32(uint16(c)), 16)
			}
		}
		e.best.rice(&w)
		e.rest.rice(&w)
	}
	w.write(7, 3) // the end
	return w.finish()
}

// alacSize is the size of a frame made from two channels, in bytes.
func alacSize(a, b *alacResidual) int {
	const header = 3 + 4 + 12 + 4 + 32 + 8 + 8 + 3
	return (header + a.bits + b.bits + 7) / 8
}

// predict finds the predictor that leaves the least to send.
func (e *alacEncoder) predict(best *alacResidual, samples *alacChannel) {
	best.bits = 1 << 30
	for order := 1; order <= alacMaxOrder; order++ {
		samples.residuals(&e.trial, order)
		r := alacResidual{order: order}
		if n := e.trial.riceBits() + 16 + order*16; n < best.bits {
			r.bits, r.alacChannel = n, e.trial
			*best = r
		}
	}
}

func alacNarrow(v int32) int32 { return v << (32 - alacBits) >> (32 - alacBits) }

// residuals guesses each sample from the ones before it, and keeps what the
// guess got wrong. The guess learns from its errors, as the TV's does too.
func (samples *alacChannel) residuals(out *alacChannel, order int) {
	out[0] = samples[0]
	for i := 1; i <= order; i++ {
		out[i] = alacNarrow(samples[i] - samples[i-1])
	}
	all := alacCoefficients(order)
	coefficients := all[:order]
	for i := order + 1; i < len(samples); i++ {
		past := samples[i-order-1 : i]
		base, sum := past[0], int32(0)
		for tap, c := range coefficients {
			sum += int32(c) * (past[order-tap] - base)
		}
		off := alacNarrow(samples[i] - base - (sum+1<<(alacShift-1))>>alacShift)
		out[i] = off
		if off == 0 {
			continue
		}
		sign := int32(1)
		if off < 0 {
			sign = -1
		}
		left := off * sign
		for tap := order - 1; tap >= 0 && left > 0; tap-- {
			d := (base - past[order-tap]) * sign
			if d > 0 {
				coefficients[tap]--
			} else if d < 0 {
				coefficients[tap]++
				d = -d
			}
			cost := d >> alacShift
			if sign < 0 { // the decoder rounds the other way
				cost = -(-d >> alacShift)
			}
			left -= int32(order-tap) * cost
		}
	}
}

// alacCoefficients starts with a curve through the latest samples.
func alacCoefficients(order int) (c [alacMaxOrder]int16) {
	n := 1
	for tap := range order {
		n = n * (order - tap) / (tap + 1)
		c[tap] = int16(n << alacShift)
		if tap&1 != 0 {
			c[tap] = -c[tap]
		}
	}
	return c
}

// riceCodes calls emit for each number in the Rice code that ALAC uses. How
// numbers are split depends on the size of the ones before.
func (r *alacChannel) riceCodes(emit func(value, divisor, parameter, full uint32, short bool)) {
	history, adjust := uint32(alacHistoryStart), uint32(0)
	for i := 0; i < len(r); {
		k := min(uint32(bits.Len32(history>>alacHistoryBits+3)-1), alacRiceMax)
		folded := uint32(r[i])<<1 ^ uint32(r[i]>>31)
		value := folded - adjust
		emit(value, 1<<k-1, k, alacBits, true)
		i++
		history += alacHistoryRate*folded - alacHistoryRate*history>>alacHistoryBits
		if value > alacHistoryMax {
			history = alacHistoryMax
		}
		adjust = 0
		if history*4 >= 1<<alacHistoryBits || i == len(r) {
			continue
		}
		k = uint32(bits.LeadingZeros32(history)-24) + (history+16)>>6
		run := uint32(0)
		for i < len(r) && r[i] == 0 {
			run++
			i++
		}
		emit(run, (1<<k-1)&(1<<alacRiceMax-1), k, 16, false)
		history, adjust = 0, 1
	}
}

func (r *alacChannel) riceBits() (n int) {
	r.riceCodes(func(value, divisor, k, full uint32, short bool) {
		ones := value / divisor
		switch {
		case ones >= alacEscape:
			n += alacEscape + int(full)
		case short && k == 1:
			n += int(ones) + 1
		case value == ones*divisor:
			n += int(ones + k)
		default:
			n += int(ones + 1 + k)
		}
	})
	return n
}

func (r *alacChannel) rice(w *bitWriter) {
	r.riceCodes(func(value, divisor, k, full uint32, short bool) {
		ones := value / divisor
		if ones >= alacEscape {
			w.write(1<<alacEscape-1, alacEscape)
			w.write(value, full)
			return
		}
		w.write((1<<ones-1)<<1, ones+1)
		if short && k == 1 {
			return
		}
		if left := value - ones*divisor; left == 0 {
			w.write(0, k-1)
		} else {
			w.write(left+1, k)
		}
	})
}

// bitWriter writes numbers of any size, highest bit first.
type bitWriter struct {
	buf  []byte
	held uint64
	n    uint32 // bits held
}

func (w *bitWriter) write(value, size uint32) {
	w.held = w.held<<size | uint64(value)&(1<<size-1)
	w.n += size
	for w.n >= 8 {
		w.n -= 8
		w.buf = append(w.buf, byte(w.held>>w.n))
	}
}

func (w *bitWriter) finish() int {
	if w.n > 0 {
		w.write(0, 8-w.n)
	}
	return len(w.buf)
}
