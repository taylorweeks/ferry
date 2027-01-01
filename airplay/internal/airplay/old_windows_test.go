package airplay

import (
	"log"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// speaker plays the sound of a phone's screen. Windows takes it in small
// pieces, of which a few are always waiting so that it doesn't stutter.
type speaker struct {
	mu      sync.Mutex
	closed  bool
	out     uintptr
	pieces  [speakerPieces]speakerPiece
	next    int
	playing bool
	broken  bool
}

const (
	speakerPieces = 16
	speakerAhead  = 6 // pieces of 11 ms that wait before it starts
	speakerMost   = 12
)

type waveHeader struct {
	data          *int16
	length, given uint32
	user          uintptr
	flags, loops  uint32
	next          uintptr
	reserved      uintptr
}

type speakerPiece struct {
	head    waveHeader
	samples [960]int16
	used    bool
}

var (
	winmm         = windows.NewLazySystemDLL("winmm.dll")
	pWaveOpen     = winmm.NewProc("waveOutOpen")
	pWavePrepare  = winmm.NewProc("waveOutPrepareHeader")
	pWaveWrite    = winmm.NewProc("waveOutWrite")
	pWavePause    = winmm.NewProc("waveOutPause")
	pWaveRestart  = winmm.NewProc("waveOutRestart")
	pWaveReset    = winmm.NewProc("waveOutReset")
	pWaveUnready  = winmm.NewProc("waveOutUnprepareHeader")
	pWaveClose    = winmm.NewProc("waveOutClose")
	waveHeaderLen = unsafe.Sizeof(waveHeader{})
)

func (s *speaker) open() bool {
	if s.out != 0 || s.broken {
		return !s.broken
	}
	format := struct {
		tag, channels    uint16
		rate, bytes      uint32
		align, bits, etc uint16
	}{1, 2, 44100, 44100 * 4, 4, 16, 0}
	if r, _, _ := pWaveOpen.Call(uintptr(unsafe.Pointer(&s.out)), 0xffffffff, uintptr(unsafe.Pointer(&format)), 0, 0, 0); r != 0 {
		log.Print("speaker: Windows returned error ", r)
		s.broken = true
		return false
	}
	for i := range s.pieces {
		p := &s.pieces[i]
		p.head = waveHeader{data: &p.samples[0], length: uint32(len(p.samples) * 2)}
		pWavePrepare.Call(s.out, uintptr(unsafe.Pointer(&p.head)), waveHeaderLen)
	}
	pWavePause.Call(s.out)
	return true
}

// waiting counts the pieces that Windows hasn't finished with.
func (s *speaker) waiting() (n int) {
	for i := range s.pieces {
		if p := &s.pieces[i]; p.used && p.head.flags&1 == 0 { // not done
			n++
		}
	}
	return n
}

func (s *speaker) play(samples []int16) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || len(samples) != 960 || !s.open() {
		return
	}
	n := s.waiting()
	if s.playing && n == 0 { // it ran dry, so gather a few again
		pWavePause.Call(s.out)
		s.playing = false
	}
	if n >= speakerMost {
		return // the phone's clock is a little faster than this PC's
	}
	p := &s.pieces[s.next]
	s.next = (s.next + 1) % speakerPieces
	copy(p.samples[:], samples)
	p.used = true
	p.head.flags &^= 1
	pWaveWrite.Call(s.out, uintptr(unsafe.Pointer(&p.head)), waveHeaderLen)
	if !s.playing && n+1 >= speakerAhead {
		pWaveRestart.Call(s.out)
		s.playing = true
	}
}

func (s *speaker) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.out == 0 {
		return
	}
	pWaveReset.Call(s.out)
	for i := range s.pieces {
		pWaveUnready.Call(s.out, uintptr(unsafe.Pointer(&s.pieces[i].head)), waveHeaderLen)
	}
	pWaveClose.Call(s.out)
	s.out = 0
}
