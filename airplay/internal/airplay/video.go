package airplay

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"sync/atomic"
	"time"
)

const (
	pictureHeader  = 128
	pictureTag     = 16 // room for the encryption tag
	pictureQueue   = 4
	pictureTimeout = 2 * time.Second
	captureTimeout = 8 * time.Second

	slowWrite     = 25 * time.Millisecond
	rateInterval  = 500 * time.Millisecond
	rateRecovery  = 2 * time.Second
	minimumKbps   = 1000
	lowestKbps    = 1800
	highestKbps   = 25000
	pixelsPerKbps = 5000 // each second
)

// picture is one encoded frame in the buffer it is sent from: the header,
// then each H.264 unit after its length.
type picture struct {
	buf    []byte
	at     time.Time // when the screen was read
	key    bool
	config []byte // decoder settings, on key pictures
}

// Video captures and encodes the screen. Pictures are thrown away until
// StreamVideo starts to send them.
type Video struct {
	width, height, fps int
	card               bool // use the graphics card if possible

	cancel   context.CancelFunc
	pictures chan *picture
	free     chan *picture
	ready    chan struct{} // closed at the first usable picture
	done     chan struct{} // closed when capture ends, after err is set
	err      error

	live, wantKey atomic.Bool
	keyless       bool // a key picture was asked for and hasn't come; only capture uses it
	kbps          atomic.Int32
	screen        atomic.Pointer[string] // Windows' name for it, or empty for the main one

	sps, pps, config []byte
}

// StartVideo returns once the encoder has made a picture a TV can start from.
func StartVideo(ctx context.Context, screen string, width, height, fps int, card bool) (*Video, error) {
	ctx, cancel := context.WithCancel(ctx)
	v := &Video{
		width: width, height: height, fps: fps, card: card, cancel: cancel,
		pictures: make(chan *picture, pictureQueue), free: make(chan *picture, pictureQueue+2),
		ready: make(chan struct{}), done: make(chan struct{}),
	}
	v.screen.Store(&screen)
	kbps := (width*height*fps + pixelsPerKbps/2) / pixelsPerKbps
	v.kbps.Store(int32(min(max(kbps, lowestKbps), highestKbps)))
	go func() {
		defer close(v.done)
		v.err = v.capture(ctx)
	}()
	timeout := time.NewTimer(captureTimeout)
	defer timeout.Stop()
	select {
	case <-v.ready:
		return v, nil
	case <-v.done:
		cancel()
		return nil, cmp.Or(v.err, ctx.Err(), io.ErrUnexpectedEOF)
	case <-timeout.C:
		cancel()
		return nil, errors.New("the encoder made no picture")
	}
}

// Show switches to another screen.
func (v *Video) Show(screen string) { v.screen.Store(&screen) }

func (v *Video) Stop() {
	v.cancel()
	<-v.done
}

// units calls f with each H.264 unit in an Annex B stream.
func units(data []byte, f func(unit []byte)) {
	start := []byte{0, 0, 1}
	i := bytes.Index(data, start)
	for i >= 0 {
		data = data[i+3:]
		unit := data
		if i = bytes.Index(data, start); i >= 0 {
			unit = data[:i]
			if i > 0 && unit[i-1] == 0 { // a four-byte start code
				unit = unit[:i-1]
			}
		}
		if len(unit) > 0 {
			f(unit)
		}
	}
}

// settings remembers the encoder's SPS and PPS, and reports if unit was one.
func (v *Video) settings(unit []byte) bool {
	set := &v.sps
	switch unit[0] & 0x1f {
	case 7:
	case 8:
		set = &v.pps
	default:
		return false
	}
	if !bytes.Equal(*set, unit) {
		*set, v.config = bytes.Clone(unit), nil
	}
	return true
}

// decoderConfig builds the AVC decoder record, plus the four bytes that
// AirPlay puts after it.
func (v *Video) decoderConfig() []byte {
	if v.config == nil && len(v.sps) > 3 && len(v.pps) > 0 {
		c := []byte{1, v.sps[1], v.sps[2], v.sps[3], 0xff, 0xe1}
		c = append(binary.BigEndian.AppendUint16(c, uint16(len(v.sps))), v.sps...)
		c = append(binary.BigEndian.AppendUint16(append(c, 1), uint16(len(v.pps))), v.pps...)
		v.config = append(c, 2, 0, 0, 0)
	}
	return v.config
}

// deliver packs one encoded picture and queues it. header holds the encoder's
// settings, for encoders that leave them out of the stream.
func (v *Video) deliver(ctx context.Context, encoded, header []byte, at time.Time) {
	var p *picture
	select {
	case p = <-v.free:
	default:
		p = &picture{buf: make([]byte, pictureHeader, 64<<10)}
	}
	p.buf, p.at, p.key, p.config = p.buf[:pictureHeader], at, false, nil
	clear(p.buf)
	shown := false
	units(encoded, func(unit []byte) {
		kind := unit[0] & 0x1f
		if v.settings(unit) || kind == 9 { // 9 only marks where a picture starts
			return
		}
		shown = shown || kind >= 1 && kind <= 5
		p.key = p.key || kind == 5
		p.buf = append(binary.BigEndian.AppendUint32(p.buf, uint32(len(unit))), unit...)
	})
	if p.key {
		v.keyless = false
		if v.sps == nil || v.pps == nil {
			units(header, func(unit []byte) { v.settings(unit) })
		}
		p.config = v.decoderConfig()
	}
	if p.config != nil {
		select {
		case <-v.ready:
		default:
			close(v.ready)
		}
	}
	if shown && v.live.Load() {
		select {
		case v.pictures <- p:
			return
		case <-ctx.Done():
		}
	}
	v.recycle(p)
}

func (v *Video) recycle(p *picture) {
	select {
	case v.free <- p:
	default:
	}
}

// rate lowers the bitrate while the network is slow to take pictures, then
// brings it back in steps.
type rate struct {
	most, now       int
	slow            bool
	next            time.Time
	calmed, changed time.Time
}

// wrote records how long some bytes took to send, and reports a new bitrate.
func (r *rate) wrote(bytes int, took time.Duration, now time.Time) bool {
	// Key pictures are big, so a while can be fine as long as it was fast.
	kbps := float64(bytes) * 8 / 1000 / took.Seconds()
	r.slow = r.slow || took >= slowWrite && kbps < float64(3*r.now)
	if now.Before(r.next) {
		return false
	}
	slow := r.slow
	r.slow, r.next = false, now.Add(rateInterval)
	before := r.now
	switch {
	case slow:
		r.calmed = time.Time{}
		r.now = max(r.now*3/4, min(minimumKbps, r.most))
	case r.now == r.most:
	case r.calmed.IsZero():
		r.calmed = now
	case now.Sub(r.calmed) >= rateRecovery && now.Sub(r.changed) >= rateRecovery:
		r.calmed = now
		r.now = min(r.now+max(r.now/4, 250), r.most)
	}
	if r.now == before {
		return false
	}
	r.changed = now
	return true
}

// StreamVideo sends pictures until ctx, the capture or the connection ends.
func (s *MirrorSession) StreamVideo(ctx context.Context, v *Video) error {
	v.live.Store(true)
	v.wantKey.Store(true)
	kbps := int(v.kbps.Load())
	speed := rate{most: kbps, now: kbps}
	var config []byte
	for {
		var p *picture
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.failed:
			return s.failure
		case <-v.done:
			return cmp.Or(v.err, io.ErrUnexpectedEOF)
		case p = <-v.pictures:
		}
		if config == nil && p.config == nil {
			v.recycle(p) // a TV can only start from a key picture
			v.wantKey.Store(true)
			continue
		}
		stamp, timeline, err := s.pictureTime(p.at)
		if err != nil {
			return err
		}
		if p.config != nil && !bytes.Equal(p.config, config) {
			if err := s.sendConfig(v, p.config, stamp); err != nil {
				return fmt.Errorf("send video settings: %w", err)
			}
		}
		began := time.Now()
		if err := s.sendPicture(p, stamp, timeline); err != nil {
			return fmt.Errorf("send picture: %w", err)
		}
		if config == nil {
			close(s.firstPicture)
		}
		if p.config != nil {
			config = p.config
		}
		now := time.Now()
		s.lead.sent(now.Sub(p.at), now)
		if speed.wrote(len(p.buf), now.Sub(began), now) {
			log.Printf("video bitrate is now %d kbps", speed.now)
			v.kbps.Store(int32(speed.now))
		}
		v.recycle(p)
	}
}

// pictureTime is when the TV should show a picture, on the TV's clock. Late
// pictures keep their time: later ones build on them, so none can be skipped.
func (s *MirrorSession) pictureTime(at time.Time) (stamp, timeline uint64, err error) {
	if age := time.Since(at); age < -time.Second || age > 30*time.Second {
		return 0, 0, fmt.Errorf("a picture has an impossible age of %v", age)
	}
	stamp, timeline = s.clockAt(at.Add(s.lead.now))
	stamp = max(stamp, s.lastStamp+1)
	s.lastStamp = stamp
	return stamp, timeline, nil
}

// sendConfig sends the decoder settings, which aren't encrypted.
func (s *MirrorSession) sendConfig(v *Video, config []byte, stamp uint64) error {
	b := make([]byte, pictureHeader, pictureHeader+len(config))
	binary.LittleEndian.PutUint32(b, uint32(len(config)))
	copy(b[4:], []byte{1, 0, 0x16, 1})
	binary.LittleEndian.PutUint64(b[8:], stamp)
	for _, at := range []int{16, 40, 56} { // picture size, source and destination
		putFloat32(b[at:], float32(v.width))
		putFloat32(b[at+4:], float32(v.height))
	}
	return s.write(append(b, config...))
}

// sendPicture encrypts a picture in its own buffer and sends it.
func (s *MirrorSession) sendPicture(p *picture, stamp, timeline uint64) error {
	header, size := p.buf[:pictureHeader], len(p.buf)-pictureHeader
	if s.sealer != nil {
		size += pictureTag
	}
	binary.LittleEndian.PutUint32(header, uint32(size))
	if p.key {
		header[5] = 0x10
	}
	binary.LittleEndian.PutUint64(header[8:], stamp)
	binary.LittleEndian.PutUint64(header[40:], timeline)
	if s.sealer != nil {
		var nonce [12]byte
		binary.LittleEndian.PutUint64(nonce[4:], s.sealed)
		s.sealed++
		p.buf = slices.Grow(p.buf, pictureTag)
		header = p.buf[:pictureHeader]
		p.buf = s.sealer.Seal(header, nonce[:], p.buf[pictureHeader:], header)
	} else {
		s.cipher.XORKeyStream(p.buf[pictureHeader:], p.buf[pictureHeader:])
	}
	return s.write(p.buf)
}

func (s *MirrorSession) write(b []byte) error {
	s.dataMu.Lock()
	defer s.dataMu.Unlock()
	_ = s.dataConn.SetWriteDeadline(time.Now().Add(pictureTimeout))
	_, err := s.dataConn.Write(b)
	if err != nil {
		s.fail(err)
	}
	return err
}

// heartbeat keeps the video connection open while the screen is still.
func (s *MirrorSession) heartbeat(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-s.firstPicture:
	}
	beat := make([]byte, pictureHeader)
	beat[4], beat[6] = 2, 0x1e
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if s.write(beat) != nil {
				return
			}
		}
	}
}
