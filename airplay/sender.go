// Package airplay shows this PC's screen on an Apple TV or another AirPlay TV.
//
// The protocol work in internal/airplay is from doubletake
// (https://github.com/omarroth/doubletake), licensed LGPL-3.0-or-later. This
// file is Ferry's replacement for doubletake's command line and follows its
// pairing rules. See LICENSE, COPYING.GPL and CHANGES.md in this folder.
package airplay

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	core "ferry/airplay/internal/airplay"
)

// TV is a screen found on the network.
type TV struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Model string `json:"model"`
	IP    string `json:"ip"`
	Port  int    `json:"port"`
}

// Browse calls found for every AirPlay screen until ctx ends. A TV can be
// reported again if its details change.
func Browse(ctx context.Context, found func(TV)) error {
	return core.BrowseAirPlayDevices(ctx, func(d core.AirPlayDevice) {
		found(TV{ID: d.DeviceID, Name: d.Name, Model: d.Model, IP: d.IP, Port: d.Port})
	})
}

type Options struct {
	TV     TV     `json:"tv"`
	Creds  string `json:"creds"` // where pairings are kept
	Sound  bool   `json:"sound"`
	Smooth bool   `json:"smooth"` // 60 pictures a second instead of 30, if the TV can
	Card   bool   `json:"card"`   // use the graphics card
	Screen string `json:"screen"` // what Pick gets first
	Again  bool   `json:"again"`  // pair again, because the TV was reset
}

// Reason is why a connection failed, for choosing what to tell the person.
type Reason string

func (r Reason) Error() string { return string(r) }

const (
	ErrUnreachable Reason = "unreachable"
	ErrCode        Reason = "code"
	ErrIdentity    Reason = "identity" // not the paired TV
	ErrSetup       Reason = "setup"
	ErrCapture     Reason = "capture"
	ErrLost        Reason = "lost"
	ErrScreen      Reason = "screen" // no screen of its own for the TV
)

// Ask gets a code from the person. kind is "pin" for a number the TV is
// showing now, or "password" for one set in the TV's settings.
type Ask func(kind string) (string, error)

// Pick finds a screen that the person chose. It returns Windows' name for it,
// or nothing for the main one.
type Pick func(screen string) (string, error)

// Person is how a connection and the person at this PC hear from each other.
type Person struct {
	Ask       Ask
	Pick      Pick
	Screens   <-chan string                // chosen later, for Pick
	Volumes   <-chan int                   // 0 to 100
	Connected func(name string)            // with the TV's own name; it may run again
	Started   func(sound bool, volume int) // the picture is on its way, and maybe sound
}

type sender struct {
	Person
	opt    Options
	client *core.AirPlayClient
	info   *core.ReceiverInfo
	store  *core.CredentialStore
	secret string
}

func fail(why Reason, err error) error { return fmt.Errorf("%w: %w", why, err) }

func (s *sender) connect(ctx context.Context) error {
	if s.client != nil {
		_ = s.client.Close()
	}
	s.client = core.NewAirPlayClient(s.opt.TV.IP, s.opt.TV.Port)
	s.client.SetPassword(s.secret)
	if err := s.client.Connect(ctx); err != nil {
		return fail(ErrUnreachable, err)
	}
	info, err := s.client.GetInfo()
	if err != nil {
		return fail(ErrUnreachable, err)
	}
	// Pairings are saved under this ID, so it can't change between connections.
	if s.info != nil && !strings.EqualFold(s.info.DeviceID, info.DeviceID) {
		return fail(ErrIdentity, fmt.Errorf("the TV changed its ID from %q to %q", s.info.DeviceID, info.DeviceID))
	}
	s.info = info
	return nil
}

func (s *sender) password() error {
	if s.secret != "" {
		return nil
	}
	p, err := s.Ask("password")
	if err != nil {
		return err
	}
	s.secret = p
	s.client.SetPassword(p)
	return nil
}

func (s *sender) pin() (string, error) {
	if err := s.client.StartPINDisplay(); err != nil {
		log.Print("show code: ", err)
	}
	return s.Ask("pin")
}

func (s *sender) save() {
	if err := s.store.SavePairing(s.client); err != nil {
		log.Print("save pairing: ", err)
	}
}

// pairWithCode is the only way to pair again with a TV this PC already knew:
// just the real TV can show its code on its own screen.
func (s *sender) pairWithCode(ctx context.Context) error {
	var code string
	var err error
	if s.info.RequiredPairingCredential() == core.PairingCredentialPassword {
		if err = s.password(); err == nil {
			code = s.secret
		}
	} else {
		code, err = s.pin()
	}
	if err != nil {
		return err
	}
	if err := s.client.PairWithCode(ctx, code); err != nil {
		return fail(ErrCode, err)
	}
	s.save()
	return nil
}

func (s *sender) pairNew(ctx context.Context) error {
	if s.info.RequiredPairingCredential() != core.PairingCredentialNone {
		return s.pairWithCode(ctx)
	}
	err := s.client.Pair(ctx)
	if err == nil {
		return nil
	}
	if s.info.RequiresPassword() || ctx.Err() != nil {
		return fail(ErrSetup, fmt.Errorf("pairing: %w", err))
	}
	log.Print("pairing without a code failed, asking for one: ", err)
	if err := s.connect(ctx); err != nil {
		return err
	}
	return s.pairWithCode(ctx)
}

func (s *sender) pair(ctx context.Context) error {
	saved, err := s.store.LookupReceiver(s.opt.TV.ID, s.info.DeviceID)
	if err != nil {
		return fail(ErrIdentity, err)
	}
	if !saved.HasPairingCredentials() {
		return s.pairNew(ctx)
	}
	if s.opt.Again {
		if saved.UsesRawPairing() {
			return s.pairNew(ctx)
		}
		return s.pairWithCode(ctx)
	}
	var verifyErr error
	step := core.AfterSavedPairing(saved, func() error {
		if verifyErr = s.client.RestorePairingCredentials(saved); verifyErr == nil {
			verifyErr = s.client.PairVerify(ctx)
		}
		return verifyErr
	})
	if step == core.SavedPairingVerified {
		return nil
	}
	if step == core.SavedPairingRefuse {
		return fail(ErrIdentity, verifyErr)
	}
	if verifyErr != nil {
		log.Print("saved pairing no longer works: ", verifyErr)
		if err := s.connect(ctx); err != nil {
			return err
		}
	}
	if step == core.SavedPairingPairAsNew {
		return s.pairNew(ctx)
	}
	return s.pairWithCode(ctx)
}

// Send shows the screen on a TV until ctx ends or the connection fails.
func Send(ctx context.Context, opt Options, p Person) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	store, err := core.NewCredentialStore(opt.Creds)
	if err != nil {
		return fail(ErrSetup, fmt.Errorf("read saved pairings: %w", err))
	}
	s := &sender{Person: p, opt: opt, store: store}
	defer func() {
		if s.client != nil {
			_ = s.client.Close()
		}
	}()
	if err := s.connect(ctx); err != nil {
		return err
	}
	log.Printf("connected to %s (%s)", s.info.Name, s.info.Model)
	s.Connected(s.info.Name)
	if s.info.RequiresPassword() {
		if err := s.password(); err != nil {
			return err
		}
	}
	if err := s.pair(ctx); err != nil {
		return err
	}
	if s.client.FpEkey == nil {
		if err := s.client.FairPlaySetup(ctx); err != nil && !errors.Is(err, core.ErrFairPlayUnsupported) {
			return fail(ErrSetup, fmt.Errorf("handshake: %w", err))
		}
	}
	return s.stream(ctx, cancel)
}

func (s *sender) stream(ctx context.Context, cancel context.CancelFunc) error {
	var video *core.Video
	defer func() {
		if video != nil {
			video.Stop()
		}
	}()
	setup := func() (*core.MirrorSession, error) {
		return s.client.SetupMirror(ctx, s.opt.Sound, func(w, h, fps int) (err error) {
			if video != nil { // setup was retried
				return nil
			}
			if !s.opt.Smooth {
				fps = 30
			}
			screen, err := s.Pick(s.opt.Screen)
			if err != nil {
				return fail(ErrScreen, err)
			}
			if video, err = core.StartVideo(ctx, screen, w, h, fps, s.opt.Card); err != nil {
				return fail(ErrCapture, err)
			}
			return nil
		})
	}
	session, err := setup()
	if errors.Is(err, core.ErrCredentialsRequired) {
		// Some older TVs only mention their password now.
		s.secret = ""
		if err := s.password(); err != nil {
			return err
		}
		session, err = setup()
	}
	if err != nil {
		if errors.Is(err, ErrCapture) || errors.Is(err, ErrScreen) {
			return err
		}
		return fail(ErrSetup, err)
	}
	defer session.Close()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case screen := <-s.Screens:
				if name, err := s.Pick(screen); err != nil {
					log.Print("change the screen: ", err)
				} else {
					video.Show(name)
				}
			case volume := <-s.Volumes:
				session.SetVolume(volume)
			}
		}
	}()

	sound := false
	if session.HasAudio() {
		if audio, err := core.StartAudio(ctx); err != nil {
			log.Print("sound: ", err)
		} else {
			sound = true
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				if err := session.StreamAudio(ctx, audio); err != nil && ctx.Err() == nil {
					log.Print("sound stopped: ", err)
				}
			}()
			defer func() { cancel(); audio.Stop(); <-ended }()
		}
	}
	s.Started(sound, session.Volume())
	err = session.StreamVideo(ctx, video)
	if ctx.Err() != nil {
		return nil
	}
	return fail(ErrLost, err)
}
