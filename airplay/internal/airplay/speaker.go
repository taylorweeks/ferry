package airplay

import (
	"math"
	"sync"
)

// Speaker plays the sound of a phone's screen on this PC. Sound comes over
// Wi-Fi in bursts, and the phone's clock never runs quite like this PC's. So
// some sound waits here, as little as the network allows, and it plays a tiny
// bit faster or slower to keep it that way.
type Speaker struct {
	mu      sync.Mutex
	closed  bool
	stop    chan struct{} // once it has started
	stopped chan struct{}
	waiting soundBuffer
}

// Play adds 44.1 kHz stereo sound.
func (s *Speaker) Play(samples []int16) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if s.stop == nil {
		s.stop, s.stopped = make(chan struct{}), make(chan struct{})
		go func() {
			defer close(s.stopped)
			s.run()
		}()
	}
	s.waiting.write(samples)
}

func (s *Speaker) Close() {
	s.mu.Lock()
	again := s.closed
	s.closed = true
	s.mu.Unlock()
	if s.stop != nil && !again {
		close(s.stop)
		<-s.stopped
	}
}

// fill makes the next stereo samples for a device with this rate.
func (s *Speaker) fill(out []float32, rate int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waiting.read(out, rate)
}

const (
	bufferFrames = 1 << 15
	sinceMs      = sampleRate / 1000.0

	firstWait   = 32 * sinceMs   // before it starts
	lowestSpare = 7 * sinceMs    // what should be left when there is least
	firstSpare  = 10 * sinceMs   //
	highSpare   = 90 * sinceMs   //
	moreSpare   = 10 * sinceMs   // after it ran dry
	lessSpare   = 0.25 * sinceMs // every time it's checked and all was well
	tooMuch     = 60 * sinceMs   // skip ahead instead of catching up slowly
	checkEvery  = 2 * sampleRate
	mostBend    = 0.004 // a change of pitch that nobody hears
	shortGap    = sampleRate / 4
	fadeFrames  = 128
)

// soundBuffer counts in frames of the phone's sound.
type soundBuffer struct {
	ring    [bufferFrames][2]float32
	end     int64   // where the next sound goes
	at      float64 // what plays next
	speed   float64 // eases toward goal
	goal    float64
	spare   float64
	least   float64 // that was left since the last check
	checked int     // frames since then
	playing bool
	dry     float64 // frames of silence since it ran dry
	faded   int     // how far it has faded in
	from    float64 // where it skips from, while that fades out
	skipped int     // how much of the fade is left
	kernels *kernels
	rate    int
}

func (b *soundBuffer) write(samples []int16) {
	for i := 0; i+1 < len(samples); i += 2 {
		b.ring[b.end%bufferFrames] = [2]float32{float32(samples[i]) / 32768, float32(samples[i+1]) / 32768}
		b.end++
	}
	if over := float64(b.end) - bufferFrames + kernelHalf + 1 - b.at; over > 0 {
		b.at += over
	}
}

func (b *soundBuffer) read(out []float32, rate int) {
	clear(out)
	if b.rate != rate {
		b.rate, b.kernels = rate, newKernels(sampleRate/float64(rate))
	}
	if b.spare == 0 {
		b.spare, b.speed, b.goal = firstSpare, 1, 1
	}
	each := sampleRate / float64(rate)
	frames := len(out) / 2
	if !b.playing {
		b.dry += float64(frames) * each
		wait := max(firstWait, b.spare+22*sinceMs)
		if float64(b.end)-b.at < wait {
			return
		}
		if b.dry < shortGap {
			b.spare = min(b.spare+moreSpare, highSpare)
			wait += moreSpare
		}
		b.at = max(b.at, float64(b.end)-wait)
		b.playing, b.faded, b.skipped = true, 0, 0
		b.least, b.checked = math.Inf(1), 0
	}
	b.speed += (b.goal - b.speed) / 32
	step := each * b.speed
	// It can only look as far as there is sound, so fade out before the end.
	usable := int((float64(b.end) - kernelHalf - b.at) / step)
	for i := range min(frames, usable) {
		l, r := b.kernels.sample(&b.ring, b.at)
		if b.skipped > 0 {
			ol, or := b.kernels.sample(&b.ring, b.from)
			w := float32(b.skipped) / fadeFrames
			l, r = l+(ol-l)*w, r+(or-r)*w
			b.from += step
			b.skipped--
		}
		gain := float32(1)
		if b.faded < fadeFrames {
			b.faded++
			gain = float32(b.faded) / fadeFrames
		}
		if left := usable - i; usable < frames && left <= fadeFrames {
			gain *= float32(left-1) / fadeFrames
		}
		out[2*i], out[2*i+1] = l*gain, r*gain
		b.at += step
	}
	if usable < frames {
		b.playing, b.dry = false, 0
		b.at = float64(b.end)
		return
	}
	b.least = min(b.least, float64(b.end)-kernelHalf-b.at)
	if b.checked += int(float64(frames) * step); b.checked >= checkEvery {
		b.check()
	}
}

// check looks at how little was left, and steers toward what it should be.
func (b *soundBuffer) check() {
	extra := b.least - b.spare
	if extra > tooMuch {
		b.from, b.skipped = b.at, fadeFrames
		b.at += extra
		extra = 0
	}
	b.goal = 1 + min(max(extra/(2*checkEvery), -mostBend), mostBend)
	b.spare = max(b.spare-lessSpare, lowestSpare)
	b.least, b.checked = math.Inf(1), 0
}

// ---------- reading between the samples ----------

const (
	kernelHalf   = 32
	kernelSize   = 2 * kernelHalf
	kernelPhases = 512
)

// kernels are windowed sincs, one for each of many places between two samples.
type kernels [kernelPhases + 1][kernelSize]float32

// newKernels is for reading every step-th sample.
func newKernels(step float64) *kernels {
	bessel := func(x float64) float64 {
		sum, term := 1.0, 1.0
		for k := 1.0; term > 1e-12*sum; k++ {
			term *= x / (2 * k) * x / (2 * k)
			sum += term
		}
		return sum
	}
	const beta = 8
	limit := 0.96 * min(1, 1/step)
	k := new(kernels)
	for p := range k {
		var sum float64
		var row [kernelSize]float64
		for i := range row {
			x := float64(i-kernelHalf+1) - float64(p)/kernelPhases
			v := limit
			if x != 0 {
				v = math.Sin(math.Pi*limit*x) / (math.Pi * x)
			}
			edge := x / kernelHalf
			row[i] = v * bessel(beta*math.Sqrt(max(1-edge*edge, 0)))
			sum += row[i]
		}
		for i, v := range row {
			k[p][i] = float32(v / sum)
		}
	}
	return k
}

func (k *kernels) sample(ring *[bufferFrames][2]float32, at float64) (l, r float32) {
	whole := math.Floor(at)
	place := (at - whole) * kernelPhases
	p := int(place)
	part := float32(place - float64(p))
	a, b := &k[p], &k[p+1]
	first := int64(whole) - kernelHalf + 1
	for i := range kernelSize {
		if first+int64(i) < 0 {
			continue
		}
		s := &ring[(first+int64(i))&(bufferFrames-1)]
		w := a[i] + (b[i]-a[i])*part
		l += s[0] * w
		r += s[1] * w
	}
	return l, r
}
