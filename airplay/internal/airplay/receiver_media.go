package airplay

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"sync"
	"time"

	"howett.net/plist"
)

// fairPlay answers the two steps of Apple's key exchange, from the TV's side.
func (c *phoneCall) fairPlay(body []byte) ([]byte, error) {
	switch len(body) {
	case 16:
		if err := validateFPSAPRecord(body, 1, 4); err != nil {
			return nil, err
		}
		mode := body[14]
		if int(mode) >= len(fairplayMessageIV) {
			return nil, fmt.Errorf("FairPlay mode %d", mode)
		}
		c.ours[0], c.ours[1] = 0, 1
		if _, err := rand.Read(c.ours[2:]); err != nil {
			return nil, err
		}
		m2 := newFPSAPRecord(2, 130)
		m2[12], m2[13] = 2, mode
		return m2, encryptFairPlayMessage(mode, c.ours[:], m2[14:])
	case 164:
		if err := validateFPSAPRecord(body, 3, 152); err != nil {
			return nil, err
		}
		if int(body[12]) >= len(fairplayMessageIV) {
			return nil, fmt.Errorf("FairPlay mode %d", body[12])
		}
		c.m3 = bytes.Clone(body)
		m4 := newFPSAPRecord(4, 20)
		copy(m4[12:], body[144:])
		return m4, nil
	}
	return nil, fmt.Errorf("a FairPlay message of %d bytes", len(body))
}

// unwrap recovers the key that the phone encrypts everything with.
func (c *phoneCall) unwrap(sealed []byte) ([]byte, error) {
	if c.m3 == nil || len(sealed) != 72 {
		return nil, fmt.Errorf("a sealed key of %d bytes, FairPlay done: %v", len(sealed), c.m3 != nil)
	}
	wrapping := deriveFairPlayWrappingKey(c.ours, c.m3)
	block, err := aes.NewCipher(wrapping[:])
	if err != nil {
		return nil, err
	}
	key := make([]byte, 16)
	block.Decrypt(key, sealed[56:72])
	for i := range key {
		key[i] ^= sealed[16+i]
	}
	var theirs [128]byte
	decryptFairPlayMessage(c.m3, theirs[:])
	macKey := fpsapDescriptorForSAP(theirs, c.ours)
	mac := hmac.New(sha1.New, macKey[:])
	mac.Write(sealed[:36])
	mac.Write(key)
	if !hmac.Equal(mac.Sum(nil), sealed[36:56]) {
		log.Print("phone: its key has another signature than expected")
	}
	if c.proven {
		key = hash(key, c.secret)[:16]
	}
	return key, nil
}

type phoneStream struct {
	Type         uint64 `plist:"type"`
	ConnectionID any    `plist:"streamConnectionID"`
	ControlPort  uint64 `plist:"controlPort"`
	Format       uint64 `plist:"ct"`
	Samples      uint64 `plist:"spf"`
}

const (
	streamSound  = 96
	streamScreen = 110
)

func (c *phoneCall) setup(body []byte) ([]byte, error) {
	var ask struct {
		Key        []byte        `plist:"ekey"`
		IV         []byte        `plist:"eiv"`
		Name       string        `plist:"name"`
		Model      string        `plist:"model"`
		Timing     string        `plist:"timingProtocol"`
		TimingPort uint64        `plist:"timingPort"`
		Streams    []phoneStream `plist:"streams"`
	}
	if _, err := plist.Unmarshal(body, &ask); err != nil {
		return nil, err
	}
	reply := dict{}
	if len(ask.Key) > 0 {
		key, err := c.unwrap(ask.Key)
		if err != nil {
			return nil, err
		}
		if len(ask.IV) != aes.BlockSize {
			return nil, fmt.Errorf("an IV of %d bytes", len(ask.IV))
		}
		c.key, c.iv, c.name = key, ask.IV, ask.Name
		if c.name == "" {
			c.name = "iPhone"
		}
		log.Printf("phone %q (%s) with timing %q", c.name, ask.Model, ask.Timing)
		timing, err := c.listenUDP()
		if err != nil {
			return nil, err
		}
		if ask.TimingPort > 0 {
			c.working.Add(1)
			go c.keepTime(timing, c.address(ask.TimingPort))
		}
		reply["timingPort"], reply["eventPort"] = portOf(timing), 0
	}
	if len(ask.Streams) == 0 {
		return plist.Marshal(reply, plist.BinaryFormat)
	}
	if c.key == nil {
		return nil, errors.New("a stream without a key")
	}
	var streams []dict
	for _, s := range ask.Streams {
		var answer dict
		var err error
		switch s.Type {
		case streamScreen:
			answer, err = c.startScreen(plistUint(s.ConnectionID))
		case streamSound:
			answer, err = c.startSound(s)
		default:
			err = fmt.Errorf("a stream of type %d", s.Type)
		}
		if err != nil {
			return nil, err
		}
		answer["type"] = s.Type
		streams = append(streams, answer)
	}
	reply["streams"] = streams
	return plist.Marshal(reply, plist.BinaryFormat)
}

// over reports whether a goodbye ends the call, or only one stream of it.
func (c *phoneCall) over(body []byte) bool {
	var bye struct {
		Streams []phoneStream `plist:"streams"`
	}
	plist.Unmarshal(body, &bye)
	for _, s := range bye.Streams {
		if s.Type == streamScreen {
			return true
		}
	}
	return len(bye.Streams) == 0
}

func (c *phoneCall) address(port uint64) *net.UDPAddr {
	a := c.conn.RemoteAddr().(*net.TCPAddr)
	return &net.UDPAddr{IP: a.IP, Zone: a.Zone, Port: int(port)}
}

func (c *phoneCall) listenUDP() (*net.UDPConn, error) {
	conn, err := net.ListenUDP("udp", nil)
	if err == nil && !c.keep(conn) {
		err = net.ErrClosed
	}
	return conn, err
}

// keepTime asks the phone for its time, as a TV does. Phones expect that.
func (c *phoneCall) keepTime(conn *net.UDPConn, phone *net.UDPAddr) {
	defer c.working.Done()
	go io.Copy(io.Discard, conn)
	for {
		ask := append([]byte{0x80, 0xd2, 0, 7}, make([]byte, 20)...)
		if _, err := conn.WriteToUDP(binary.BigEndian.AppendUint64(ask, ntpNow()), phone); errors.Is(err, net.ErrClosed) {
			return
		}
		select {
		case <-c.done:
			return
		case <-time.After(3 * time.Second):
		}
	}
}

// ---------- the picture ----------

func (c *phoneCall) startScreen(id uint64) (dict, error) {
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		return nil, err
	}
	if !c.keep(l) {
		return nil, net.ErrClosed
	}
	secret := func(name string) []byte { return hash(fmt.Appendf(nil, "AirPlayStream%s%d", name, id), c.key)[:16] }
	block, err := aes.NewCipher(secret("Key"))
	if err != nil {
		return nil, err
	}
	open := cipher.NewCTR(block, secret("IV"))

	c.r.take(c)
	c.mu.Lock()
	again := c.showing
	c.showing = true
	c.mu.Unlock()
	if !again {
		c.r.Begin(c.name, func() { go c.close() })
	}
	c.working.Add(1)
	go func() {
		defer c.working.Done()
		conn, err := l.Accept()
		l.Close()
		if err != nil {
			return
		}
		if c.keep(conn) {
			log.Printf("phone %q: its screen ended: %v", c.name, c.watch(conn, open))
			go c.close()
		}
	}()
	return dict{"dataPort": l.Addr().(*net.TCPAddr).Port}, nil
}

// watch passes on the picture until it ends.
func (c *phoneCall) watch(conn net.Conn, open cipher.Stream) error {
	float := func(b []byte) int { return int(math.Float32frombits(binary.LittleEndian.Uint32(b))) }
	var head [128]byte
	for {
		if _, err := io.ReadFull(conn, head[:]); err != nil {
			return err
		}
		size := binary.LittleEndian.Uint32(head[:])
		if size > maxVideoPacket {
			return fmt.Errorf("a picture of %d bytes", size)
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(conn, data); err != nil {
			return err
		}
		part := ScreenPart{Data: data}
		switch head[4] {
		case 0:
			open.XORKeyStream(data, data)
			at := binary.LittleEndian.Uint64(head[8:])
			part.At = time.Duration(at>>32)*time.Second + time.Duration(at&0xffffffff*uint64(time.Second)>>32)
		case 1:
			if size < 8 || data[0] != 1 {
				return errors.New("not H.264")
			}
			part = ScreenPart{Settings: true, Width: float(head[56:]), Height: float(head[60:]), Data: showAtOnce(data)}
		default:
			continue // a report, or a sign of life
		}
		if err := c.r.Picture(part); err != nil {
			return err
		}
	}
}

// ---------- the sound ----------

// How many packets to wait for a late one. Each is 11 ms of sound.
const soundPatience = 4

type phoneSound struct {
	open cipher.Block
	iv   []byte
	play func([]int16)
	ask  func(from, count uint16) // for packets to be sent again

	mu      sync.Mutex
	decoder eldDecoder
	started bool
	next    uint16
	early   map[uint16][]byte
	volume  float64
}

func (c *phoneCall) startSound(s phoneStream) (dict, error) {
	if c.r.deaf {
		data, err := c.listenUDP()
		if err != nil {
			return nil, err
		}
		return dict{"dataPort": portOf(data), "controlPort": portOf(data)}, nil
	}
	if s.Format != 8 || s.Samples != 0 && s.Samples != eldFrame {
		return nil, fmt.Errorf("sound of type %d with %d samples", s.Format, s.Samples)
	}
	block, err := aes.NewCipher(c.key)
	if err != nil {
		return nil, err
	}
	data, err := c.listenUDP()
	if err != nil {
		return nil, err
	}
	control, err := c.listenUDP()
	if err != nil {
		return nil, err
	}
	to := c.address(s.ControlPort)
	p := &phoneSound{open: block, iv: c.iv, play: c.r.Sound, early: map[uint16][]byte{}, volume: 1}
	p.ask = func(from, count uint16) {
		if s.ControlPort > 0 {
			ask := binary.BigEndian.AppendUint16([]byte{0x80, 0xd5, 0, 1}, from)
			control.WriteToUDP(binary.BigEndian.AppendUint16(ask, count), to)
		}
	}
	c.sound = p
	receive := func(conn *net.UDPConn, again bool) {
		defer c.working.Done()
		buf := make([]byte, 4096)
		for {
			n, err := conn.Read(buf)
			if errors.Is(err, net.ErrClosed) {
				return
			}
			b := buf[:n]
			if again { // a packet that was lost, inside another
				if n < 4 || b[1]&0x7f != 0x56 {
					continue
				}
				b = b[4:]
			}
			if err == nil && len(b) >= 12 {
				p.packet(b)
			}
		}
	}
	c.working.Add(2)
	go receive(data, false)
	go receive(control, true)
	return dict{"dataPort": portOf(data), "controlPort": portOf(control)}, nil
}

// setVolume follows the phone's volume buttons: 0 dB is full, -30 almost
// silent and -144 silent.
func (p *phoneSound) setVolume(db float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.volume = 0
	if db > -100 {
		p.volume = math.Pow(10, min(db, 0)/20)
	}
}

// packet puts the packets in order and plays what is due.
func (p *phoneSound) packet(b []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := binary.BigEndian.Uint16(b[2:])
	if !p.started {
		p.started, p.next = true, n
	}
	ahead := int16(n - p.next)
	if ahead < 0 && ahead > -200 {
		return // too late, or twice
	}
	if ahead < 0 || ahead > 200 { // it started over
		clear(p.early)
		p.next, ahead = n, 0
	}
	if _, twice := p.early[n]; twice {
		return
	}
	if ahead > 0 && len(p.early) == 0 {
		p.ask(p.next, uint16(ahead))
	}
	p.early[n] = bytes.Clone(b[12:])
	for len(p.early) > 0 {
		payload, here := p.early[p.next]
		if !here && int16(n-p.next) < soundPatience {
			return
		}
		delete(p.early, p.next)
		p.next++
		p.sound(payload)
	}
}

func (p *phoneSound) sound(payload []byte) {
	switch {
	case len(payload) == 0: // lost
		p.out(p.decoder.guess())
		return
	case len(payload) <= 4: // marked as silent
		p.out(p.decoder.silence())
		return
	}
	whole := len(payload) / aes.BlockSize * aes.BlockSize // the rest isn't encrypted
	cipher.NewCBCDecrypter(p.open, p.iv).CryptBlocks(payload[:whole], payload[:whole])
	samples, err := p.decoder.decode(payload)
	if err != nil {
		samples = p.decoder.guess()
	}
	p.out(samples)
}

func (p *phoneSound) out(samples []int16) {
	if p.volume < 1 {
		for i, v := range samples {
			samples[i] = int16(math.Round(float64(v) * p.volume))
		}
	}
	p.play(samples)
}
