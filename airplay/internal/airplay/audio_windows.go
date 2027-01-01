package airplay

/*
#cgo LDFLAGS: -lole32 -luuid -lavrt
#include <stdint.h>
typedef struct DTLoopback DTLoopback;
DTLoopback *dt_loopback_open(int32_t *status, const char **stage, uint32_t *scheduler_error);
int32_t dt_loopback_pull(DTLoopback *capture, const void **bytes, int *size,
    int64_t *age, int *timestamp_valid, int *discontinuity);
void dt_loopback_close(DTLoopback *capture);
int dt_loopback_moved(DTLoopback *capture);
typedef struct DTPlayback DTPlayback;
DTPlayback *dt_playback_open(int32_t *status, const char **stage, int *rate, int *size);
int32_t dt_playback_wait(DTPlayback *p, float **to, int *frames);
int32_t dt_playback_done(DTPlayback *p, int frames);
int dt_playback_moved(DTPlayback *p);
void dt_playback_close(DTPlayback *p);
*/
import "C"

import (
	"context"
	"errors"
	"log"
	"net"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows can move the sound to other speakers at any time.
const (
	movedEvery  = time.Second
	soundReturn = 300 * time.Millisecond
)

var errMoved = errors.New("the sound moved to another device")

// capture reads what the PC is playing and calls started once that works. It
// follows the sound when headphones are plugged in, for example.
func (a *AudioCapture) capture(ctx context.Context, started func()) error {
	ready, last := false, ""
	for {
		err := a.captureFrom(ctx, func() {
			if !ready {
				ready = true
				started()
			}
		})
		if !ready || ctx.Err() != nil {
			return err
		}
		if !errors.Is(err, errMoved) {
			if err.Error() != last { // it can take a while, so say it once
				last = err.Error()
				log.Print("sound: ", err)
			}
			sleep(ctx, soundReturn)
		}
	}
}

// captureFrom reads from the device that's the default now.
func (a *AudioCapture) captureFrom(ctx context.Context, started func()) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var status C.int32_t
	var stage *C.char
	var priority C.uint32_t
	loopback := C.dt_loopback_open(&status, &stage, &priority)
	if loopback == nil {
		return hresult(C.GoString(stage), status)
	}
	defer C.dt_loopback_close(loopback)
	if priority != 0 {
		log.Printf("sound capture runs at normal priority (Windows error %d)", uint32(priority))
	}
	started()

	const quiet = 40 * time.Millisecond
	const silence = 10 * time.Millisecond
	var next time.Time
	last := time.Now()
	look := last.Add(movedEvery)
	for first := true; ctx.Err() == nil; {
		var data unsafe.Pointer
		var size C.int
		var age C.int64_t
		var timed, broken C.int
		if status := C.dt_loopback_pull(loopback, &data, &size, &age, &timed, &broken); status < 0 {
			return hresult("read the PC's sound", status)
		}
		now := time.Now()
		if now.After(look) {
			if C.dt_loopback_moved(loopback) != 0 {
				return errMoved
			}
			look = now.Add(movedEvery)
		}
		block := pcmBlock{at: next, broken: broken != 0 || first}
		if size > 0 {
			block.samples = C.GoBytes(data, size)
			if timed != 0 {
				block.at = now.Add(-time.Duration(age) * mfTick)
			} else if next.IsZero() || block.broken {
				block.at = now.Add(-samplesDuration(len(block.samples) / sampleBytes))
			}
			last = now
		} else {
			// Windows can stop sending sound when nothing plays. Send silence so
			// the TV's clock keeps running.
			if now.Sub(last) < quiet {
				continue
			}
			if next.IsZero() || now.Sub(next) > quiet {
				block.at = now.Add(-silence)
			}
			if now.Before(block.at.Add(silence)) {
				continue
			}
			block.samples = make([]byte, sampleRate/100*sampleBytes)
		}
		next = block.at.Add(samplesDuration(len(block.samples) / sampleBytes))
		a.push(block)
		first = false
	}
	return nil
}

// run plays what waits until the speaker is closed.
func (s *Speaker) run() {
	last := ""
	for {
		err := s.playOn()
		select {
		case <-s.stop:
			return
		default:
		}
		if errors.Is(err, errMoved) {
			continue
		}
		if err.Error() != last { // without speakers, this would be said again and again
			last = err.Error()
			log.Print("speaker: ", err)
		}
		select {
		case <-s.stop:
			return
		case <-time.After(soundReturn):
		}
	}
}

// playOn plays on the device that's the default now.
func (s *Speaker) playOn() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var status C.int32_t
	var stage *C.char
	var rate, size C.int
	out := C.dt_playback_open(&status, &stage, &rate, &size)
	if out == nil {
		return hresult(C.GoString(stage), status)
	}
	defer C.dt_playback_close(out)
	log.Printf("speaker at %d Hz, with room for %d ms", rate, size*1000/rate)
	for look := time.Now().Add(movedEvery); ; {
		select {
		case <-s.stop:
			return nil
		default:
		}
		var to *C.float
		var frames C.int
		if status := C.dt_playback_wait(out, &to, &frames); status < 0 {
			return hresult("play the phone's sound", status)
		}
		if frames > 0 {
			s.fill(unsafe.Slice((*float32)(unsafe.Pointer(to)), 2*int(frames)), int(rate))
			if status := C.dt_playback_done(out, frames); status < 0 {
				return hresult("play the phone's sound", status)
			}
		}
		if now := time.Now(); now.After(look) {
			if C.dt_playback_moved(out) != 0 {
				return errMoved
			}
			look = now.Add(movedEvery)
		}
	}
}

// onWiFi reports if ip belongs to one of this PC's Wi-Fi cards.
func onWiFi(ip net.IP) bool {
	size := uint32(16 << 10)
	for range 3 {
		buf := make([]byte, size)
		first := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC,
			windows.GAA_FLAG_SKIP_ANYCAST|windows.GAA_FLAG_SKIP_MULTICAST|windows.GAA_FLAG_SKIP_DNS_SERVER, 0, first, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err != nil {
			return false
		}
		for a := first; a != nil; a = a.Next {
			for u := a.FirstUnicastAddress; u != nil; u = u.Next {
				if u.Address.IP().Equal(ip) {
					return a.IfType == windows.IF_TYPE_IEEE80211
				}
			}
		}
		return false
	}
	return false
}
