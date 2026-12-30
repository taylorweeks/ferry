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
	"time"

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
		if d.IP != "" && !d.UsesAudioOnly() {
			found(TV{ID: d.DeviceID, Name: d.Name, Model: d.Model, IP: d.IP, Port: d.Port})
		}
	})
}

type Options struct {
	TV     TV     `json:"tv"`
	Creds  string `json:"creds"` // where pairings are kept
	Sound  bool   `json:"sound"`
	Smooth bool   `json:"smooth"` // 60 pictures a second instead of 30
	Again  bool   `json:"again"`  // pair again, because the TV was reset
	Debug  bool   `json:"debug"`
}

// Reasons a connection can fail, for choosing what to tell the person.
var (
	ErrUnreachable = errors.New("unreachable")
	ErrCode        = errors.New("code rejected")
	ErrIdentity    = errors.New("not the paired TV")
	ErrSetup       = errors.New("setup failed")
	ErrCapture     = errors.New("capture failed")
	ErrLost        = errors.New("connection lost")
)

// Ask gets a code from the person. kind is "pin" for a number the TV is
// showing now, or "password" for one set in the TV's settings.
type Ask func(kind string) (string, error)

type sender struct {
	opt    Options
	ask    Ask
	client *core.AirPlayClient
	info   *core.ReceiverInfo
	store  *core.CredentialStore
	secret string
}

func fail(kind error, format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{kind}, args...)...)
}

func (s *sender) connect(ctx context.Context) error {
	if s.client != nil {
		_ = s.client.Close()
	}
	s.client = core.NewAirPlayClient(s.opt.TV.IP, s.opt.TV.Port)
	s.client.SetPassword(s.secret)
	if err := s.client.Connect(ctx); err != nil {
		return fail(ErrUnreachable, "%w", err)
	}
	info, err := s.client.GetInfo()
	if err != nil {
		return fail(ErrUnreachable, "%w", err)
	}
	// Pairings are saved under this ID, so it can't change between connections.
	if s.info != nil && !strings.EqualFold(s.info.DeviceID, info.DeviceID) {
		return fail(ErrIdentity, "the TV changed its ID from %q to %q", s.info.DeviceID, info.DeviceID)
	}
	s.info = info
	return nil
}

func (s *sender) password() error {
	if s.secret != "" {
		return nil
	}
	p, err := s.ask("password")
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
	return s.ask("pin")
}

func (s *sender) save() {
	// Only a pairing that proved who the TV is can be checked next time.
	who := s.client.ReceiverIdentity()
	if s.client.PairKeys == nil || who == nil {
		return
	}
	k := s.client.PairKeys
	if err := s.store.SavePairing(s.info.DeviceID, s.client.PairingID, k.Ed25519Public, k.Ed25519Private, s.client.PairingProtocol(), who); err != nil {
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
		return fail(ErrCode, "%w", err)
	}
	s.save()
	return nil
}

func (s *sender) pairNew(ctx context.Context) error {
	if s.info.RequiredPairingCredential() != core.PairingCredentialNone {
		return s.pairWithCode(ctx)
	}
	err := s.client.Pair(ctx, "")
	if err == nil {
		return nil
	}
	if s.info.RequiresPassword() || ctx.Err() != nil {
		return fail(ErrSetup, "pairing: %w", err)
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
		return fail(ErrIdentity, "%w", err)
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
		return fail(ErrIdentity, "%w", verifyErr)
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
// connected runs with the TV's own name, and may run again.
// started runs once the picture is on its way; sound says if audio is too.
func Send(ctx context.Context, opt Options, ask Ask, connected func(name string), started func(sound bool)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	core.SetDebugMode(opt.Debug)
	store, err := core.NewCredentialStore(opt.Creds)
	if err != nil {
		return fail(ErrSetup, "read saved pairings: %w", err)
	}
	s := &sender{opt: opt, ask: ask, store: store}
	defer func() {
		if s.client != nil {
			_ = s.client.Close()
		}
	}()
	if err := s.connect(ctx); err != nil {
		return err
	}
	log.Printf("connected to %s (%s)", s.info.Name, s.info.Model)
	connected(s.info.Name)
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
			return fail(ErrSetup, "handshake: %w", err)
		}
	}
	return s.stream(ctx, cancel, started)
}

func (s *sender) stream(ctx context.Context, cancel context.CancelFunc, started func(bool)) error {
	fps := 30
	if s.opt.Smooth {
		fps = 60
	}
	// 1080p keeps the built-in encoder comfortable on ordinary PCs.
	prep, err := core.PrepareCapture(ctx, core.CaptureConfig{FPS: fps, HWAccel: "auto", VideoCodec: core.VideoCodecH264, ShowCursor: true})
	if err != nil {
		return fail(ErrCapture, "%w", err)
	}
	defer prep.Close()
	cfg := core.StreamConfig{FPS: fps, TargetWidth: 1920, TargetHeight: 1080, VideoCodec: core.VideoCodecH264, NoAudio: !s.opt.Sound}

	var capture *core.ScreenCapture
	var broadcast *core.BroadcastCapture
	done := make(chan error, 1)
	defer func() {
		if capture != nil {
			capture.Stop()
			<-done
		}
	}()
	start := func(w, h int, codec core.VideoCodec) (core.VideoPreparationResult, error) {
		if capture != nil { // setup was retried
			return core.VideoPreparationResult{}, nil
		}
		c, err := prep.StartWithCodec(w, h, codec)
		if err != nil {
			return core.VideoPreparationResult{}, fail(ErrCapture, "%w", err)
		}
		capture, broadcast = c, core.NewBroadcastCaptureWithFrameRate(c, fps)
		go func() { done <- broadcast.Run() }()
		return core.VideoPreparationResult{}, nil
	}
	setup := func() (*core.MirrorSession, error) {
		return s.client.SetupMirrorWithCalibratedVideoPreparation(ctx, cfg, start)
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
	if errors.Is(err, core.ErrAACELDUnavailable) && !cfg.NoAudio {
		log.Print("this TV only takes a sound format Ferry doesn't have; sending the picture alone")
		cfg.NoAudio = true
		session, err = setup()
	}
	if err != nil {
		if errors.Is(err, ErrCapture) {
			return err
		}
		return fail(ErrSetup, "%w", err)
	}
	if capture == nil {
		_ = session.Close()
		return fail(ErrSetup, "the TV never asked for a picture")
	}
	defer session.Close()

	sound := false
	if !cfg.NoAudio && session.HasAudio() {
		audio, err := core.StartAudioCaptureWithSource(ctx, false, session.AudioCodec(), core.DefaultAudioSource)
		if err != nil {
			log.Print("sound: ", err)
		} else {
			sound = true
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				if err := session.StreamAudio(ctx, audio, session.AudioStream()); err != nil && ctx.Err() == nil {
					log.Print("sound stopped: ", err)
				}
			}()
			defer func() { cancel(); audio.Stop(); <-ended }()
		}
	}
	sink, err := broadcast.AddBackpressuredSink()
	if err != nil {
		return fail(ErrCapture, "%w", err)
	}
	defer sink.Close()
	stop := context.AfterFunc(ctx, func() { capture.Stop(); session.Close() })
	defer stop()
	started(sound)
	err = session.StreamFrames(ctx, sink.AsCapture(), 0*time.Second)
	if ctx.Err() != nil {
		return nil
	}
	return fail(ErrLost, "%w", errors.Join(err, errors.New("the picture stopped")))
}
