package airplay

/*
#cgo LDFLAGS: -lmfplat -luser32 -lgdi32
#include <stdint.h>
typedef struct DTVideo DTVideo;
DTVideo *dt_video_open(int width, int height, int fps, int bitrate, int gop, int32_t *status);
void dt_video_close(DTVideo *video);
int32_t dt_video_input(DTVideo *video, int64_t pts, int64_t duration);
int32_t dt_video_output(DTVideo *video, const void **data, uint32_t *size, int64_t *pts,
	const void **config, uint32_t *config_size);
int32_t dt_video_bitrate(DTVideo *video, int bits);
int32_t dt_video_keyframe(DTVideo *video);
*/
import "C"

import (
	"context"
	"fmt"
	"log"
	"runtime"
	"time"
	"unsafe"
)

// Media Foundation counts time in units of 100 ns.
const mfTick = 100

func hresult(what string, status C.int32_t) error {
	return fmt.Errorf("%s: HRESULT 0x%08x", what, uint32(status))
}

func (v *Video) capture(ctx context.Context) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	keyEvery := max(1, (v.fps+1)/2)
	kbps := v.kbps.Load()
	var status C.int32_t
	enc := C.dt_video_open(C.int(v.width), C.int(v.height), C.int(v.fps), C.int(kbps*1000), C.int(keyEvery), &status)
	if enc == nil {
		return hresult("start the H.264 encoder", status)
	}
	defer C.dt_video_close(enc)

	every := time.Second / time.Duration(v.fps)
	tick := time.NewTicker(every)
	defer tick.Stop()
	var origin time.Time
	var base int64 // the encoder's own time for the first picture
	started := false
	for n := 0; ; {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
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
		if n == 0 {
			origin = time.Now()
		}
		if v.wantKey.Swap(false) || n%keyEvery == 0 {
			C.dt_video_keyframe(enc)
		}
		n++
		if status := C.dt_video_input(enc, C.int64_t(time.Since(origin)/mfTick), C.int64_t(every/mfTick)); status < 0 {
			return hresult("read the screen", status)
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
				return hresult("encode the screen", status)
			}
			if !started {
				base, started = int64(pts), true
			}
			v.deliver(ctx, unsafe.Slice((*byte)(data), int(size)), unsafe.Slice((*byte)(header), int(headerSize)),
				origin.Add(time.Duration(int64(pts)-base)*mfTick))
		}
	}
}
