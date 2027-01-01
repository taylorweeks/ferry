package airplay

/*
#cgo LDFLAGS: -lmfuuid -ld3d11 -ldxgi -ldxguid -lole32 -luser32 -lgdi32 -lwinmm -lavrt
#include <stdint.h>
#include <wchar.h>
typedef struct DTVideo DTVideo;
DTVideo *dt_video_open(const wchar_t *screen, int read_card, int encode_card, int width, int height, int fps, int bitrate, int gop,
	int32_t *status, const char **stage);
void dt_video_close(DTVideo *video);
int32_t dt_video_grab(DTVideo *video, int *changed, int64_t *age);
int32_t dt_video_draw(DTVideo *video);
int32_t dt_video_input(DTVideo *video, int64_t pts, int64_t duration);
int32_t dt_video_output(DTVideo *video, const void **data, uint32_t *size, int64_t *pts,
	const void **config, uint32_t *config_size);
int32_t dt_video_bitrate(DTVideo *video, int bits);
int32_t dt_video_keyframe(DTVideo *video);
void dt_urgent(void);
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

	"golang.org/x/sys/windows"
)

const (
	mfTick = 100 // Media Foundation counts time in units of 100 ns

	stuckAfter = 2 * time.Second  // without a picture from the encoder
	steady     = 30 * time.Second // a way that worked this long gets another chance

	// A still screen is sent for a moment longer, so the picture gets sharp,
	// and then only now and again.
	settle     = 250 * time.Millisecond
	stillEvery = 500 * time.Millisecond

	// Decoders can start at a key picture. Those take many bits, so the others
	// get better if they are rare. Nothing is lost on the way to the TV.
	keyEvery = 10 // seconds

	// How often to ask Windows for a new picture, or the encoder for its work.
	// Waiting inside Windows instead would keep the encoder from the card.
	lookEvery = time.Millisecond
	lookStill = 3 * time.Millisecond

	oldest = 100 * time.Millisecond // a picture that Windows drew longer ago is counted from now
)

var errOtherScreen = errors.New("another screen was chosen")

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
		if errors.Is(err, errOtherScreen) {
			i = first - 1
			continue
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
	gop := keyEvery * v.fps
	kbps := v.kbps.Load()
	var status C.int32_t
	var stage *C.char
	screen := *v.screen.Load()
	name, err := windows.UTF16PtrFromString(screen)
	if err != nil {
		return err
	}
	enc := C.dt_video_open((*C.wchar_t)(unsafe.Pointer(name)), w.read, w.encode, C.int(v.width), C.int(v.height), C.int(v.fps), C.int(kbps*1000), C.int(gop), &status, &stage)
	if enc == nil {
		return hresult(C.GoString(stage), status)
	}
	defer C.dt_video_close(enc)
	C.dt_urgent()

	origin := time.Now().Add(-oldest) // encoders don't like times below zero
	var base time.Duration            // turns the encoder's times into ours
	var stuck time.Time
	made := 0
	// collect passes on the pictures that the encoder has finished.
	collect := func() error {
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
				if !stuck.IsZero() && time.Since(stuck) > stuckAfter {
					return errors.New("the video encoder stopped making pictures")
				}
				return nil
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

	ctx, stop := context.WithCancel(ctx)
	p := newPace(v.fps)
	var drawn time.Time // what was read last
	fresh := false      // and not used yet
	// read waits for the next picture. It also returns without a new one, when
	// the screen doesn't change. meanwhile runs while it waits.
	read := func(meanwhile func() error) (l look, err error) {
		for ; ; time.Sleep(lookEvery) {
			if err := ctx.Err(); err != nil {
				return l, err
			}
			if err := meanwhile(); err != nil {
				return l, err
			}
			now := time.Now()
			if w.read == 0 && !p.welcome(now) {
				continue // this way is too much work to do it more often
			}
			var changed C.int
			var age C.int64_t
			if l.status = C.dt_video_grab(enc, &changed, &age); l.status < 0 {
				return l, nil
			}
			if changed != 0 {
				fresh, drawn = true, now
				if age := time.Duration(age) * mfTick; age > 0 && age < oldest {
					drawn = time.Now().Add(-age)
				}
			}
			now = time.Now()
			if fresh && (w.read == 0 || p.welcome(drawn) || p.overdue(now)) {
				if l.status = C.dt_video_draw(enc); l.status == 1 {
					continue
				}
				fresh, l.at, l.changed = false, drawn, true
				p.took(drawn)
				return l, nil
			}
			if !fresh && p.late(now) {
				l.at = now
				p.repeated(now)
				return l, nil
			}
			if now.Sub(drawn) > time.Second {
				time.Sleep(lookStill - lookEvery)
			}
		}
	}
	next := func() (look, error) { return read(collect) }
	if w.encode == 0 {
		// Windows makes us wait for the screen, so encode in the meantime.
		looks := make(chan look)
		go func() {
			defer close(looks)
			runtime.LockOSThread() // for good, so that GDI's things go with the thread
			C.dt_urgent()
			for {
				l, err := read(func() error { return nil })
				if err != nil {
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
		next = func() (look, error) {
			if l, ok := <-looks; ok {
				return l, nil
			}
			return look{}, ctx.Err()
		}
	}
	defer stop()

	var changed, sent, last time.Time
	owed := false // a picture that the encoder had no room for
	for n := 0; ; {
		var l look
		var err error
		if owed {
			time.Sleep(lookEvery)
			l.at = time.Now()
			err = collect()
		} else {
			l, err = next()
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if l.status < 0 {
			return hresult("read the screen", l.status)
		}
		if *v.screen.Load() != screen {
			return errOtherScreen
		}
		now := time.Now()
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
		if !key && !owed && !v.keyless && now.Sub(changed) > settle && now.Sub(sent) < stillEvery {
			continue
		}
		if key {
			C.dt_video_keyframe(enc)
		}
		if !l.at.After(last) {
			l.at = last.Add(time.Millisecond)
		}
		at := l.at.Sub(origin)
		status := C.dt_video_input(enc, C.int64_t(at/mfTick), C.int64_t(time.Second/time.Duration(v.fps)/mfTick))
		if status < 0 {
			return hresult("encode the screen", status)
		}
		owed = status == 1
		if status != 0 {
			if key {
				v.wantKey.Store(true)
			}
			if status == 2 && made > 0 { // Windows is hiding the screen
				stuck = time.Time{}
				continue
			}
		} else {
			if n == 0 {
				base = at
			}
			n++
			sent, last = now, l.at
			v.keyless = v.keyless || key
		}
		if stuck.IsZero() {
			stuck = now
		}
		if err := collect(); err != nil {
			return err
		}
	}
}
