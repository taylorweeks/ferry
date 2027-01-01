package airplay

import (
	"bytes"
	"crypto/aes"
	"crypto/ed25519"
	"testing"
)

// Anyone on the network can send these things, so nothing may crash or hang.

func FuzzSound(f *testing.F) {
	for i, s := range soundFrames() {
		if i%9 == 0 {
			f.Add(s)
		}
	}
	f.Fuzz(func(t *testing.T, frame []byte) {
		var d eldDecoder
		for range 2 {
			if _, err := d.decode(frame); err != nil {
				d.guess()
			}
		}
	})
}

func FuzzSoundPacket(f *testing.F) {
	f.Add([]byte{0x80, 0x60, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 1, 2, 3, 4, 5}, uint16(3))
	block, _ := aes.NewCipher(make([]byte, 16))
	f.Fuzz(func(t *testing.T, b []byte, next uint16) {
		if len(b) < 12 {
			return
		}
		p := &phoneSound{open: block, iv: make([]byte, 16), play: func([]int16) {}, ask: func(_, _ uint16) {}, early: map[uint16][]byte{}, volume: 1}
		p.started, p.next = true, next
		for i := range 8 {
			b[3] += byte(i)
			p.packet(b)
		}
		if len(p.early) > 200 {
			t.Error("too much is kept")
		}
	})
}

func FuzzPictureSettings(f *testing.F) {
	for _, name := range []string{"portrait", "landscape"} {
		f.Add(clip(name)[0].data)
	}
	f.Fuzz(func(t *testing.T, config []byte) { showAtOnce(config) })
}

func FuzzRequest(f *testing.F) {
	f.Add("POST", "/fp-setup", newFPSAPRecord(1, 4))
	f.Add("POST", "/fp-setup", newFPSAPRecord(3, 152))
	f.Add("POST", "/pair-verify", append([]byte{1, 0, 0, 0}, make([]byte, 64)...))
	f.Add("GET", "/info?txtAirPlay", []byte("bplist00"))
	f.Add("SET_PARAMETER", "x", []byte("volume: -20\r\n"))
	f.Add("TEARDOWN", "x", []byte("bplist00\xd0\x08"))
	r := &Receiver{Name: "PC", Key: ed25519.NewKeyFromSeed(make([]byte, 32))}
	f.Fuzz(func(t *testing.T, method, uri string, body []byte) {
		c := &phoneCall{r: r, done: make(chan struct{})}
		if method == "SETUP" && len(body) > 0 {
			c.setup(body)
			return
		}
		c.answer(method, uri, map[string]string{}, body)
		c.over(body)
	})
}

func FuzzWire(f *testing.F) {
	f.Add([]byte("GET /info RTSP/1.0\r\nCSeq: 1\r\nContent-Length: 3\r\n\r\nabcGET"))
	f.Fuzz(func(t *testing.T, b []byte) {
		w := newWire(bytes.NewReader(b))
		for range 4 {
			if _, _, _, err := w.message(); err != nil {
				return
			}
		}
	})
}

func FuzzTV(f *testing.F) {
	f.Add([]byte("\x0dsrcvers=377.1"))
	f.Fuzz(func(t *testing.T, b []byte) {
		parseTXT(txtRecords(b))
		unescapeDNSName(string(b))
		parseFeatures(string(b))
		parseReport(b)
		parseVolume(b)
		parseDigestChallenge(string(b))
		units(b, func([]byte) {})
	})
}
