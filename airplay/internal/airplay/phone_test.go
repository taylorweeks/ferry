package airplay

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"embed"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"howett.net/plist"
)

//go:embed testdata
var testdata embed.FS

// testPhone behaves like an iPhone that shows its screen, as far as that is
// known from receivers that work with real ones.
type testPhone struct {
	t      testing.TB
	c      *AirPlayClient
	key    []byte
	iv     []byte
	screen net.Conn
	seal   cipher.Stream
	data   *net.UDPConn
	again  *net.UDPConn // where lost packets are asked for
	mu     sync.Mutex
	sent   map[uint16][]byte
	seq    uint16
}

func (p *testPhone) must(err error) {
	p.t.Helper()
	if err != nil {
		p.t.Fatal("phone: ", err)
	}
}

func (p *testPhone) rtsp(method string, ask dict) dict {
	p.t.Helper()
	body, err := plist.Marshal(ask, plist.BinaryFormat)
	p.must(err)
	reply, _, err := p.c.request(method, "rtsp://phone/1", "application/x-apple-binary-plist", body, nil)
	p.must(err)
	out := dict{}
	if len(reply) > 0 {
		_, err = plist.Unmarshal(reply, &out)
		p.must(err)
	}
	return out
}

func newTestPhone(t testing.TB, host string, port int) *testPhone {
	p := &testPhone{t: t, c: NewAirPlayClient(host, port), sent: map[uint16][]byte{}, seq: 65530}
	p.must(p.c.Connect(context.Background()))
	info, err := p.c.GetInfo()
	p.must(err)
	t.Logf("found %q", info.Name)
	p.must(p.c.newKeys())
	theirs, err := p.c.rawPairSetup()
	p.must(err)
	p.must(p.c.rawPair(theirs))

	fair, err := newFPSAPSession(rand.Reader)
	p.must(err)
	fp := map[string]string{"X-Apple-ET": "32"}
	m2, err := p.c.post("/fp-setup", fair.message1(), fp)
	p.must(err)
	m3, err := fair.exchangeM3(m2)
	p.must(err)
	m4, err := p.c.post("/fp-setup", m3, fp)
	p.must(err)
	p.must(fair.confirmM4(m4))

	var raw [16]byte
	copy(raw[:], randomBytes(16))
	sealed, err := fair.wrapKey(raw, rand.Reader)
	p.must(err)
	p.iv, p.key = randomBytes(16), hash(raw[:], p.c.PairKeys.SharedSecret)[:16]
	timing, err := net.ListenUDP("udp", nil)
	p.must(err)
	t.Cleanup(func() { timing.Close() })
	go answerNTP(timing)
	reply := p.rtsp("SETUP", dict{"ekey": sealed[:], "eiv": p.iv, "et": 32, "name": "Test iPhone", "model": "iPhone17,1",
		"timingProtocol": "NTP", "timingPort": portOf(timing), "deviceID": "AA:BB:CC:DD:EE:FF", "isScreenMirroringSession": true})
	if plistUint(reply["timingPort"]) == 0 {
		t.Fatal("no timing port", reply)
	}
	_, _, err = p.c.request("GET_PARAMETER", "rtsp://phone/1", "text/parameters", []byte("volume\r\n"), nil)
	p.must(err)
	_, _, err = p.c.request("RECORD", "rtsp://phone/1", "", nil, nil)
	p.must(err)
	return p
}

func (p *testPhone) port(reply dict, name string) string {
	p.t.Helper()
	list, _ := reply["streams"].([]any)
	if len(list) != 1 {
		p.t.Fatal("no stream", reply)
	}
	return p.c.peerPort(plistPort(list[0].(dict)[name]))
}

func (p *testPhone) startScreen() {
	id := uint64(1<<63 + 12345) // bigger than a signed number
	reply := p.rtsp("SETUP", dict{"streams": []dict{{"type": 110, "streamConnectionID": id, "timestampInfo": []dict{}}}})
	conn, err := net.Dial("tcp", p.port(reply, "dataPort"))
	p.must(err)
	p.screen = conn
	block, _ := aes.NewCipher(hash([]byte("AirPlayStreamKey"+strconv.FormatUint(id, 10)), p.key)[:16])
	p.seal = cipher.NewCTR(block, hash([]byte("AirPlayStreamIV"+strconv.FormatUint(id, 10)), p.key)[:16])
}

func (p *testPhone) startSound() {
	var err error
	p.again, err = net.ListenUDP("udp", nil)
	p.must(err)
	p.t.Cleanup(func() { p.again.Close() })
	reply := p.rtsp("SETUP", dict{"streams": []dict{{"type": 96, "ct": 8, "spf": 480, "audioFormat": 0x1000000, "sr": 44100,
		"controlPort": portOf(p.again), "usingScreen": true, "latencyMin": 3750, "latencyMax": 3750}}})
	conn, err := net.Dial("udp", p.port(reply, "dataPort"))
	p.must(err)
	p.data = conn.(*net.UDPConn)
	control, err := net.ResolveUDPAddr("udp", p.port(reply, "controlPort"))
	p.must(err)
	go func() {
		b := make([]byte, 64)
		for {
			n, err := p.again.Read(b)
			if err != nil {
				return
			}
			if n == 8 && b[1] == 0xd5 {
				p.mu.Lock()
				for i := range binary.BigEndian.Uint16(b[6:]) {
					if lost := p.sent[binary.BigEndian.Uint16(b[4:])+i]; lost != nil {
						p.again.WriteToUDP(append([]byte{0x80, 0xd6, 0, 1}, lost...), control)
					}
				}
				p.mu.Unlock()
			}
		}
	}()
}

func (p *testPhone) send(kind, flag byte, data []byte, w, h int) {
	head := make([]byte, 128)
	binary.LittleEndian.PutUint32(head, uint32(len(data)))
	head[4], head[6], head[7] = kind, flag, 1
	binary.LittleEndian.PutUint64(head[8:], stampOf(time.Since(began)))
	for i, v := range []int{w, h, w, h} {
		binary.LittleEndian.PutUint32(head[[]int{16, 20, 56, 60}[i]:], math.Float32bits(float32(v)))
	}
	if kind == 0 {
		p.seal.XORKeyStream(data, data)
	}
	_, err := p.screen.Write(append(head, data...))
	p.must(err)
}

type testPicture struct {
	settings bool
	data     []byte
}

// clip splits a recording into what a phone would send.
func clip(name string) (list []testPicture) {
	b, _ := testdata.ReadFile("testdata/" + name + ".h264")
	var sps, pps []byte
	for _, part := range bytes.Split(b, []byte{0, 0, 1}) {
		nal := bytes.TrimRight(part, "\x00")
		if len(nal) == 0 {
			continue
		}
		switch nal[0] & 31 {
		case 7:
			sps = nal
		case 8:
			if pps == nil {
				pps = nal
				c := append([]byte{1, sps[1], sps[2], sps[3], 0xff, 0xe1}, binary.BigEndian.AppendUint16(nil, uint16(len(sps)))...)
				c = append(append(c, sps...), 1)
				c = append(binary.BigEndian.AppendUint16(c, uint16(len(pps))), pps...)
				list = append(list, testPicture{true, c})
			}
		case 1, 5:
			list = append(list, testPicture{false, append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)})
		}
	}
	return list
}

func (p *testPhone) show(name string, w, h int, every time.Duration) {
	for _, x := range clip(name) {
		if x.settings {
			p.send(1, 0x16, x.data, w, h)
			continue
		}
		p.send(0, 0, bytes.Clone(x.data), 0, 0)
		time.Sleep(every)
	}
}

func soundFrames() (list [][]byte) {
	b, _ := testdata.ReadFile("testdata/sound.eld")
	for len(b) > 0 {
		n := 2 + int(binary.LittleEndian.Uint16(b))
		list, b = append(list, b[2:n]), b[n:]
	}
	return list
}

// sound sends frames, but not those that lose picks.
func (p *testPhone) sound(frames [][]byte, every time.Duration, lose func(i int) bool) {
	block, _ := aes.NewCipher(p.key)
	for i, f := range frames {
		f = bytes.Clone(f)
		cipher.NewCBCEncrypter(block, p.iv).CryptBlocks(f[:len(f)/16*16], f[:len(f)/16*16])
		packet := binary.BigEndian.AppendUint16([]byte{0x80, 0x60}, p.seq)
		packet = append(append(packet, make([]byte, 8)...), f...)
		p.mu.Lock()
		p.sent[p.seq] = packet
		p.mu.Unlock()
		p.seq++
		if lose == nil || !lose(i) {
			p.data.Write(packet)
		}
		time.Sleep(every)
	}
}

func TestELD(t *testing.T) {
	want, _ := testdata.ReadFile("testdata/sound.pcm") // from Fraunhofer's decoder
	var d eldDecoder
	worst := 0.0
	for _, f := range soundFrames() {
		got, err := d.decode(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, v := range got {
			worst = max(worst, math.Abs(float64(v)-float64(int16(binary.LittleEndian.Uint16(want[2*i:])))))
		}
		want = want[2*len(got):]
	}
	if worst > 3 {
		t.Errorf("off by %.0f", worst)
	}
	// Damaged sound may give an error, but must not crash.
	for i, f := range soundFrames() {
		for k := range f {
			b := bytes.Clone(f)
			b[k] ^= byte(1 << (i % 8))
			d.decode(b)
			d.decode(b[:k])
		}
	}
}

// A header without a word about the order of pictures gets one, and stays the
// same otherwise.
func TestShowAtOnce(t *testing.T) {
	config := func(sps string) []byte {
		b, _ := hex.DecodeString(sps)
		return append(append([]byte{1, b[1], b[2], b[3], 0xff, 0xe1, 0, byte(len(b))}, b...), 1, 0, 1, 0x68)
	}
	for name, sps := range map[string]string{
		"says nothing": "6742c01fda014016e4", "allows two": "67640028acd940780227e5c044000003000400000300f03c60c658",
	} {
		got := showAtOnce(config(sps))
		if bytes.Equal(got, config(sps)) {
			t.Error(name, "wasn't changed")
		}
		if again := showAtOnce(got); !bytes.Equal(again, got) {
			t.Errorf("%s: %x became %x", name, got, again)
		}
		if !bytes.HasSuffix(got, []byte{1, 0, 1, 0x68}) || int(got[7]) != len(got)-12 {
			t.Errorf("%s: %x", name, got)
		}
	}
	for _, bad := range [][]byte{nil, {1, 2, 3}, make([]byte, 40), config("6742c01f")} {
		if got := showAtOnce(bad); !bytes.Equal(got, bad) {
			t.Errorf("changed %x", bad)
		}
	}
}

func TestReceiver(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	var mu sync.Mutex
	var log []string
	var parts []ScreenPart
	var samples []int16
	note := func(s string) { mu.Lock(); log = append(log, s); mu.Unlock() }
	r := &Receiver{Name: "Test PC", Key: key,
		Begin:   func(phone string, _ func()) { note("begin " + phone) },
		Picture: func(p ScreenPart) error { mu.Lock(); parts = append(parts, p); mu.Unlock(); return nil },
		Sound:   func(s []int16) { mu.Lock(); samples = append(samples, s...); mu.Unlock() },
		End:     func() { note("end") }}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- r.Serve(ctx, l, false) }()

	p := newTestPhone(t, "127.0.0.1", l.Addr().(*net.TCPAddr).Port)
	p.startScreen()
	p.startSound()
	p.show("portrait", 498, 1080, 0)
	p.send(5, 0, []byte("a report"), 0, 0)
	p.show("landscape", 1920, 886, 0)
	p.sound(soundFrames(), 2*time.Millisecond, func(i int) bool { return i%10 == 4 })
	time.Sleep(300 * time.Millisecond)

	want := append(clip("portrait"), clip("landscape")...)
	mu.Lock()
	if len(parts) != len(want) {
		t.Fatalf("%d pictures of %d", len(parts), len(want))
	}
	for i, w := range want {
		if w.settings {
			w.data = showAtOnce(w.data)
		}
		if parts[i].Settings != w.settings || !bytes.Equal(parts[i].Data, w.data) {
			t.Fatalf("picture %d is different", i)
		}
	}
	if parts[0].Width != 498 || parts[0].Height != 1080 {
		t.Error("size", parts[0].Width, parts[0].Height)
	}
	pcm, _ := testdata.ReadFile("testdata/sound.pcm")
	if len(samples) != len(pcm)/2 {
		t.Errorf("%d samples of %d", len(samples), len(pcm)/2)
	}
	for i, v := range samples {
		if d := int(v) - int(int16(binary.LittleEndian.Uint16(pcm[2*i:]))); d > 3 || d < -3 {
			t.Fatalf("sample %d is off by %d, so a lost packet didn't come again", i, d)
		}
	}
	mu.Unlock()

	// Another phone takes over, and then says goodbye.
	q := newTestPhone(t, "127.0.0.1", l.Addr().(*net.TCPAddr).Port)
	q.startScreen()
	time.Sleep(100 * time.Millisecond)
	if _, err := p.c.GetInfo(); err == nil {
		t.Error("the first phone is still connected")
	}
	q.rtsp("TEARDOWN", dict{"streams": []dict{{"type": 96}}})
	if _, err := q.c.GetInfo(); err != nil {
		t.Error("stopping the sound ended everything:", err)
	}
	q.rtsp("TEARDOWN", dict{})
	time.Sleep(100 * time.Millisecond)
	cancel()
	if err := <-done; err == nil {
		t.Error("no reason")
	}
	mu.Lock()
	if got := fmt.Sprint(log); got != "[begin Test iPhone end begin Test iPhone end]" {
		t.Error(got)
	}
	mu.Unlock()
}

// TestPhone shows its screen to a copy of Ferry that's running, for trying it
// out: PHONE=127.0.0.1:port go test -run TestPhone. With PHONE=find it looks on
// the network for this PC, as a real one does.
func TestPhone(t *testing.T) {
	at := os.Getenv("PHONE")
	if at == "find" {
		me, _ := os.Hostname()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		BrowseAirPlayDevices(ctx, func(d AirPlayDevice) {
			t.Logf("on the network: %+v", d)
			if d.Name == me {
				at = net.JoinHostPort(d.IP, strconv.Itoa(d.Port))
				cancel()
			}
		})
		cancel()
	}
	host, port, err := net.SplitHostPort(at)
	if err != nil {
		if at == "find" {
			t.Fatal("this PC isn't on the network")
		}
		t.Skip("no PHONE")
	}
	n, _ := strconv.Atoi(port)
	p := newTestPhone(t, host, n)
	p.startScreen()
	p.startSound()
	go func() {
		for range 100 {
			p.sound(soundFrames(), 10884*time.Microsecond, nil)
		}
	}()
	seconds, _ := strconv.Atoi(os.Getenv("SECONDS"))
	for end := time.Now().Add(time.Duration(max(seconds, 4)) * time.Second); time.Now().Before(end); {
		p.show("portrait", 498, 1080, time.Second/30)
		p.show("landscape", 1920, 886, time.Second/30)
		_, err := p.c.post("/feedback", nil, nil) // still here
		p.must(err)
	}
	p.rtsp("TEARDOWN", dict{})
	io.Copy(io.Discard, p.c.conn)
}

// A lost packet of sound must not make a click.
func TestLostSound(t *testing.T) {
	frames := soundFrames()
	step := func(lose int) (most int) {
		var d eldDecoder
		last := 0
		for i, f := range frames {
			out := d.guess
			if i != lose {
				out = func() []int16 { s, err := d.decode(f); mustDo(t, err); return s }
			}
			for n, v := range out() {
				if n%2 == 0 {
					most = max(most, int(v)-last, last-int(v))
					last = int(v)
				}
			}
		}
		return most
	}
	whole := step(-1)
	for lose := 5; lose < len(frames)-5; lose += 3 {
		if got := step(lose); got > whole*3/2 {
			t.Errorf("without packet %d, samples jump by %d instead of %d", lose, got, whole)
		}
	}
}

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// The sending half of Ferry must get along with the receiving half.
func TestSendScreen(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	got := make(chan ScreenPart, 100)
	r := &Receiver{Name: "Test TV", Key: key, Begin: func(string, func()) {}, End: func() {}, Sound: func([]int16) {},
		Picture: func(p ScreenPart) error { got <- p; return nil }}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	mustDo(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Serve(ctx, l, false)

	c := NewAirPlayClient("127.0.0.1", l.Addr().(*net.TCPAddr).Port)
	defer c.Close()
	mustDo(t, c.Connect(ctx))
	_, err = c.GetInfo()
	mustDo(t, err)
	mustDo(t, c.Pair(ctx))
	mustDo(t, c.FairPlaySetup(ctx))
	rate := 0
	s, err := c.SetupMirror(ctx, false, func(w, h, fps int) error {
		c.info.Formats.Screen = soundAACELD // the receiver takes only the kind that Ferry doesn't send
		rate = fps
		return nil
	})
	mustDo(t, err)
	defer s.Close()
	if rate != 60 {
		t.Errorf("%d pictures a second", rate)
	}

	v := &Video{width: 498, height: 1080, pictures: make(chan *picture, pictureQueue), free: make(chan *picture, pictureQueue+2),
		ready: make(chan struct{}), done: make(chan struct{})}
	v.kbps.Store(8000)
	over := make(chan error)
	go func() { over <- s.StreamVideo(ctx, v) }()
	for !v.live.Load() {
		time.Sleep(time.Millisecond)
	}
	b, _ := testdata.ReadFile("testdata/portrait.h264")
	var head []byte
	began, sent := time.Now(), 0
	units(b, func(unit []byte) {
		unit = bytes.TrimRight(unit, "\x00")
		head = append(append(head, 0, 0, 0, 1), unit...)
		if k := unit[0] & 31; k == 1 || k == 5 {
			v.deliver(ctx, head, nil, began.Add(time.Duration(sent)*time.Second/60))
			head, sent = nil, sent+1
		}
	})
	want := clip("portrait")
	var last time.Duration
	for i, w := range want {
		select {
		case p := <-got:
			if p.Settings != w.settings || !w.settings && !bytes.Equal(p.Data[len(p.Data)-len(w.data):], w.data) {
				t.Fatalf("picture %d of %d is different", i, len(want))
			}
			if !p.Settings {
				if last > 0 && (p.At-last-time.Second/60).Abs() > 3*time.Millisecond {
					t.Errorf("picture %d comes %v after the one before", i, p.At-last)
				}
				last = p.At
			}
		case err := <-over:
			t.Fatal("it stopped: ", err)
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of %d arrived", i, len(want))
		}
	}
}

// A phone can claim that billions of numbers follow in a few bytes.
func TestPictureSettingsEnd(t *testing.T) {
	endless := func(w *bitWriter) { w.write(0, 31); w.write(1, 1); w.write(0xffffffff>>1, 31) }
	order, timing := bitWriter{}, bitWriter{}
	for _, w := range []*bitWriter{&order, &timing} {
		w.write(0x67, 8)
		w.write(66, 8)
		w.write(0, 16)
		w.write(3, 2)
	}
	order.write(2, 3) // the order of pictures, by a list
	order.write(0, 1)
	order.write(3, 2)
	endless(&order)
	timing.write(1, 1) // the order, by numbers
	timing.write(3, 2) // of some size, with no references
	timing.write(0, 1) //
	timing.write(3, 2) // width and height
	timing.write(4, 3) // whole pictures, no crop
	timing.write(1, 1) // and then more
	timing.write(0, 5) // none of that
	timing.write(1, 1) // but limits on the bits
	endless(&timing)
	for name, w := range map[string]*bitWriter{"order": &order, "timing": &timing} {
		w.finish()
		sps := append(w.buf, 1, 2, 3, 4)
		c := binary.BigEndian.AppendUint16([]byte{1, 66, 0, 0, 0xff, 0xe1}, uint16(len(sps)))
		done := make(chan struct{})
		go func() { showAtOnce(append(append(c, sps...), 1, 0, 1, 8)); close(done) }()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Errorf("%s: it doesn't end", name)
		}
	}
}

// TestTV is a TV that Ferry can show this PC on, for trying it out: TV=:7000 go
// test -run TestTV. It keeps what it gets in tv.h264.
func TestTV(t *testing.T) {
	at := os.Getenv("TV")
	if at == "" {
		t.Skip("no TV")
	}
	l, err := net.Listen("tcp", at)
	mustDo(t, err)
	out, err := os.Create("tv.h264")
	mustDo(t, err)
	defer out.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	r := &Receiver{Name: "Test TV", Key: ed25519.NewKeyFromSeed(make([]byte, 32)), deaf: true, Begin: func(string, func()) {}, End: func() {}}
	start := []byte{0, 0, 0, 1}
	r.Picture = func(p ScreenPart) error {
		b := p.Data
		if p.Settings {
			n := int(binary.BigEndian.Uint16(b[6:]))
			m := int(binary.BigEndian.Uint16(b[9+n:]))
			_, err := out.Write(slices.Concat(start, b[8:8+n], start, b[11+n:11+n+m]))
			return err
		}
		for len(b) > 4 {
			n := 4 + int(binary.BigEndian.Uint32(b))
			if _, err := out.Write(append(start, b[4:n]...)); err != nil {
				return err
			}
			b = b[n:]
		}
		return nil
	}
	r.Serve(ctx, l, false)
}
