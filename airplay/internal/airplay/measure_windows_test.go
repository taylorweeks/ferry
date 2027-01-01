package airplay

import (
	"context"
	"os"
	"slices"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// animate keeps part of the screen moving, like a video does.
func animate(ctx context.Context) {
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
					t.Logf("settings % x", p.config)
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
