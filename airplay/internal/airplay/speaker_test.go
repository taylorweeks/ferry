package airplay

import (
	"math"
	"math/rand/v2"
	"testing"
)

// listen plays a tone that arrives with some jitter from a phone whose clock
// is off, and returns what comes out with how much sound was waiting.
func listen(rate int, seconds, drift, jitter float64, lose func(n int) bool) (out []float32, waits []float64, b *soundBuffer) {
	b = new(soundBuffer)
	chance := rand.New(rand.NewPCG(1, 2))
	const pull = 0.01
	due, n := 0.0, 0
	for now := 0.0; now < seconds; now += pull {
		for due < now {
			block := make([]int16, 960)
			for i := range 480 {
				v := int16(16384 * math.Sin(2*math.Pi*1000*float64(n*480+i)/sampleRate))
				block[2*i], block[2*i+1] = v, -v
			}
			if lose == nil || !lose(n) {
				b.write(block)
			}
			n++
			due = float64(n)*480/sampleRate/(1+drift) + chance.Float64()*jitter
		}
		part := make([]float32, 2*int(float64(rate)*pull))
		b.read(part, rate)
		out = append(out, part...)
		waits = append(waits, (float64(b.end)-b.at)/sinceMs)
	}
	return out, waits, b
}

// impurity fits a 1 kHz tone to short stretches and measures what is left.
func impurity(out []float32, rate int) (worst float64) {
	const size = 960
	for from := 0; from+size <= len(out)/2; from += 23 * size {
		left := func(bend float64) float64 {
			var ss, cc, sc, ys, yc, yy float64
			for i := range size {
				s, c := math.Sincos(2 * math.Pi * 1000 * (1 + bend) * float64(i) / float64(rate))
				y := float64(out[2*(from+i)])
				ss, cc, sc, ys, yc, yy = ss+s*s, cc+c*c, sc+s*c, ys+y*s, yc+y*c, yy+y*y
			}
			det := ss*cc - sc*sc
			return (yy - (ys*cc-yc*sc)/det*ys - (yc*ss-ys*sc)/det*yc) / (yy + 1e-9)
		}
		low, high := -0.006, 0.006 // the pitch can be bent a little
		for range 20 {
			a, b := low+(high-low)/3, high-(high-low)/3
			if left(a) < left(b) {
				high = b
			} else {
				low = a
			}
		}
		worst = max(worst, left(low))
	}
	return 10 * math.Log10(worst+1e-12)
}

func mean(v []float64) (sum float64) {
	for _, x := range v {
		sum += x / float64(len(v))
	}
	return sum
}

// The clocks of a phone and a PC differ by less than one part in 10,000.
// Nothing may be lost or repeated because of that, or because of jitter.
func TestSpeaker(t *testing.T) {
	for _, c := range []struct {
		name          string
		rate          int
		drift, jitter float64
		most          float64 // ms that wait on average
	}{
		{"same clock", 48000, 0, 0.001, 24}, {"fast phone", 48000, 1e-4, 0.008, 32}, {"slow phone", 48000, -1e-4, 0.008, 32},
		{"44.1 kHz device", 44100, 1e-4, 0.005, 30}, {"96 kHz device", 96000, -1e-4, 0.005, 30}, {"bad Wi-Fi", 48000, 1e-4, 0.045, 85},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			out, waits, _ := listen(c.rate, 40, c.drift, c.jitter, nil)
			settled := c.rate * 2 * 20
			gaps := 0
			for i := settled; i+2 < len(out); i += 2 {
				if out[i] == 0 && out[i+2] == 0 {
					gaps++
				}
			}
			noise, wait := impurity(out[settled:], c.rate), mean(waits[2000:])
			t.Logf("%.0f ms wait, noise %.0f dB", wait, noise)
			if gaps > 0 || noise > -75 || wait > c.most {
				t.Errorf("%d silent samples", gaps)
			}
		})
	}
}

// After a stall, the sound that piled up must not stay as delay.
func TestSpeakerCatchesUp(t *testing.T) {
	_, waits, b := listen(48000, 2, 0, 0.001, nil)
	before := waits[len(waits)-1]
	b.write(make([]int16, 2*sampleRate/3))
	part := make([]float32, 960)
	for range 500 {
		b.write(make([]int16, 882))
		b.read(part, 48000)
	}
	if now := (float64(b.end) - b.at) / sinceMs; now > before+25 {
		t.Errorf("%.0f ms wait, after %.0f", now, before)
	}
}

func BenchmarkSpeaker(b *testing.B) {
	var s soundBuffer
	in, out := make([]int16, 882), make([]float32, 960)
	for b.Loop() { // 10 ms
		s.write(in)
		s.read(out, 48000)
	}
}
