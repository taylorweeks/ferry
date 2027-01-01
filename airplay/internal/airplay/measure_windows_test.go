package airplay

import (
	"context"
	"os"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"
	"unsafe"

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

// TestProbe says which parts of reading the screen with a graphics card work here.
func TestProbe(t *testing.T) {
	if os.Getenv("MEASURE") == "" {
		t.Skip("no MEASURE")
	}
	call := func(o uintptr, place int, args ...uintptr) uint32 {
		table := *(*uintptr)(unsafe.Pointer(o))
		f := *(*uintptr)(unsafe.Pointer(table + uintptr(place)*8))
		r, _, _ := syscall.SyscallN(f, append([]uintptr{o}, args...)...)
		return uint32(r)
	}
	id := func(s string) uintptr { g, _ := windows.GUIDFromString(s); return uintptr(unsafe.Pointer(&g)) }
	var factory uintptr
	windows.NewLazySystemDLL("dxgi.dll").NewProc("CreateDXGIFactory1").Call(id("{770aae78-f26f-4dba-a829-253c83d1b387}"), uintptr(unsafe.Pointer(&factory)))
	create := windows.NewLazySystemDLL("d3d11.dll").NewProc("D3D11CreateDevice")
	for a := uintptr(0); ; a++ {
		var adapter uintptr
		if call(factory, 12, a, uintptr(unsafe.Pointer(&adapter))) != 0 {
			break
		}
		var desc [312]byte
		call(adapter, 10, uintptr(unsafe.Pointer(&desc)))
		name := windows.UTF16ToString((*[128]uint16)(unsafe.Pointer(&desc))[:])
		for _, flags := range []uintptr{0x20, 0x820} {
			var device, context uintptr
			r, _, _ := create.Call(adapter, 0, 0, flags, 0, 0, 7, uintptr(unsafe.Pointer(&device)), 0, uintptr(unsafe.Pointer(&context)))
			t.Logf("%s: device with flags %x: %08x", name, flags, uint32(r))
			if device == 0 {
				continue
			}
			var video uintptr
			t.Logf("  video device: %08x", call(device, 0, id("{10ec4d5b-975a-4689-b9e4-d0aac30fe333}"), uintptr(unsafe.Pointer(&video))))
			for o := uintptr(0); ; o++ {
				var output, output1, copied uintptr
				if r := call(adapter, 7, o, uintptr(unsafe.Pointer(&output))); r != 0 {
					t.Logf("  output %d: %08x", o, r)
					break
				}
				call(output, 0, id("{00cddea8-939b-4b83-a340-a685226666cc}"), uintptr(unsafe.Pointer(&output1)))
				t.Logf("  copy output %d: %08x", o, call(output1, 22, device, uintptr(unsafe.Pointer(&copied))))
			}
		}
	}
}
