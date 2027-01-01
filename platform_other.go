//go:build !windows

package main

// Stand-ins so the shared code can be tested away from Windows.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"ferry/screens"
)

var fake struct {
	sync.Mutex
	clip   string
	opened []string
}

func fatal(msg string) { fmt.Fprintln(os.Stderr, msg); os.Exit(1) }

func openExternal(t string) error {
	fake.Lock()
	defer fake.Unlock()
	fake.opened = append(fake.opened, t)
	return nil
}
func revealFile(p string) error { return openExternal("reveal:" + p) }
func openWindow(u string) error { fmt.Println(u); return nil }
func openScreen(string, string) {}
func closeScreen()              {}
func shapeScreen(int, int)      {}
func letFront()                 {}
func windowOpen() bool          { return false }
func downloadsDir() string      { h, _ := os.UserHomeDir(); return filepath.Join(h, "Downloads") }

func readClipboard() (string, error) {
	fake.Lock()
	defer fake.Unlock()
	return fake.clip, nil
}
func writeClipboard(s string) error {
	fake.Lock()
	defer fake.Unlock()
	fake.clip = s
	return nil
}

func setSystem(string, bool) error { return nil }
func pickFolder() (string, error)  { return "", nil }
func notify(string, string)        {}
func runTray(*App)                 { <-trayClosed }
func closeTray()                   { close(trayClosed) }
func uninstall()                   {}
func (a *App) settle(string)       {}
func moveIn(Config, []string) bool { return false }

var trayClosed = make(chan struct{})

func identify([]screens.Screen)    {}
func asAdministrator(string) error { return errors.New("this needs Windows") }

func keepAwake()    {}
func dontThrottle() {}
