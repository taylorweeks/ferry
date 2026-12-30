package airplay

/*
#cgo LDFLAGS: -lmfuuid -ld3d11 -ldxgi -ldxguid -lole32 -luser32 -lgdi32 -lwinmm
#include <stdint.h>
typedef struct DTVideo DTVideo;
DTVideo *dt_video_open(int read_card, int encode_card, int width, int height, int fps, int bitrate, int gop,
	int32_t *status, const char **stage);
void dt_video_close(DTVideo *video);
int32_t dt_video_grab(DTVideo *video, int *changed);
int32_t dt_video_input(DTVideo *video, int64_t pts, int64_t duration);
int32_t dt_video_output(DTVideo *video, const void **data, uint32_t *size, int64_t *pts,
	const void **config, uint32_t *config_size);
int32_t dt_video_bitrate(DTVideo *video, int bits);
int32_t dt_video_keyframe(DTVideo *video);
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime"
	"time"
	"unsafe"
)

const (
	mfTick = 100 // Media Foundation counts time in units of 100 ns

	stuckAfter = 2 * time.Second  // without a picture from the encoder
	steady     = 30 * time.Second // a way that worked this long gets another chance

	// A still screen is sent for a moment longer, so the picture gets sharp,
	// and then only now and again.
	settle     = 250 * time.Millisecond
	stillEvery = 500 * time.Millisecond
)

func hresult(what string, status C.int32_t) error {
	return fmt.Errorf("%s: HRESULT 0x%08x", what, uint32(status))
}

// way is where the two halves of the work happen.
type way struct {
	name         string
	read, encode C.int // 1 for the graphics card
}

var ways = []way{
	{"the graphics card", 1, 1},
	{"the graphics card, with encoding on the processor", 1, 0},
	{"the processor", 0, 0},
}

// capture uses the quickest way that works on this PC.
func (v *Video) capture(ctx context.Context) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	first := 0
	if !v.card {
		first = len(ways) - 1
	}
	for i := first; ; i++ {
		began := time.Now()
		err := v.captureBy(ctx, ways[i])
		if ctx.Err() != nil {
			return nil
		}
		log.Printf("showing the screen with %s: %v", ways[i].name, err)
		if time.Since(began) > steady {
			i = first - 1 // the graphics card or screen has changed
		} else if i == len(ways)-1 {
			return err
		}
	}
}

// look is one reading of the screen.
type look struct {
	at      time.Time
	changed bool
	status  C.int32_t
}

func (v *Video) captureBy(ctx context.Context, w way) error {
	gop := 2 * v.fps
	kbps := v.kbps.Load()
	var status C.int32_t
	var stage *C.char
	enc := C.dt_video_open(w.read, w.encode, C.int(v.width), C.int(v.height), C.int(v.fps), C.int(kbps*1000), C.int(gop), &status, &stage)
	if enc == nil {
		return hresult(C.GoString(stage), status)
	}
	defer C.dt_video_close(enc)

	ctx, stop := context.WithCancel(ctx)
	every := time.Second / time.Duration(v.fps)
	tick := time.NewTicker(every)
	defer tick.Stop()
	read := func() (l look, ok bool) {
		select {
		case <-ctx.Done():
			return l, false
		case <-tick.C:
		}
		var changed C.int
		l.at = time.Now()
		l.status = C.dt_video_grab(enc, &changed)
		l.changed = changed != 0
		return l, true
	}
	next := read
	if w.encode == 0 {
		// Windows makes us wait for the screen, so encode in the meantime.
		looks := make(chan look)
		go func() {
			defer close(looks)
			runtime.LockOSThread() // for good, so that GDI's things go with the thread
			for {
				l, ok := read()
				if !ok {
					return
				}
				select {
				case looks <- l:
				case <-ctx.Done():
					return
				}
			}
		}()
		defer func() {
			for range looks {
			}
		}()
		next = func() (look, bool) { l, ok := <-looks; return l, ok }
	}
	defer stop()

	origin := time.Now()
	var base time.Duration // turns the encoder's times into ours
	var changed, sent, stuck time.Time
	for n, made := 0, 0; ; {
		l, ok := next()
		if !ok {
			return nil
		}
		if l.status < 0 {
			return hresult("read the screen", l.status)
		}
		now := l.at
		if l.changed {
			changed = now
		}
		if len(v.pictures) == cap(v.pictures) {
			continue // the network is behind, so skip this picture before encoding it
		}
		if want := v.kbps.Load(); want != kbps {
			kbps = want
			if status := C.dt_video_bitrate(enc, C.int(kbps*1000)); status < 0 {
				log.Print(hresult("change the video bitrate", status))
			}
		}
		key := v.wantKey.Swap(false) || n%gop == 0
		if !key && now.Sub(changed) > settle && now.Sub(sent) < stillEvery {
			continue
		}
		if key {
			C.dt_video_keyframe(enc)
		}
		at := now.Sub(origin)
		status := C.dt_video_input(enc, C.int64_t(at/mfTick), C.int64_t(every/mfTick))
		if status < 0 {
			return hresult("encode the screen", status)
		}
		if status == 2 { // Windows is hiding the screen
			if key {
				v.wantKey.Store(true)
			}
			if made > 0 {
				continue
			}
		}
		if status == 0 {
			if n == 0 {
				base = at
			}
			n++
			sent = now
		}
		if stuck.IsZero() {
			stuck = now
		} else if now.Sub(stuck) > stuckAfter {
			return errors.New("the video encoder stopped making pictures")
		}
		for retries := 0; ; {
			var data, header unsafe.Pointer
			var size, headerSize C.uint32_t
			var pts C.int64_t
			status := C.dt_video_output(enc, &data, &size, &pts, &header, &headerSize)
			if status == 2 && retries < 2 { // the encoder changed its output format
				retries++
				continue
			}
			if status == 1 {
				break
			}
			if status != 0 || size == 0 {
				return hresult("finish a picture", status)
			}
			if made == 0 { // encoders can count from anywhere
				base -= time.Duration(pts) * mfTick
				log.Printf("showing the screen with %s, %dx%d at %d kbps", w.name, v.width, v.height, kbps)
			}
			made++
			stuck = time.Time{}
			v.deliver(ctx, unsafe.Slice((*byte)(data), int(size)), unsafe.Slice((*byte)(header), int(headerSize)),
				origin.Add(base+time.Duration(pts)*mfTick))
		}
	}
}
