package airplay

import (
	"bytes"
	"context"
	"math"
	"math/rand/v2"
	"net"
	"testing"
	"time"

	"howett.net/plist"
)

// A picture must arrive with lengths in place of start codes, and with the
// decoder settings beside it instead of in it.
func TestDeliver(t *testing.T) {
	v := &Video{pictures: make(chan *picture, 1), free: make(chan *picture, 1), ready: make(chan struct{})}
	v.live.Store(true)
	sps, pps := []byte{7, 66, 0, 31, 9}, []byte{8, 1, 2}
	stream := bytes.Join([][]byte{{0, 0, 0, 1, 9, 0xf0}, append([]byte{0, 0, 0, 1}, sps...), append([]byte{0, 0, 1}, pps...),
		{0, 0, 0, 1, 6, 5}, {0, 0, 1, 0x65, 0, 0, 3, 1}, {0, 0, 1, 0x65, 1}}, nil)
	v.deliver(context.Background(), stream, nil, time.Now())
	p := <-v.pictures
	want := []byte{0, 0, 0, 2, 6, 5, 0, 0, 0, 5, 0x65, 0, 0, 3, 1, 0, 0, 0, 2, 0x65, 1}
	if !p.key || !bytes.Equal(p.buf[pictureHeader:], want) {
		t.Errorf("key %v, picture % x", p.key, p.buf[pictureHeader:])
	}
	if want := []byte{1, 66, 0, 31, 0xff, 0xe1, 0, 5, 7, 66, 0, 31, 9, 1, 0, 3, 8, 1, 2, 2, 0, 0, 0}; !bytes.Equal(p.config, want) {
		t.Errorf("settings % x", p.config)
	}
	v.recycle(p)
	v.deliver(context.Background(), []byte{0, 0, 1, 0x41, 7}, nil, time.Now())
	if p := <-v.pictures; p.key || p.config != nil || !bytes.Equal(p.buf[pictureHeader:], []byte{0, 0, 0, 2, 0x41, 7}) {
		t.Errorf("second picture %+v", p)
	}
}

func TestRate(t *testing.T) {
	r := rate{most: 4000, now: 4000}
	now := time.Now()
	step := func(took time.Duration, times int) int {
		for range times {
			now = now.Add(rateInterval)
			r.wrote(20000, took, now)
		}
		return r.now
	}
	if got := step(time.Millisecond, 9); got != 4000 {
		t.Errorf("fast network: %d", got)
	}
	if got := step(50*time.Millisecond, 1); got != 3000 {
		t.Errorf("one slow picture: %d", got)
	}
	if got := step(50*time.Millisecond, 20); got != minimumKbps {
		t.Errorf("slow network: %d", got)
	}
	r.now = 2000
	if r.wrote(300000, 50*time.Millisecond, now.Add(time.Second)); r.now < 2000 {
		t.Errorf("a big picture on a fast network: %d", r.now)
	}
	if got := step(time.Millisecond, 100); got != 4000 {
		t.Errorf("after it recovers: %d", got)
	}
}

// The capture's jitter must not reach the TV, but real gaps have to.
func TestSoundClock(t *testing.T) {
	c := soundClock{offset: 1000}
	at := time.Now()
	for i := range uint32(500) {
		jitter := time.Duration(i%3) * time.Millisecond
		if rtp, reset := c.next(at.Add(samplesDuration(int(i)*frameSize)+jitter), i*frameSize); rtp != 1000+i*frameSize || reset {
			t.Fatalf("frame %d: %d, reset %v", i, rtp, reset)
		}
	}
	if off := int32(c.rtpAt(at.Add(samplesDuration(499*frameSize+44100))) - (1000 + 499*frameSize + 44100)); off < -90 || off > 0 {
		t.Errorf("clock is %d samples off", off)
	}
	if _, reset := c.next(at, 500*frameSize); !reset {
		t.Error("no reset after the clock went back")
	}
}

func TestRead(t *testing.T) {
	a := &AudioCapture{blocks: make(chan pcmBlock, 4), done: make(chan struct{})}
	at := time.Now()
	a.push(pcmBlock{samples: bytes.Repeat([]byte{1}, 40), at: at})
	a.push(pcmBlock{samples: bytes.Repeat([]byte{2}, 40), at: at.Add(samplesDuration(10))})
	a.push(pcmBlock{samples: bytes.Repeat([]byte{3}, 80), at: at.Add(time.Second)}) // 980 ms are missing
	buf := make([]byte, 60)
	if got, pos, err := a.read(context.Background(), buf); err != nil || pos != 0 || !got.Equal(at) || buf[59] != 2 {
		t.Errorf("first read: %v %d %v", got, pos, err)
	}
	if got, pos, err := a.read(context.Background(), buf); err != nil || pos != sampleRate || !got.Equal(at.Add(time.Second)) || buf[0] != 3 {
		t.Errorf("read after a gap: %v %d %v", got.Sub(at), pos, err)
	}
}

func TestRedundantPayload(t *testing.T) {
	frames := []soundFrame{{0, []byte("a")}, {352, []byte("bb")}, {704, []byte("ccc")}}
	b, head := redundantPayload(nil, frames, 1400)
	if want := "\xe0\x0b\x00\x01\xe0\x05\x80\x02\x60abbccc"; string(b) != want || head != 9 {
		t.Errorf("%q, %d", b, head)
	}
	if b, head := redundantPayload(nil, frames, 10); string(b) != "\xe0\x05\x80\x02\x60bbccc" || head != 5 {
		t.Errorf("small packet: %q, %d", b, head)
	}
}

func TestResend(t *testing.T) {
	near, _ := net.ListenPacket("udp", "127.0.0.1:0")
	far, _ := net.ListenPacket("udp", "127.0.0.1:0")
	defer near.Close()
	defer far.Close()
	a := &audioStream{control: near}
	a.sent[7] = a.packet(nil, kindAudio, 7, 0, []byte("sound"), 0)
	buf := make([]byte, 100)
	for _, c := range []struct {
		seq  byte
		want string
	}{{7, "\x80\xd6\x01\x02" + string(a.sent[7])}, {8, "\x80\xd6\x01\x02\x00\x08\x00\x00"}} {
		if err := a.answer([]byte{0x80, kindResend, 1, 2, 0, c.seq, 0, 1}, far.LocalAddr()); err != nil {
			t.Fatal(err)
		}
		if n, _, _ := far.ReadFrom(buf); string(buf[:n]) != c.want {
			t.Errorf("packet %d: %q", c.seq, buf[:n])
		}
	}
}

func TestReport(t *testing.T) {
	info := func(glitches uint64) dict {
		return dict{"ProtocolVersion": 1, "SessionDurationSec": 30, "RenderDeadlineMinMs": 12.0, "LiveAdaptiveGlitchHistogram": dict{
			"BucketCount": 3, "MinValue": 0, "MaxValue": 100, "RealMinValue": 0, "RealMaxValue": 90.5, "BucketWidth": 25,
			"Samples": []uint64{0, 0, glitches}, "BucketRanges": []float64{0, 10, 25}}}
	}
	l := newLatency(audioLead, true)
	send := func(glitches uint64) time.Duration {
		r, ok, err := parseReport(mustPlist(t, info(glitches)))
		if !ok || err != nil {
			t.Fatal(ok, err)
		}
		l.report(r)
		return l.lead()
	}
	if got := send(0); got != audioLead {
		t.Errorf("after 30 s: %v", got)
	}
	if got := send(0); got != audioLead-leadSteps[1] {
		t.Errorf("after a minute: %v", got)
	}
	if got := send(9); got != audioLead {
		t.Errorf("after glitches: %v", got)
	}
	l = newLatency(audioLeadWiFi, true)
	if got := l.lead(); got != 120*time.Millisecond {
		t.Errorf("on Wi-Fi: %v", got)
	}
	if got := send(9); got != audioLeadWiFi {
		t.Errorf("after glitches on Wi-Fi: %v", got)
	}
}

func TestInfo(t *testing.T) {
	advert := []byte("\x13features=0x80,0x200\x0dsrcvers=377.1")
	i, err := newReceiverInfo(dict{"name": "TV", "txtAirPlay": advert, "statusFlags": 0x204, "initialVolume": -40.0,
		"displays": []any{dict{"widthPixels": 1280, "heightPixels": 720.0, "widthPixelsMax": 1920, "heightPixelsMax": 1080}}}, "AirTunes/1.2")
	if err != nil {
		t.Fatal(err)
	}
	if !i.has(featureScreen) || !i.has(featurePTP) || i.has(featureALAC) || !i.takesALAC() {
		t.Errorf("features %x", i.Features)
	}
	if !i.atLeast(354, 54, 6) || i.atLeast(450, 1, 0) || !i.atLeast(377, 1) {
		t.Errorf("version %s", i.SourceVersion)
	}
	if w, h := i.videoSize(); w != 1920 || h != 1080 {
		t.Errorf("size %dx%d", w, h)
	}
	if got := i.pictureRate(); got != 60 {
		t.Errorf("%d pictures a second", got)
	}
	if got := (&ReceiverInfo{Model: "AppleTV3,2"}).pictureRate(); got != 30 {
		t.Errorf("%d pictures a second for an old TV", got)
	}
	if i.RequiredPairingCredential() != PairingCredentialPIN {
		t.Error("the code isn't asked for")
	}
	for _, c := range []struct {
		model    string
		db, want float64
		send     bool
	}{{"AppleTV5,3", -40, -27, true}, {"AppleTV5,3", -10, -10, false}, {"AppleTV5,3", 0, 0, false}, {"AppleTV5,3", math.NaN(), -20, true},
		{"TV", 0, -20, true}, {"TV", -12, -12, true}, {"AudioAccessory1", -144, -144, true}} {
		i.Model = c.model
		if db, send := i.startVolume(c.db); db != c.want || send != c.send {
			t.Errorf("%s at %v dB: %v, %v", c.model, c.db, db, send)
		}
	}
}

// The end of one message must not eat into the next.
func TestWire(t *testing.T) {
	w := newWire(bytes.NewBufferString("RTSP/1.0 200 OK\r\nServer: x\r\nContent-Length: 3\r\n\r\nabcRTSP/1.0 404 No\r\n\r\nA 1\r\ncontent-length: -1\r\n\r\n"))
	if line, head, body, err := w.message(); err != nil || line != "RTSP/1.0 200 OK" || head["server"] != "x" || string(body) != "abc" {
		t.Error(line, head, string(body), err)
	}
	if line, _, body, err := w.message(); err != nil || line != "RTSP/1.0 404 No" || len(body) != 0 {
		t.Error(line, body, err)
	}
	if _, _, _, err := w.message(); err == nil {
		t.Error("a negative length was accepted")
	}
}

func TestSealedConn(t *testing.T) {
	a, b := net.Pipe()
	secret := randomBytes(32)
	near, far := newSealedConn(a, secret, "salt", "in", "out"), newSealedConn(b, secret, "salt", "out", "in")
	sent := randomBytes(5000)
	go func() { _, _ = near.Write(sent); near.Close() }()
	var got bytes.Buffer
	if _, err := got.ReadFrom(far); err == nil && !bytes.Equal(got.Bytes(), sent) || got.Len() != len(sent) {
		t.Errorf("%d bytes, %v", got.Len(), err)
	}
}

func TestClock(t *testing.T) {
	c := newTVClock()
	at := time.Now()
	head := map[string]string{"x-apple-requestreceivedtimestamp": "5000", "x-apple-processingtime": "500"}
	if err := c.start(0, head, at); err == nil {
		t.Error("a clock without a name was accepted")
	}
	if err := c.start(7, head, at); err != nil {
		t.Fatal(err)
	}
	if stamp, line := c.read(at.Add(500 * time.Millisecond)); stamp != 6<<32 || line != 7 {
		t.Errorf("%x on %d", stamp, line)
	}
	if stamp, _ := c.read(at.Add(-500 * time.Millisecond)); stamp != 5<<32 {
		t.Errorf("%x", stamp)
	}
	c.adjust(head, at.Add(time.Second)) // late, so it can't turn time back
	if stamp, _ := c.read(at.Add(time.Second)); stamp != 6<<32|1<<31 {
		t.Errorf("%x after a late reply", stamp)
	}
}

func mustPlist(t *testing.T, v any) []byte {
	t.Helper()
	b, err := plist.Marshal(v, plist.BinaryFormat)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The delay follows what it takes, but not every hiccup.
func TestPictureLead(t *testing.T) {
	l := pictureLead{now: videoLeadWiFi, trip: pictureTripWiFi}
	now := time.Now()
	send := func(age time.Duration, seconds int) time.Duration {
		for range seconds * 60 {
			now = now.Add(time.Second / 60)
			l.sent(age, now)
		}
		return l.now.Round(time.Millisecond)
	}
	if got := send(12*time.Millisecond, 60); got != 72*time.Millisecond {
		t.Errorf("a quick PC: %v", got)
	}
	l.sent(60*time.Millisecond, now)
	if got := l.now.Round(time.Millisecond); got != 96*time.Millisecond {
		t.Errorf("after one slow picture: %v", got)
	}
	if got := send(50*time.Millisecond, 1); got != 110*time.Millisecond {
		t.Errorf("a slow PC: %v", got)
	}
	if got := send(time.Second, 1); got != 110*time.Millisecond {
		t.Errorf("pictures that the encoder kept: %v", got)
	}
	if got := send(200*time.Millisecond, 1); got != mostVideoLead {
		t.Errorf("a bad network: %v", got)
	}
	if got := send(0, 60); got != pictureTripWiFi {
		t.Errorf("after all that: %v", got)
	}
}

// Every picture of a screen that isn't faster than fps must get through, and
// quickly. A faster screen may not send more than that, and the pictures must
// stay even if the numbers allow it. Screens draw with some jitter.
func TestPace(t *testing.T) {
	const ms = time.Millisecond
	for _, c := range []struct {
		screen, fps, least, most int
		wait                     time.Duration // at most, from drawn to read
		even                     bool
	}{
		{60, 60, 599, 600, 2 * ms, true}, {59, 60, 589, 590, 2 * ms, true}, {64, 60, 590, 612, 18 * ms, false},
		{30, 60, 299, 300, 2 * ms, true}, {24, 60, 239, 240, 2 * ms, true}, {120, 60, 598, 601, 2 * ms, true},
		{144, 60, 570, 612, 2 * ms, false}, {240, 60, 590, 612, 2 * ms, false}, {75, 60, 590, 612, 16 * ms, false},
		{60, 30, 299, 301, 2 * ms, true}, {120, 30, 298, 301, 2 * ms, false},
	} {
		chance := rand.New(rand.NewPCG(3, 4))
		p := newPace(c.fps)
		start := time.Now()
		var drawn []time.Duration
		for i := range 10 * c.screen {
			drawn = append(drawn, time.Duration(i)*time.Second/time.Duration(c.screen)+time.Duration(chance.IntN(1400))*time.Microsecond)
		}
		seen, next, taken, uneven := -1, 0, 0, 0
		var longest time.Duration
		for at := time.Duration(0); at < 10*time.Second; at += ms {
			now := start.Add(at)
			for next < len(drawn) && drawn[next] <= at {
				next++
			}
			newest := next - 1
			if newest > seen && (p.welcome(start.Add(drawn[newest])) || p.overdue(now)) {
				if seen >= 0 && newest-seen != max(c.screen/c.fps, 1) {
					uneven++
				}
				longest = max(longest, at-drawn[newest])
				seen = newest
				taken++
				p.took(start.Add(drawn[newest]))
			} else if newest == seen && p.late(now) {
				p.repeated(now)
			}
		}
		if taken < c.least || taken > c.most || longest > c.wait || c.even && uneven > 0 {
			t.Errorf("a %d Hz screen at %d: %d pictures in 10 s, up to %v old, %d uneven", c.screen, c.fps, taken, longest, uneven)
		}
	}
}

func TestVolume(t *testing.T) {
	for percent, db := range map[int]float64{0: -144, 1: -29.7, 50: -15, 100: 0} {
		if got := decibels(percent); math.Abs(got-db) > 1e-9 {
			t.Errorf("%d%% is %v dB", percent, got)
		}
		if got := percentOf(db); got != percent {
			t.Errorf("%v dB is %d%%", db, got)
		}
	}
	// For a TV that won't change its volume.
	var l levels
	pcm := []byte{0x10, 0x27, 0xf0, 0xd8} // 10000, -10000
	l.apply(pcm)
	if !bytes.Equal(pcm, []byte{0x10, 0x27, 0xf0, 0xd8}) {
		t.Errorf("changed % x", pcm)
	}
	l.quieter.Store(math.Float64bits(0.1))
	l.apply(pcm)
	if !bytes.Equal(pcm, []byte{0xe8, 0x03, 0x18, 0xfc}) { // 1000, -1000
		t.Errorf("% x", pcm)
	}
}
