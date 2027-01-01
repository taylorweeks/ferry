package airplay

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grandcat/zeroconf"
	"howett.net/plist"
)

// A Receiver shows an iPhone's screen on this PC: it's the TV's side of the
// conversation. It speaks the older form of AirPlay that iPhones still offer
// to an Apple TV of the 3rd generation, which needs no Apple hardware.

const (
	receiverModel    = "AppleTV3,2"
	receiverVersion  = "220.68"
	receiverFeatures = 0x5A7FFEE6

	phoneSilence   = 20 * time.Second // the phone says something every few seconds
	maxVideoPacket = 16 << 20
)

// ScreenPart is a piece of the phone's picture.
type ScreenPart struct {
	// Settings means that Data is a decoder's configuration (avcC) and not a
	// picture. It comes first, and again when the phone is turned.
	Settings      bool
	Width, Height int           // with Settings
	At            time.Duration // when the phone drew it, by its own clock
	Data          []byte
}

// Receiver says what to do with what arrives. The functions are called from
// several goroutines, but each of them never twice at once.
type Receiver struct {
	Name string
	Key  ed25519.PrivateKey // this PC, for phones that have seen it before

	Begin   func(phone string, stop func()) // a screen is coming
	Picture func(ScreenPart) error
	Sound   func(samples []int16) // 44.1 kHz stereo, only valid during the call
	End     func()

	deaf bool // takes any sound and ignores it, to be a TV in tests

	mu      sync.Mutex
	current *phoneCall
}

// ID is the address-like name that this PC has on the network.
func (r *Receiver) ID() string {
	h := sha512.Sum512(r.Key.Public().(ed25519.PublicKey))
	h[0] = h[0]&^1 | 2 // made up, not from a factory
	return strings.ToUpper(net.HardwareAddr(h[:6]).String())
}

func (r *Receiver) publicKey() []byte { return r.Key.Public().(ed25519.PublicKey) }

func (r *Receiver) screenAdvert() []string {
	return []string{
		"deviceid=" + r.ID(), fmt.Sprintf("features=0x%X,0x0", receiverFeatures), "flags=0x4", "model=" + receiverModel,
		"pk=" + hex.EncodeToString(r.publicKey()), "pi=" + r.uuid(0), "srcvers=" + receiverVersion, "vv=2",
	}
}

func (r *Receiver) soundAdvert() []string {
	return []string{
		"ch=2", "cn=0,1,2,3", "da=true", "et=0,3,5", "vv=2", fmt.Sprintf("ft=0x%X,0x0", receiverFeatures), "am=" + receiverModel,
		"md=0,1,2", "rhd=5.6.0.0", "pw=false", "sf=0x4", "sr=44100", "ss=16", "sv=false", "tp=UDP", "txtvers=1",
		"vs=" + receiverVersion, "vn=65537", "pk=" + hex.EncodeToString(r.publicKey()),
	}
}

func (r *Receiver) uuid(n byte) string {
	h := sha512.Sum512(append(bytes.Clone(r.publicKey()), n))
	h[6], h[8] = h[6]&0x0f|0x40, h[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", h[:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

// Serve is ready for phones until ctx ends. advertise makes this PC appear in
// their Screen Mirroring list.
func (r *Receiver) Serve(ctx context.Context, l net.Listener, advertise bool) error {
	defer l.Close()
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	defer r.hangUp(nil)
	if advertise {
		withdraw, err := r.advertise(l.Addr().(*net.TCPAddr).Port)
		if err != nil {
			return err
		}
		defer withdraw()
	}
	for {
		conn, err := l.Accept()
		if err != nil {
			return errors.Join(ctx.Err(), err)
		}
		go func() {
			c := &phoneCall{r: r, conn: conn, done: make(chan struct{})}
			err := c.serve()
			if c.name != "" {
				log.Printf("phone %q left: %v", c.name, err)
			}
			c.close()
		}()
	}
}

func (r *Receiver) advertise(port int) (func(), error) {
	cards, _, err := homeCards()
	if err != nil {
		return nil, err
	}
	if len(cards) == 0 {
		return nil, errors.New("this PC isn't on a network")
	}
	screen, err := zeroconf.Register(r.Name, "_airplay._tcp", "local.", port, r.screenAdvert(), cards)
	if err != nil {
		return nil, err
	}
	sound, err := zeroconf.Register(strings.ReplaceAll(r.ID(), ":", "")+"@"+r.Name, "_raop._tcp", "local.", port, r.soundAdvert(), cards)
	if err != nil {
		screen.Shutdown()
		return nil, err
	}
	return func() { screen.Shutdown(); sound.Shutdown() }, nil
}

// take makes c the phone whose screen is shown, in place of any other.
func (r *Receiver) take(c *phoneCall) {
	r.mu.Lock()
	last := r.current
	r.current = c
	r.mu.Unlock()
	if last != nil && last != c {
		last.close()
	}
}

func (r *Receiver) hangUp(c *phoneCall) {
	r.mu.Lock()
	last := r.current
	if c == nil || last == c {
		r.current = nil
	}
	r.mu.Unlock()
	if c == nil && last != nil {
		last.close()
	}
}

// phoneCall is one connection from a phone.
type phoneCall struct {
	r    *Receiver
	conn net.Conn
	name string

	// Pairing.
	theirKey ed25519.PublicKey
	verify   cipher.Stream
	agreed   []byte // both one-time keys
	secret   []byte // what they give
	proven   bool   // the phone has its key

	// FairPlay.
	ours [128]byte
	m3   []byte

	key, iv []byte

	mu      sync.Mutex
	closed  bool
	done    chan struct{} // closed with it
	showing bool
	open    []io.Closer
	working sync.WaitGroup
	sound   *phoneSound
}

// keep closes c with the call. It returns false if that's over already.
func (c *phoneCall) keep(x io.Closer) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		x.Close()
		return false
	}
	c.open = append(c.open, x)
	return true
}

func (c *phoneCall) close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	close(c.done)
	open, showing := c.open, c.showing
	c.mu.Unlock()
	c.conn.Close()
	for _, x := range open {
		x.Close()
	}
	c.r.hangUp(c)
	if showing {
		c.r.End() // makes Picture fail, if it's waiting
	}
	c.working.Wait()
}

func (c *phoneCall) serve() error {
	in := newWire(c.conn)
	for {
		c.conn.SetReadDeadline(time.Now().Add(phoneSilence))
		line, head, body, err := in.message()
		if err != nil {
			return err
		}
		method, rest, _ := strings.Cut(line, " ")
		uri, proto, _ := strings.Cut(rest, " ")
		if proto == "" {
			proto = "RTSP/1.0"
		}
		reply, extra, err := c.answer(method, uri, head, body)
		status := "200 OK"
		if err != nil {
			log.Printf("phone: %s %s: %v", method, uri, err)
			status, reply = "400 Bad Request", nil
		}
		var b bytes.Buffer
		fmt.Fprintf(&b, "%s %s\r\nServer: AirTunes/%s\r\n", proto, status, receiverVersion)
		if n := head["cseq"]; n != "" {
			fmt.Fprintf(&b, "CSeq: %s\r\n", n)
		}
		for k, v := range extra {
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
		fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", len(reply))
		b.Write(reply)
		c.conn.SetWriteDeadline(time.Now().Add(phoneSilence))
		if _, err := c.conn.Write(b.Bytes()); err != nil {
			return err
		}
		if method == "TEARDOWN" && c.over(body) {
			return errors.New("it stopped")
		}
	}
}

var (
	isPlist  = map[string]string{"Content-Type": "application/x-apple-binary-plist"}
	isBinary = map[string]string{"Content-Type": "application/octet-stream"}
	isText   = map[string]string{"Content-Type": "text/parameters"}
)

func (c *phoneCall) answer(method, uri string, head map[string]string, body []byte) ([]byte, map[string]string, error) {
	path, _, _ := strings.Cut(uri, "?")
	switch method + " " + path {
	case "GET /info":
		b, err := c.r.info(body, uri)
		return b, isPlist, err
	case "POST /pair-setup":
		if len(body) != ed25519.PublicKeySize {
			return nil, nil, fmt.Errorf("a key of %d bytes", len(body))
		}
		return c.r.publicKey(), isBinary, nil
	case "POST /pair-verify":
		b, err := c.pairVerify(body)
		return b, isBinary, err
	case "POST /fp-setup":
		b, err := c.fairPlay(body)
		return b, isBinary, err
	case "POST /feedback", "POST /audioMode", "POST /command":
		return nil, nil, nil
	}
	switch method {
	case "OPTIONS":
		return nil, map[string]string{"Public": "SETUP, RECORD, FLUSH, TEARDOWN, OPTIONS, GET_PARAMETER, SET_PARAMETER"}, nil
	case "SETUP":
		b, err := c.setup(body)
		return b, isPlist, err
	case "RECORD":
		return nil, map[string]string{"Audio-Latency": "11025", "Audio-Jack-Status": "connected; type=analog"}, nil
	case "GET_PARAMETER":
		if strings.HasPrefix(string(body), "volume") {
			return []byte("volume: 0.000000\r\n"), isText, nil
		}
		return nil, nil, nil
	case "SET_PARAMETER":
		if c.r.deaf {
			log.Printf("the TV was told %q", body)
		}
		if v, ok := strings.CutPrefix(string(body), "volume:"); ok && c.sound != nil {
			if db, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				c.sound.setVolume(db)
			}
		}
		return nil, nil, nil
	case "FLUSH", "TEARDOWN":
		return nil, nil, nil
	}
	return nil, nil, errors.New("unknown request")
}

// info describes this PC as a TV. The first time, a phone only asks for the
// advert it has already seen.
func (r *Receiver) info(body []byte, uri string) ([]byte, error) {
	var ask struct {
		Qualifier []string `plist:"qualifier"`
	}
	if len(body) > 0 {
		if _, err := plist.Unmarshal(body, &ask); err != nil {
			return nil, err
		}
	}
	reply := dict{}
	for name, records := range map[string][]string{"txtAirPlay": r.screenAdvert(), "txtRAOP": r.soundAdvert()} {
		if !strings.Contains(uri, name) && (len(ask.Qualifier) == 0 || ask.Qualifier[0] != name) {
			continue
		}
		var raw []byte
		for _, s := range records {
			raw = append(append(raw, byte(len(s))), s...)
		}
		reply[name] = raw
	}
	if len(body) == 0 {
		formats := func(kind int) dict {
			return dict{"type": kind, "audioInputFormats": 0x3fffffc, "audioOutputFormats": 0x3fffffc}
		}
		latency := func(kind int) dict {
			return dict{"type": kind, "audioType": "default", "inputLatencyMicros": 0, "outputLatencyMicros": false}
		}
		for k, v := range (dict{
			"deviceID": r.ID(), "macAddress": r.ID(), "pk": r.publicKey(), "features": uint64(receiverFeatures), "name": r.Name,
			"pi": r.uuid(0), "vv": 2, "statusFlags": 68, "keepAliveLowPower": true, "sourceVersion": receiverVersion,
			"keepAliveSendStatsAsBody": true, "model": receiverModel, "initialVolume": 0.0,
			"audioFormats": []dict{formats(100), formats(101)}, "audioLatencies": []dict{latency(100), latency(101)},
			"displays": []dict{{
				"uuid": r.uuid(1), "widthPhysical": 0, "heightPhysical": 0, "width": 1920, "height": 1080, "widthPixels": 1920,
				"heightPixels": 1080, "rotation": false, "refreshRate": 1.0 / 60, "maxFPS": 60, "overscanned": false, "features": 14,
			}},
		}) {
			reply[k] = v
		}
	}
	return plist.Marshal(reply, plist.BinaryFormat)
}

// pairVerify agrees on a secret with the phone, and proves who this PC is.
func (c *phoneCall) pairVerify(body []byte) ([]byte, error) {
	if len(body) == 4+64 && body[0] == 1 {
		theirs := body[4:36]
		c.theirKey = bytes.Clone(body[36:68])
		mine, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		secret, err := agree(mine, theirs)
		if err != nil {
			return nil, err
		}
		block, err := aes.NewCipher(hash([]byte("Pair-Verify-AES-Key"), secret)[:16])
		if err != nil {
			return nil, err
		}
		public := mine.PublicKey().Bytes()
		c.verify = cipher.NewCTR(block, hash([]byte("Pair-Verify-AES-IV"), secret)[:16])
		c.agreed, c.secret, c.proven = append(bytes.Clone(theirs), public...), secret, false
		proof := ed25519.Sign(c.r.Key, append(bytes.Clone(public), theirs...))
		c.verify.XORKeyStream(proof, proof)
		return append(public, proof...), nil
	}
	if len(body) != 4+ed25519.SignatureSize || c.verify == nil {
		return nil, fmt.Errorf("a proof of %d bytes", len(body))
	}
	proof := bytes.Clone(body[4:])
	c.verify.XORKeyStream(proof, proof)
	c.verify = nil
	if !ed25519.Verify(c.theirKey, c.agreed, proof) {
		return nil, errors.New("wrong proof")
	}
	c.proven = true
	return nil, nil
}
