package airplay

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"sync"
	"time"
)

// ntpEpoch is the seconds between 1900, where NTP starts, and 1970.
const ntpEpoch = 2208988800

// began is where Ferry's own clock starts.
var began = time.Now()

// errNoClock means the TV offered a network clock but never set it up.
var errNoClock = errors.New("the TV has no PTP clock")

// stampOf writes a duration as seconds and a 32-bit fraction.
func stampOf(d time.Duration) uint64 {
	d = max(d, 0)
	return uint64(d/time.Second)<<32 | uint64(d%time.Second)<<32/uint64(time.Second)
}

// tvClock follows the TV's own clock. The TV puts its time in its replies.
type tvClock struct {
	mu       sync.Mutex
	at       time.Time // when the TV's clock read stamp
	stamp    uint64
	timeline uint64
	ready    chan struct{} // closed once both are known
}

func newTVClock() *tvClock { return &tvClock{ready: make(chan struct{})} }

// replyTime reads the TV's clock from the headers of a reply.
func replyTime(headers map[string]string) (uint64, error) {
	received, err := strconv.ParseUint(headers["x-apple-requestreceivedtimestamp"], 10, 64)
	if err != nil {
		return 0, err
	}
	took, err := strconv.ParseUint(headers["x-apple-processingtime"], 10, 64)
	if err != nil {
		return 0, err
	}
	const most = math.MaxInt64 / uint64(time.Millisecond)
	if received > most || took > most-received {
		return 0, errors.New("the TV's time is out of range")
	}
	return stampOf(time.Duration(received+took) * time.Millisecond), nil
}

func (c *tvClock) start(timeline uint64, headers map[string]string, at time.Time) error {
	stamp, err := replyTime(headers)
	if err != nil {
		return fmt.Errorf("%w: %w", errNoClock, err)
	}
	if timeline == 0 {
		return errNoClock
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stamp, c.at, c.timeline = stamp, at, timeline
	c.signal()
	return nil
}

func (c *tvClock) signal() {
	select {
	case <-c.ready:
	default:
		close(c.ready)
	}
}

// follow switches to another timeline without a jump in time.
func (c *tvClock) follow(timeline uint64, at time.Time) {
	if timeline == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.at.IsZero() {
		c.at, c.stamp = at, stampOf(at.Sub(began))
	}
	c.timeline = timeline
	c.signal()
}

// adjust corrects the clock from a later reply. Replies arrive late, so they
// can look old, but the clock never goes back.
func (c *tvClock) adjust(headers map[string]string, at time.Time) {
	stamp, err := replyTime(headers)
	if err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && !at.Before(c.at) {
		stamp = max(stamp, c.stamp+stampOf(at.Sub(c.at)))
	}
	c.stamp, c.at = stamp, at
}

func (c *tvClock) read(t time.Time) (stamp, timeline uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := t.Sub(c.at)
	if d < 0 {
		return c.stamp - min(stampOf(-d), c.stamp), c.timeline
	}
	return c.stamp + stampOf(d), c.timeline
}

// clockAt converts a local time to the clock this session uses.
func (s *MirrorSession) clockAt(t time.Time) (stamp, timeline uint64) {
	if s.clock != nil {
		return s.clock.read(t)
	}
	return stampOf(t.Sub(began)), 0
}

func ntpNow() uint64 { return stampOf(time.Since(began)) + ntpEpoch<<32 }

// answerNTP tells the TV this PC's time whenever it asks, until conn closes.
func answerNTP(conn net.PacketConn) {
	buf := make([]byte, 128)
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			return
		}
		if n < 32 || buf[0] != 0x80 || buf[1] != 0xd2 {
			continue
		}
		reply := append([]byte{0x80, 0xd3}, buf[2:8]...)
		reply = append(reply, buf[24:32]...)
		now := ntpNow()
		reply = binary.BigEndian.AppendUint64(reply, now)
		reply = binary.BigEndian.AppendUint64(reply, now)
		_, _ = conn.WriteTo(reply, from)
	}
}

// probeNTP starts the exchange with TVs that wait to be asked.
func probeNTP(ctx context.Context, conn net.PacketConn, addr string) {
	to, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return
	}
	for n := byte(1); n <= 3; n++ {
		ask := append([]byte{0x80, 0xd2, 0, n}, make([]byte, 20)...)
		_, _ = conn.WriteTo(binary.BigEndian.AppendUint64(ask, ntpNow()), to)
		if !sleep(ctx, 100*time.Millisecond) {
			return
		}
	}
}
