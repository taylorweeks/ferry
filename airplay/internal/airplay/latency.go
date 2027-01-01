package airplay

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net"
	"sync"
	"time"

	"howett.net/plist"
)

// How far ahead of the TV Ferry runs. Wi-Fi needs more room for jitter.
const (
	videoLead     = 75 * time.Millisecond
	audioLead     = 85 * time.Millisecond
	videoLeadWiFi = 100 * time.Millisecond
	audioLeadWiFi = 170 * time.Millisecond

	// What a TV needs from when a picture was sent until it's on the screen.
	pictureTrip     = 50 * time.Millisecond
	pictureTripWiFi = 60 * time.Millisecond
	leastVideoLead  = 55 * time.Millisecond
	mostVideoLead   = 150 * time.Millisecond
	videoLeadEvery  = 5 * time.Second

	// Some encoders keep a picture until the next one, so on a still screen it
	// can be this old. That says nothing about the network.
	oldPicture = 250 * time.Millisecond
)

// How much the sound's lead can be shortened, in steps. On Wi-Fi it starts
// with some of that, so that the sound stays near the picture. A TV that
// reports how it's going decides the rest.
var (
	leadSteps     = []time.Duration{0, 4 * time.Millisecond, 10 * time.Millisecond, 14 * time.Millisecond, 20 * time.Millisecond}
	leadStepsWiFi = []time.Duration{0, 10 * time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond, 40 * time.Millisecond,
		50 * time.Millisecond, 60 * time.Millisecond, 70 * time.Millisecond}
)

const (
	startWiFi         = 3
	startWiFiReported = 5
)

// pictureLead is how long after Windows drew a picture the TV should show it:
// no longer than this PC, the network and the TV need.
type pictureLead struct {
	now, trip time.Duration
	worst     time.Duration // since the last check
	check     time.Time
}

// sent notes that a picture was this old when it had been sent.
func (l *pictureLead) sent(age time.Duration, now time.Time) {
	if age > oldPicture {
		return
	}
	need := min(max(age+l.trip, leastVideoLead), mostVideoLead)
	l.worst = max(l.worst, need)
	if need > l.now { // one slow picture shouldn't decide everything
		l.now += (need - l.now) / 2
	}
	if l.check.IsZero() {
		l.check = now
	}
	if now.Sub(l.check) >= videoLeadEvery {
		l.now -= max(l.now-l.worst, 0) / 2
		l.worst, l.check = 0, now
	}
}

const (
	reportWindow     = 60 // seconds of reports to look at
	reportMinimum    = 5
	maxReport        = 1 << 20
	reportHeaderSize = 32
)

// soundReport is how one stretch of sound went on the TV.
type soundReport struct {
	seconds  uint64
	deadline int64 // smallest time to spare, in ms
	glitches float64
}

// latency is how long the TV holds sound before playing it.
type latency struct {
	mu       sync.Mutex
	base     time.Duration
	steps    []time.Duration
	step     int
	adaptive bool
	reports  []soundReport
	changed  chan struct{}
}

func newLatency(base time.Duration, adaptive bool) latency {
	steps, step := leadSteps, 0
	if base == audioLeadWiFi {
		steps, step = leadStepsWiFi, startWiFi
		if adaptive {
			step = startWiFiReported
		}
	}
	return latency{base: base, steps: steps, step: step, adaptive: adaptive, changed: make(chan struct{}, 1)}
}

func leadSamples(d time.Duration) uint32 { return uint32(int64(d) * sampleRate / int64(time.Second)) }

func (l *latency) lead() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.base - l.steps[l.step]
}

func (l *latency) samples() uint32 { return leadSamples(l.lead()) }

func (l *latency) set(step int) {
	if step == l.step {
		return
	}
	l.step, l.reports = step, nil
	select {
	case l.changed <- struct{}{}:
	default:
	}
}

// restore goes back to the safest lead, because sound was sent late.
func (l *latency) restore() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.set(0)
}

func (l *latency) report(r soundReport) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.adaptive {
		return
	}
	l.reports = append([]soundReport{r}, l.reports...)
	var seconds uint64
	var glitches float64
	var spare, spares int64
	for i, r := range l.reports {
		if seconds >= reportWindow {
			l.reports = l.reports[:i]
			break
		}
		seconds += r.seconds
		glitches += r.glitches
		if r.deadline >= 0 {
			spare += r.deadline
			spares++
		}
	}
	if seconds > reportWindow {
		glitches *= reportWindow / float64(seconds)
	}
	if spares > 0 {
		spare /= spares
	}
	switch {
	case l.step > 0 && glitches > 1:
		l.set(0)
	case l.step > 0 && glitches > 0.2:
		l.set(l.step - 1)
	case glitches <= 0 && seconds >= reportWindow && l.step+1 < len(l.steps) &&
		(l.steps[l.step+1]-l.steps[l.step]).Milliseconds() < spare:
		l.set(l.step + 1)
	}
}

// histogram counts sound glitches by how long they were, in ms.
type histogram struct {
	BucketCount                                                 plistFloat
	MinValue, MaxValue, RealMinValue, RealMaxValue, BucketWidth plistFloat
	Samples                                                     []plistFloat
	BucketRanges                                                []plistFloat
}

// within counts the glitches in buckets that lie between from and to.
func (h *histogram) within(from, to float64) (count float64) {
	lower := math.Min(float64(h.MinValue), float64(h.RealMinValue))
	for i, n := range h.Samples {
		upper := math.Max(float64(h.MaxValue), float64(h.RealMaxValue))
		if i+1 < len(h.Samples) {
			upper = float64(h.MinValue) + float64(i+1)*float64(h.BucketWidth)
			if len(h.BucketRanges) == len(h.Samples) {
				upper = float64(h.BucketRanges[i+1])
			}
		}
		if from <= lower && upper <= to {
			count += float64(n)
		}
		lower = upper
	}
	return count
}

// parseReport reads a report. ok is false for kinds that don't matter here.
func parseReport(data []byte) (r soundReport, ok bool, err error) {
	var v struct {
		ProtocolVersion, SessionDurationSec, RenderDeadlineMinMs plistFloat
		LiveAdaptiveGlitchHistogram                              *histogram
	}
	if _, err := plist.Unmarshal(data, &v); err != nil {
		return r, false, err
	}
	seconds, deadline, h := float64(v.SessionDurationSec), float64(v.RenderDeadlineMinMs), v.LiveAdaptiveGlitchHistogram
	if v.ProtocolVersion != 1 || seconds < 0 || seconds > math.MaxUint32 {
		return r, false, fmt.Errorf("unknown sound report")
	}
	if seconds < reportMinimum || h == nil {
		return r, false, nil
	}
	if math.Abs(deadline) > math.MaxInt32 || len(h.Samples) == 0 || len(h.Samples) != int(h.BucketCount) {
		return r, false, fmt.Errorf("bad sound report")
	}
	for _, n := range h.Samples {
		if n < 0 || n > math.MaxUint32 {
			return r, false, fmt.Errorf("bad sound report")
		}
	}
	return soundReport{
		seconds: uint64(seconds), deadline: int64(deadline),
		glitches: 0.05*h.within(math.MinInt32, 10) + 0.2*h.within(10, 25) + h.within(25, math.MaxInt32),
	}, true, nil
}

// readReports follows the TV's sound reports until the connection ends.
func (l *latency) readReports(ctx context.Context, conn *sealedConn) error {
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	defer conn.Close()
	for {
		var head [reportHeaderSize]byte
		if _, err := io.ReadFull(conn, head[:]); err != nil {
			return err
		}
		size := int(binary.BigEndian.Uint32(head[:]))
		if size < reportHeaderSize || size > maxReport {
			return fmt.Errorf("sound report of %d bytes", size)
		}
		body := make([]byte, size-reportHeaderSize)
		if _, err := io.ReadFull(conn, body); err != nil {
			return err
		}
		status := uint32(0)
		if string(head[16:20]) == "raup" {
			r, ok, err := parseReport(body)
			if err != nil {
				status = 1
			} else if ok {
				l.report(r)
			}
		}
		if string(head[4:8]) == "sync" { // this kind wants an answer
			binary.BigEndian.PutUint32(head[:], reportHeaderSize)
			copy(head[4:], "rply")
			binary.BigEndian.PutUint32(head[28:], status)
			if _, err := conn.Write(head[:]); err != nil {
				return err
			}
		}
	}
}

// dialReports opens the connection for sound reports. seed picks its keys.
func (c *AirPlayClient) dialReports(port int, seed uint64) (*sealedConn, error) {
	conn, err := net.DialTimeout("tcp", c.peerPort(port), 3*time.Second)
	if err != nil {
		return nil, err
	}
	return newSealedConn(conn, c.PairKeys.SharedSecret, fmt.Sprintf("DataStream-Salt%d", seed),
		"DataStream-Input-Encryption-Key", "DataStream-Output-Encryption-Key"), nil
}
