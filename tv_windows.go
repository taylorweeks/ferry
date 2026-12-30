package main

import (
	"context"
	"errors"
	"runtime"

	"ferry/airplay"
)

func browseTVs(ctx context.Context, found func(TV)) error {
	return airplay.Browse(ctx, func(t airplay.TV) { found(TV(t)) })
}

var pThreadState = kernel32.NewProc("SetThreadExecutionState")

// keepAwake stops the PC and its screen from sleeping while this copy runs.
func keepAwake() {
	go func() {
		runtime.LockOSThread() // the setting belongs to this thread
		pThreadState.Call(0x80000000 | 1 | 2)
		select {}
	}()
}

func sendToTV(ctx context.Context, o tvOptions, ask func(string) (string, error), name func(string), on func(bool)) (string, error) {
	err := airplay.Send(ctx, airplay.Options{TV: airplay.TV(o.TV), Creds: o.Creds, Sound: o.Sound, Smooth: o.Smooth, Again: o.Again},
		ask, name, func(sound bool) { keepAwake(); on(sound) })
	for _, k := range []struct {
		err  error
		kind string
	}{{airplay.ErrIdentity, "identity"}, {airplay.ErrCode, "code"}, {airplay.ErrUnreachable, "unreachable"}, {airplay.ErrCapture, "capture"}, {airplay.ErrLost, "lost"}} {
		if errors.Is(err, k.err) {
			return k.kind, err
		}
	}
	return "setup", err
}
