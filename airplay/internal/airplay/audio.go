package airplay

import (
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	sampleRate  = 44100
	sampleBytes = 4   // two channels of 16 bits
	frameSize   = 352 // samples in one ALAC frame

	alacType = 2 // what AirPlay calls ALAC

	kindAudio      = 0x60
	kindRedundant  = 0x61
	kindSyncNTP    = 0xd4
	kindResend     = 0xd5
	kindResent     = 0xd6
	kindSyncPTP    = 0xd7
	redundantCount = 2 // earlier frames sent again with each new one

	// Keeps packets under one network frame.
	maxDatagram   = 1472
	resendPackets = 512

	minSendLead    = 5 * time.Millisecond
	maxStaleFrames = 128
	burstWindow    = 5 * time.Millisecond
	burstPackets   = 12
	clockJump      = 100 * time.Millisecond
	soundGap       = 30 * time.Millisecond
)

func samplesDuration(n int) time.Duration {
	return time.Duration(n) * time.Second / sampleRate
}

func durationSamples(d time.Duration) int64 {
	n := int64(d) * sampleRate
	if n < 0 {
		return (n - int64(time.Second)/2) / int64(time.Second)
	}
	return (n + int64(time.Second)/2) / int64(time.Second)
}

type pcmBlock struct {
	samples []byte
	at      time.Time // when the first sample was played
	broken  bool      // sound was lost before this block
}

// AudioCapture records what the PC is playing.
type AudioCapture struct {
	cancel   context.CancelFunc
	blocks   chan pcmBlock
	done     chan struct{} // closed when capture ends, after err is set
	err      error
	block    pcmBlock
	used     int    // bytes taken from block
	position uint32 // samples since capture began
}

func StartAudio(ctx context.Context) (*AudioCapture, error) {
	ctx, cancel := context.WithCancel(ctx)
	a := &AudioCapture{cancel: cancel, blocks: make(chan pcmBlock, 24), done: make(chan struct{})}
	ready := make(chan struct{})
	go func() {
		defer close(a.done)
		a.err = a.capture(ctx, func() { close(ready) })
	}()
	select {
	case <-ready:
		return a, nil
	case <-a.done:
		cancel()
		return nil, cmp.Or(a.err, ctx.Err(), io.ErrUnexpectedEOF)
	}
}

func (a *AudioCapture) Stop() {
	a.cancel()
	<-a.done
}

// push queues a block, dropping the oldest one if nobody is reading.
func (a *AudioCapture) push(b pcmBlock) {
	select {
	case a.blocks <- b:
	default:
		select {
		case <-a.blocks:
		default:
		}
		a.blocks <- b
	}
}

// read fills dst with samples that follow each other without a gap. It
// returns when the first one was played, and its position.
func (a *AudioCapture) read(ctx context.Context, dst []byte) (at time.Time, position uint32, err error) {
	for n := 0; n < len(dst); {
		if a.used == len(a.block.samples) {
			var b pcmBlock
			select {
			case b = <-a.blocks:
			case <-ctx.Done():
				return at, 0, ctx.Err()
			case <-a.done:
				return at, 0, cmp.Or(a.err, io.ErrUnexpectedEOF)
			}
			if !a.block.at.IsZero() {
				gap := b.at.Sub(a.block.at.Add(samplesDuration(a.used / sampleBytes)))
				if b.broken || gap.Abs() > soundGap {
					a.position += uint32(max(durationSamples(gap), 0))
					n = 0
				}
			}
			a.block, a.used = b, 0
		}
		if n == 0 {
			at, position = a.block.at.Add(samplesDuration(a.used/sampleBytes)), a.position
		}
		c := copy(dst[n:], a.block.samples[a.used:])
		n += c
		a.used += c
		a.position += uint32(c / sampleBytes)
	}
	return at, position, nil
}

// soundClock turns the capture's sample positions into RTP times.
type soundClock struct {
	offset   uint32
	rtp      uint32    // of the latest frame
	at       time.Time // when that frame was played
	smoothed time.Time // the same, without the jitter of capture callbacks
}

// next returns the RTP time of a frame, and if the TV must reset its clock.
func (c *soundClock) next(at time.Time, position uint32) (rtp uint32, reset bool) {
	rtp = position + c.offset
	reset = at.Before(c.at.Add(-clockJump))
	smoothed := at
	if !reset && rtp-c.rtp == frameSize {
		expected := c.smoothed.Add(samplesDuration(frameSize))
		if off := at.Sub(expected); off.Abs() < clockJump {
			smoothed = expected.Add(off / 64)
		}
	}
	c.rtp, c.at, c.smoothed = rtp, at, smoothed
	return rtp, reset
}

func (c *soundClock) rtpAt(t time.Time) uint32 {
	return c.rtp + uint32(durationSamples(t.Sub(c.smoothed)))
}

// audioStream sends sound packets to the TV.
type audioStream struct {
	data, control     net.PacketConn
	dataTo, controlTo *net.UDPAddr

	aes       cipher.Block // older TVs
	iv        []byte
	sealer    cipher.AEAD // newer TVs
	nonce     uint64
	redundant bool // the TV takes RFC 2198 packets
	burstAt   time.Time
	burst     int

	mu      sync.Mutex
	sent    [resendPackets][]byte // in case the TV asks again
	latency latency
}

func newAudioStream(host string, dataPort, controlPort int, data, control net.PacketConn) (*audioStream, error) {
	ip, err := net.ResolveIPAddr("ip", host)
	if err != nil {
		return nil, err
	}
	return &audioStream{
		data: data, control: control,
		dataTo:    &net.UDPAddr{IP: ip.IP, Zone: ip.Zone, Port: dataPort},
		controlTo: &net.UDPAddr{IP: ip.IP, Zone: ip.Zone, Port: controlPort},
	}, nil
}

func (a *audioStream) secure(key, iv, chachaKey []byte) (err error) {
	switch {
	case chachaKey != nil:
		a.sealer, err = chacha20poly1305.New(chachaKey)
	case len(key) == 16:
		a.iv = iv
		a.aes, err = aes.NewCipher(key)
	}
	return err
}

func (a *audioStream) close() {
	a.data.Close()
	a.control.Close()
}

// packet builds a sound packet in dst. The first plain bytes of the payload
// stay readable.
func (a *audioStream) packet(dst []byte, kind byte, seq uint16, rtp uint32, payload []byte, plain int) []byte {
	dst = append(dst[:0], 0x80, kind)
	dst = binary.BigEndian.AppendUint16(dst, seq)
	dst = binary.BigEndian.AppendUint32(dst, rtp)
	dst = append(dst, 0, 0, 0, 0) // SSRC
	switch {
	case a.sealer != nil:
		dst = append(dst, payload[:plain]...)
		nonce := nonceBytes(a.nonce)
		a.nonce++
		dst = append(a.sealer.Seal(dst[:12+plain], nonce, payload[plain:], dst[4:12]), nonce[4:]...)
	default:
		dst = append(dst, payload...)
		if a.aes == nil {
			break
		}
		secret := dst[12+plain:]
		whole := len(secret) &^ (aes.BlockSize - 1)
		cipher.NewCBCEncrypter(a.aes, a.iv).CryptBlocks(secret[:whole], secret[:whole])
	}
	return dst
}

// pace keeps catching up after a stall from flooding the network.
func (a *audioStream) pace(ctx context.Context) error {
	now := time.Now()
	if wait := a.burstAt.Add(burstWindow).Sub(now); a.burst >= burstPackets && wait > 0 {
		if !sleep(ctx, wait) {
			return ctx.Err()
		}
		now = time.Now()
	}
	if now.Sub(a.burstAt) >= burstWindow {
		a.burstAt, a.burst = now, 0
	}
	a.burst++
	return nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

type soundFrame struct {
	rtp  uint32
	data []byte
}

// redundantPayload puts earlier frames in front of the newest one, as in RFC
// 2198. It also returns how much of it is headers.
func redundantPayload(dst []byte, frames []soundFrame, limit int) (payload []byte, headers int) {
	last := frames[len(frames)-1]
	size, first := 1+len(last.data), len(frames)-1
	for first > 0 {
		f := frames[first-1]
		if last.rtp-f.rtp > 0x3fff || len(f.data) > 0x3ff || size+4+len(f.data) > limit {
			break
		}
		size += 4 + len(f.data)
		first--
	}
	dst = dst[:0]
	for _, f := range frames[first : len(frames)-1] {
		dst = binary.BigEndian.AppendUint32(dst, (0x80|kindAudio)<<24|(last.rtp-f.rtp)<<10|uint32(len(f.data)))
	}
	dst = append(dst, kindAudio)
	headers = len(dst)
	for _, f := range frames[first:] {
		dst = append(dst, f.data...)
	}
	return dst, headers
}

// send sends the newest of frames, with earlier ones in case they were lost.
func (a *audioStream) send(ctx context.Context, seq uint16, frames []soundFrame, scratch *[2][]byte) error {
	last := frames[len(frames)-1]
	slot := func(seq uint16) *[]byte { return &a.sent[seq%resendPackets] }
	limit := maxDatagram - 12
	if a.sealer != nil {
		limit -= a.sealer.Overhead() + 8
	}
	// Sent packets are only written here, so reading them needs no lock.
	if !a.redundant {
		a.mu.Lock()
		*slot(seq) = a.packet(*slot(seq), kindAudio, seq, last.rtp, last.data, 0)
		a.mu.Unlock()
		for i := range frames {
			if err := a.pace(ctx); err != nil {
				return err
			}
			if _, err := a.data.WriteTo(*slot(seq - uint16(i)), a.dataTo); err != nil {
				return err
			}
		}
		return nil
	}
	var headers int
	scratch[0], headers = redundantPayload(scratch[0], frames, limit)
	scratch[1] = a.packet(scratch[1], kindRedundant, seq, last.rtp, scratch[0], headers)
	a.mu.Lock()
	*slot(seq) = a.packet(*slot(seq), kindAudio, seq, last.rtp, last.data, 0)
	a.mu.Unlock()
	if err := a.pace(ctx); err != nil {
		return err
	}
	_, err := a.data.WriteTo(scratch[1], a.dataTo)
	return err
}

// answer sends packets the TV says it missed.
func (a *audioStream) answer(request []byte, to net.Addr) error {
	if len(request) != 8 || request[0] != 0x80 || request[1] != kindResend {
		return nil
	}
	first, count := binary.BigEndian.Uint16(request[4:]), int(binary.BigEndian.Uint16(request[6:]))
	for i := range min(count, resendPackets+1) {
		seq := first + uint16(i)
		reply := []byte{0x80, kindResent, request[2], request[3]}
		a.mu.Lock()
		packet := a.sent[seq%resendPackets]
		found := len(packet) >= 4 && binary.BigEndian.Uint16(packet[2:]) == seq
		if found {
			reply = append(reply, packet...)
		}
		a.mu.Unlock()
		if !found { // too old, so tell the TV to stop asking
			reply = append(binary.BigEndian.AppendUint16(reply, seq), 0, 0)
		}
		if _, err := a.control.WriteTo(reply, to); err != nil || !found {
			return err
		}
	}
	return nil
}

func (a *audioStream) listen() {
	buf := make([]byte, 1024)
	for {
		n, from, err := a.control.ReadFrom(buf)
		if err != nil {
			return
		}
		if peer, ok := from.(*net.UDPAddr); ok && peer.IP.Equal(a.controlTo.IP) {
			_ = a.answer(buf[:n], from)
		}
	}
}

// announce tells the TV which sample to play at a time on its clock.
func (a *audioStream) announce(s *MirrorSession, at time.Time, rtp uint32, reset bool) error {
	stamp, timeline := s.clockAt(at)
	play := rtp - a.latency.samples()
	p := []byte{0x80, kindSyncNTP, 0, 4}
	if reset {
		p[0] = 0x90
	}
	p = binary.BigEndian.AppendUint32(p, play)
	if s.clock != nil {
		p[1] = kindSyncPTP
		p = binary.BigEndian.AppendUint64(p, (stamp>>32)*uint64(time.Second)+(stamp&0xffffffff)*uint64(time.Second)>>32)
		p = binary.BigEndian.AppendUint32(p, play)
		p = binary.BigEndian.AppendUint64(p, timeline)
	} else {
		p = binary.BigEndian.AppendUint64(p, stamp+ntpEpoch<<32)
		p = binary.BigEndian.AppendUint32(p, rtp)
	}
	_, err := a.control.WriteTo(p, a.controlTo)
	return err
}

// StreamAudio sends the PC's sound once the TV has a picture.
func (s *MirrorSession) StreamAudio(ctx context.Context, in *AudioCapture) error {
	a := s.audio
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		a.close()
		workers.Wait()
	}()

	var (
		pcm     [frameSize * sampleBytes]byte
		encoder alacEncoder
		encoded [4096]byte
		frames  []soundFrame
		spare   []byte
		scratch [2][]byte
		clockMu sync.Mutex
		clock   soundClock
		seq     uint16
		stale   int
	)
	for playing := false; ; {
		at, position, err := in.read(ctx, pcm[:])
		if err != nil {
			return err
		}
		late := time.Until(at.Add(a.latency.lead())) <= minSendLead
		if !playing {
			select {
			case <-s.firstPicture:
			default:
				continue
			}
			if late {
				if stale++; stale >= maxStaleFrames {
					return fmt.Errorf("sound reaches Ferry %v late", time.Since(at))
				}
				continue
			}
			clock.offset = frameSize - position
		} else if late {
			a.latency.restore()
		}

		clockMu.Lock()
		rtp, reset := clock.next(at, position)
		if reset || !playing {
			err = a.announce(s, at, rtp, true)
		}
		clockMu.Unlock()
		if err != nil {
			return err
		}
		if !playing {
			playing = true
			workers.Go(a.listen)
			workers.Go(func() {
				tick := time.NewTicker(time.Second)
				defer tick.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-tick.C:
					case <-a.latency.changed:
					}
					clockMu.Lock()
					now := time.Now()
					_ = a.announce(s, now, clock.rtpAt(now), false)
					clockMu.Unlock()
				}
			})
		}

		s.level.apply(pcm[:])
		n := encoder.Encode(encoded[:], pcm[:])
		if len(frames) > redundantCount {
			spare = frames[0].data
			frames = append(frames[:0], frames[1:]...)
		}
		frames = append(frames, soundFrame{rtp, append(spare[:0], encoded[:n]...)})
		spare = nil
		seq++
		if err := a.send(ctx, seq, frames, &scratch); err != nil {
			return fmt.Errorf("send sound: %w", err)
		}
	}
}
