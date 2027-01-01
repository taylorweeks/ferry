//go:build !windows

package airplay

import (
	"context"
	"errors"
	"net"
	"syscall"
)

var errWindowsOnly = errors.New("screen capture needs Windows")

func (v *Video) capture(context.Context) error { return errWindowsOnly }

func (a *AudioCapture) capture(context.Context, func()) error { return errWindowsOnly }

func onWiFi(net.IP) bool { return false }

func prefer(syscall.Conn, *net.UDPAddr) {}

func (s *Speaker) run() { <-s.stop }
