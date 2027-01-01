package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"ferry/airplay"
)

// An iPhone finds this PC under Screen Mirroring, and its screen appears in a
// window. The page in that window (web/screen.html) decodes the picture.

const screenPort = "47802" // where phones connect, if it's free

// phoneScreen is the screen of one phone while it's shown.
type phoneScreen struct {
	name   string
	hangUp func()
	parts  chan airplay.ScreenPart
	over   chan struct{}
	taken  bool // by the window
	sound  airplay.Speaker
}

type phoneControl struct {
	turn    sync.Mutex
	stop    context.CancelFunc
	stopped chan struct{}
	now     *phoneScreen // while a screen is shown; a.mu protects it
}

func pcName() string {
	n, err := os.Hostname()
	if err != nil || n == "" {
		return "Ferry"
	}
	return n
}

// phoneKey stays the same, so that phones know this PC again.
func (a *App) phoneKey() ed25519.PrivateKey {
	seed := sha256.Sum256([]byte("screen " + a.config().PCKey))
	return ed25519.NewKeyFromSeed(seed[:])
}

// receiveScreens starts or stops being in the phones' list.
func (a *App) receiveScreens(on bool) {
	a.phone.turn.Lock()
	defer a.phone.turn.Unlock()
	if a.phone.stop != nil {
		a.phone.stop()
		<-a.phone.stopped
		a.phone.stop = nil
	}
	if !on {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.phone.stop, a.phone.stopped = cancel, make(chan struct{})
	go func(stopped chan struct{}) {
		defer close(stopped)
		last := ""
		for ctx.Err() == nil {
			if err := a.serveScreens(ctx); err != nil && ctx.Err() == nil && err.Error() != last {
				last = err.Error()
				log.Print("iPhone screens: ", err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
		}
	}(a.phone.stopped)
}

var errMoved = errors.New("the network changed")

// serveScreens works until ctx ends or this PC has other addresses.
func (a *App) serveScreens(ctx context.Context) error {
	here := addresses()
	if len(here) == 0 {
		return errors.New("this PC isn't on a network")
	}
	l, err := net.Listen("tcp", ":"+screenPort)
	if err != nil {
		if l, err = net.Listen("tcp", ":0"); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		for ctx.Err() == nil {
			time.Sleep(5 * time.Second)
			a.mu.Lock()
			busy := a.phone.now != nil
			a.mu.Unlock()
			if !busy && !slices.Equal(addresses(), here) {
				cancel(errMoved)
			}
		}
	}()
	r := &airplay.Receiver{Name: pcName(), Key: a.phoneKey(), Begin: a.screenBegins, Picture: a.screenPicture, Sound: a.screenSound, End: a.screenEnds}
	err = r.Serve(ctx, l, true)
	if errors.Is(context.Cause(ctx), errMoved) {
		return nil
	}
	return err
}

func (a *App) screenNow() *phoneScreen {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.phone.now
}

func (a *App) setScreen(s *phoneScreen) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.phone.now = s
	a.changedLocked()
}

func (a *App) screenBegins(phone string, hangUp func()) {
	s := &phoneScreen{name: phone, hangUp: hangUp, parts: make(chan airplay.ScreenPart, 600), over: make(chan struct{})}
	a.setScreen(s)
	go openScreen(pcURL("/screen?k="+a.config().PCKey), phone)
	time.AfterFunc(30*time.Second, func() {
		a.mu.Lock()
		lonely := a.phone.now == s && !s.taken
		a.mu.Unlock()
		if lonely {
			log.Print("the window for the phone didn't open")
			hangUp()
		}
	})
}

func (a *App) screenPicture(p airplay.ScreenPart) error {
	s := a.screenNow()
	if s == nil {
		return errors.New("no window")
	}
	if p.Settings {
		shapeScreen(p.Width, p.Height)
	}
	select {
	case s.parts <- p:
		return nil
	case <-s.over:
		return errors.New("it's over")
	}
}

func (a *App) screenSound(samples []int16) {
	if s := a.screenNow(); s != nil {
		s.sound.Play(samples)
	}
}

func (a *App) screenEnds() {
	s := a.screenNow()
	if s == nil {
		return
	}
	a.setScreen(nil)
	close(s.over)
	s.sound.Close()
	closeScreen()
}

func (a *App) stopScreen() {
	if s := a.screenNow(); s != nil {
		s.hangUp()
	}
}

// screenData streams the picture to the window. Each part has a byte that is 1
// for settings, its size in four bytes, and for settings also the width and
// height in two bytes each.
func (a *App) screenData(w http.ResponseWriter, r *http.Request) error {
	a.mu.Lock()
	s := a.phone.now
	if s == nil || s.taken {
		a.mu.Unlock()
		return problem{404, "No phone is showing its screen."}
	}
	s.taken = true
	a.mu.Unlock()
	defer s.hangUp() // closing the window ends it
	out := http.NewResponseController(w)
	w.Header().Set("Content-Type", "application/octet-stream")
	for {
		select {
		case <-r.Context().Done():
			return nil
		case <-s.over:
			return nil
		case p := <-s.parts:
			head := make([]byte, 5, 9)
			if p.Settings {
				shapeScreen(p.Width, p.Height) // the window may be newer than the picture
				head[0] = 1
				head = binary.BigEndian.AppendUint16(head, uint16(p.Width))
				head = binary.BigEndian.AppendUint16(head, uint16(p.Height))
			}
			binary.BigEndian.PutUint32(head[1:], uint32(len(head)-5+len(p.Data)))
			w.Write(head)
			if _, err := w.Write(p.Data); err != nil {
				return nil
			}
			if err := out.Flush(); err != nil {
				return nil
			}
		}
	}
}
