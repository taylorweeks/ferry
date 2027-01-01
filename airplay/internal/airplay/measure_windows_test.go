package airplay

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"strings"
	"testing"
	"time"
)

func TestScreens(t *testing.T) {
	names := strings.Split(os.Getenv("SCREENS"), ",")
	for _, card := range []bool{true, false} {
		v, err := StartVideo(context.Background(), names[0], 1280, 720, 30, card)
		if err != nil {
			t.Fatal(err)
		}
		v.wantKey.Store(true)
		v.live.Store(true)
		var out []byte
		began, asked, last := time.Now(), 0, time.Now()
		var gap time.Duration
		for time.Since(began) < time.Duration(len(names)+1)*1500*time.Millisecond {
			if n := int(time.Since(began) / (1500 * time.Millisecond)); n > asked {
				asked = n
				v.Show(names[n%len(names)])
			}
			p := <-v.pictures
			gap, last = max(gap, time.Since(last)), time.Now()
			if c := p.config; c != nil {
				n := int(binary.BigEndian.Uint16(c[6:]))
				m := int(binary.BigEndian.Uint16(c[9+n:]))
				out = append(append(append(out, 0, 0, 0, 1), c[8:8+n]...), 0, 0, 0, 1)
				out = append(out, c[11+n:11+n+m]...)
			}
			for b := p.buf[pictureHeader:]; len(b) > 4; {
				n := 4 + int(binary.BigEndian.Uint32(b))
				out, b = append(append(out, 0, 0, 0, 1), b[4:n]...), b[n:]
			}
			v.recycle(p)
		}
		v.Stop()
		t.Logf("card %v: longest wait for a picture %v, %d key pictures", card, gap, bytes.Count(out, []byte{0, 0, 0, 1, 0x67}))
		os.WriteFile(map[bool]string{true: "card.h264", false: "cpu.h264"}[card], out, 0o600)
	}
}
