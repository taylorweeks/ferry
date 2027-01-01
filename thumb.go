package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

const thumbSide = 320 // the shorter side, in pixels

var thumbSlots = make(chan struct{}, min(4, max(2, runtime.NumCPU()/2))) // big photos take memory, so a few at a time

// bigTurn lets one huge picture in at a time: each can take half a gigabyte.
var bigTurn sync.Mutex

const bigPicture = 30_000_000 // pixels

func thumbDir() string { return filepath.Join(dataDir(), "thumbs") }

// thumbnail returns a small JPG of a picture, kept on disk after the first time.
func thumbnail(path string) ([]byte, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%d|%d", path, st.Size(), st.ModTime().UnixNano()))
	saved := filepath.Join(thumbDir(), hex.EncodeToString(sum[:12])+".jpg")
	if b, err := os.ReadFile(saved); err == nil {
		return b, nil
	}
	thumbSlots <- struct{}{}
	defer func() { <-thumbSlots }()
	b, err := makeThumb(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(thumbDir(), 0o700); err == nil {
		if err := os.WriteFile(saved, b, 0o600); err != nil {
			log.Print(err)
		}
	}
	return b, nil
}

// pruneThumbs drops thumbnails that are a month old.
func pruneThumbs() {
	l, _ := os.ReadDir(thumbDir())
	for _, e := range l {
		if st, err := e.Info(); err == nil && time.Since(st.ModTime()) > 30*24*time.Hour {
			os.Remove(filepath.Join(thumbDir(), e.Name()))
		}
	}
}

func makeThumb(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	turn := jpegOrientation(bufio.NewReader(f))
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	c, _, err := image.DecodeConfig(bufio.NewReader(f))
	if err != nil {
		return nil, err
	}
	if c.Width < 1 || c.Height < 1 || c.Width > 120_000_000/c.Height {
		return nil, errors.New("picture is too big to preview")
	}
	if c.Width*c.Height > bigPicture {
		bigTurn.Lock()
		defer bigTurn.Unlock()
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	src, _, err := image.Decode(bufio.NewReaderSize(f, 1<<16))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	err = jpeg.Encode(&out, shrink(src, turn), &jpeg.Options{Quality: 82})
	return out.Bytes(), err
}

// shrink makes the shorter side thumbSide, trims very long pictures, and turns
// the result the right way up. Each new pixel averages up to 16 old ones.
func shrink(src image.Image, turn int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	short := min(w, h)
	side := min(short, thumbSide)
	// A square from the middle is all the window shows.
	x0, y0 := b.Min.X+(w-short)/2, b.Min.Y+(h-short)/2
	step := float64(short) / float64(side)
	n := min(4, max(1, int(step+0.5)))
	at, rgb := pixelReader(src)
	dst := image.NewRGBA(image.Rect(0, 0, side, side))
	for y := range side {
		for x := range side {
			var r, g, bl uint32
			for j := range n {
				sy := y0 + int((float64(y)+(float64(j)+0.5)/float64(n))*step)
				for i := range n {
					sx := x0 + int((float64(x)+(float64(i)+0.5)/float64(n))*step)
					p, q, s := at(sx, sy)
					r, g, bl = r+uint32(p), g+uint32(q), bl+uint32(s)
				}
			}
			k := uint32(n * n)
			p, q, s := rgb(uint8(r/k), uint8(g/k), uint8(bl/k))
			dx, dy := turned(x, y, side-1, turn)
			o := dst.PixOffset(dx, dy)
			dst.Pix[o], dst.Pix[o+1], dst.Pix[o+2], dst.Pix[o+3] = p, q, s, 255
		}
	}
	return dst
}

// pixelReader returns how to read a pixel, and how to turn that into red, green
// and blue. Averages can be made in between, which saves most of the work.
func pixelReader(m image.Image) (at func(x, y int) (a, b, c uint8), rgb func(a, b, c uint8) (uint8, uint8, uint8)) {
	if p, ok := m.(*image.YCbCr); ok { // nearly every photo
		return func(x, y int) (uint8, uint8, uint8) {
			i, j := p.YOffset(x, y), p.COffset(x, y)
			return p.Y[i], p.Cb[j], p.Cr[j]
		}, color.YCbCrToRGB
	}
	same := func(r, g, b uint8) (uint8, uint8, uint8) { return r, g, b }
	return func(x, y int) (uint8, uint8, uint8) {
		r, g, b, a := m.At(x, y).RGBA()
		w := 0xffff - a // clear areas become white
		return uint8((r + w) >> 8), uint8((g + w) >> 8), uint8((b + w) >> 8)
	}, same
}

// turned maps a pixel of a square picture through its EXIF orientation.
func turned(x, y, m, turn int) (int, int) {
	switch turn {
	case 2:
		return m - x, y
	case 3:
		return m - x, m - y
	case 4:
		return x, m - y
	case 5:
		return y, x
	case 6:
		return m - y, x
	case 7:
		return m - y, m - x
	case 8:
		return y, m - x
	}
	return x, y
}

// jpegOrientation reads how a JPG should be turned, or 1.
func jpegOrientation(r *bufio.Reader) int {
	var h [4]byte
	if _, err := io.ReadFull(r, h[:2]); err != nil || h[0] != 0xFF || h[1] != 0xD8 {
		return 1
	}
	for {
		if _, err := io.ReadFull(r, h[:]); err != nil || h[0] != 0xFF || h[1] == 0xDA {
			return 1
		}
		n := int(binary.BigEndian.Uint16(h[2:])) - 2
		if n < 0 {
			return 1
		}
		if h[1] != 0xE1 {
			if _, err := r.Discard(n); err != nil {
				return 1
			}
			continue
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return 1
		}
		if t, ok := bytes.CutPrefix(b, []byte("Exif\x00\x00")); ok {
			return tiffOrientation(t)
		}
	}
}

func tiffOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var o binary.ByteOrder = binary.BigEndian
	if t[0] == 'I' {
		o = binary.LittleEndian
	}
	p := int64(o.Uint32(t[4:]))
	if p+2 > int64(len(t)) {
		return 1
	}
	for k := range int64(o.Uint16(t[p:])) {
		e := p + 2 + k*12
		if e+12 > int64(len(t)) {
			return 1
		}
		if o.Uint16(t[e:]) == 0x0112 {
			if v := int(o.Uint16(t[e+8:])); v >= 1 && v <= 8 {
				return v
			}
			return 1
		}
	}
	return 1
}
