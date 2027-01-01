package airplay

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// animate keeps part of the screen moving, like a video does.
func animate(ctx context.Context) {
	runtime.LockOSThread() // the screen's DC goes with its thread
	user, gdi := windows.NewLazySystemDLL("user32.dll"), windows.NewLazySystemDLL("gdi32.dll")
	dc, _, _ := user.NewProc("GetDC").Call(0)
	blit := gdi.NewProc("PatBlt")
	brush, pick := gdi.NewProc("CreateSolidBrush"), gdi.NewProc("SelectObject")
	var brushes []uintptr
	for i := range uintptr(16) {
		b, _, _ := brush.Call(i*0x0f1e2d&0xffffff | 0x202020)
		brushes = append(brushes, b)
	}
	tick := time.NewTicker(time.Second / 60)
	defer tick.Stop()
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		for i := range 40 {
			pick.Call(dc, brushes[(n+i)%16])
			blit.Call(dc, uintptr((i*97+n*7)%900), uintptr(i*15), 90, 14, 0x00F00021)
		}
	}
}

func cpuTime() time.Duration {
	var a, b, k, u syscall.Filetime
	p, _ := syscall.GetCurrentProcess()
	syscall.GetProcessTimes(p, &a, &b, &k, &u)
	d := func(f syscall.Filetime) time.Duration {
		return time.Duration(int64(f.HighDateTime)<<32|int64(f.LowDateTime)) * 100
	}
	return d(k) + d(u)
}

// TestMeasure prints how quickly the screen is captured and encoded here.
func TestMeasure(t *testing.T) {
	if os.Getenv("MEASURE") == "" {
		t.Skip("no MEASURE")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go animate(ctx)
	for _, fps := range []int{30, 60} {
		for _, card := range []bool{true, false} {
			v, err := StartVideo(ctx, 1920, 1080, fps, card)
			if err != nil {
				t.Errorf("fps %d, card %v: %v", fps, card, err)
				continue
			}
			v.wantKey.Store(true)
			v.live.Store(true)
			var ages, gaps []time.Duration
			var last time.Time
			bytes, began, cpu := 0, time.Now(), cpuTime()
			for time.Since(began) < 6*time.Second {
				p := <-v.pictures
				ages = append(ages, time.Since(p.at))
				if !last.IsZero() {
					gaps = append(gaps, p.at.Sub(last))
				}
				last = p.at
				bytes += len(p.buf)
				if p.config != nil && len(ages) < 3 {
					t.Logf("settings % x", p.config[:12])
				}
				v.recycle(p)
			}
			took := time.Since(began)
			at := func(d []time.Duration, part float64) time.Duration {
				slices.Sort(d)
				return d[int(float64(len(d)-1)*part)].Round(100 * time.Microsecond)
			}
			t.Logf("fps %d, card %v: %.1f pictures/s, age %v / %v / %v (half, 95%%, most), gap %v / %v / %v, %.1f Mbps, %.0f%% of a core",
				fps, card, float64(len(ages))/took.Seconds(), at(ages, .5), at(ages, .95), at(ages, 1), at(gaps, .05), at(gaps, .5), at(gaps, .95),
				float64(bytes)*8/took.Seconds()/1e6, 100*(cpuTime()-cpu).Seconds()/took.Seconds())
			v.Stop()
		}
	}
}

// TestSound plays a tone on the speakers, records what Windows plays, and
// compares. It needs a sound device.
func TestSound(t *testing.T) {
	if os.Getenv("MEASURE") == "" {
		t.Skip("no MEASURE")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	in, err := StartAudio(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Stop()
	var s Speaker
	defer s.Close()
	var mu sync.Mutex
	starts := []time.Time{}
	go func() { // a phone that sends a beep twice a second over a steady tone
		began := time.Now()
		for n := 0; ctx.Err() == nil; n++ {
			at := began.Add(time.Duration(n) * 480 * time.Second / sampleRate)
			time.Sleep(time.Until(at) + time.Duration(n%5)*time.Millisecond)
			block := make([]int16, 960)
			for i := range 480 {
				k := n*480 + i
				v := 3000 * math.Sin(2*math.Pi*1000*float64(k)/sampleRate)
				if k%22050 == 0 {
					mu.Lock()
					starts = append(starts, time.Now())
					mu.Unlock()
				}
				if k%22050 < 441 {
					v *= 8
				}
				block[2*i], block[2*i+1] = int16(v), int16(v)
			}
			s.Play(block)
		}
	}()
	buf := make([]byte, 441*sampleBytes)
	var delays []time.Duration
	quiet, loud, samples := 0, false, 0
	var tone []float32
	for end := time.Now().Add(12 * time.Second); time.Now().Before(end); {
		at, _, err := in.read(ctx, buf)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < len(buf); i += sampleBytes {
			v := int16(binary.LittleEndian.Uint16(buf[i:]))
			samples++
			if samples < 4*sampleRate {
				continue
			}
			tone = append(tone, float32(v)/32768, 0)
			if v > -40 && v < 40 {
				quiet++
			}
			if big := v > 6000; big && !loud {
				loud = true
				when := at.Add(samplesDuration(i / sampleBytes))
				mu.Lock()
				for k := len(starts) - 1; k >= 0; k-- {
					if d := when.Sub(starts[k]); d > 0 {
						delays = append(delays, d)
						break
					}
				}
				mu.Unlock()
				go func() {}()
				samples = max(samples, 4*sampleRate)
			} else if v < 100 && v > -100 && loud && len(tone)%20 == 0 {
				loud = len(tone)%(sampleRate/2) < 2000
			}
		}
	}
	slices.Sort(delays)
	if len(delays) == 0 {
		t.Fatal("heard nothing")
	}
	s.mu.Lock()
	t.Logf("from phone to speaker %v / %v / %v (least, half, most of %d), %.1f ms wait, %d near-zero samples of %d",
		delays[0], delays[len(delays)/2], delays[len(delays)-1], len(delays), (float64(s.waiting.end)-s.waiting.at)/sinceMs, quiet, len(tone)/2)
	s.mu.Unlock()
}
