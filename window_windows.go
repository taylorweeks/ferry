package main

/*
#cgo LDFLAGS: -ldwmapi
#include <stddef.h>
#include <stdint.h>
long ferry_window(const wchar_t *loader, const wchar_t *data, const wchar_t *url, const wchar_t *title, int width,
	int height, int black, void **opened);
void ferry_shape(void *wnd, int width, int height);
void ferry_close(void *wnd);
void ferry_number(const wchar_t *number, int left, int top, int height);
void ferry_front(void *wnd);
*/
import "C"

import (
	"bytes"
	_ "embed"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"unsafe"

	"ferry/screens"
)

// Microsoft's own file for finding WebView2 on this PC.
//
//go:embed build/WebView2Loader.dll
var webviewLoader []byte

// ownWindow is a window of Ferry's own.
type ownWindow struct {
	mu   sync.Mutex
	open bool           // or opening
	wnd  unsafe.Pointer // set by C while it's on the screen
}

var mainWindow, screenWindow ownWindow

func (w *ownWindow) handle() unsafe.Pointer { return atomic.LoadPointer(&w.wnd) }

func windowOpen() bool { return mainWindow.handle() != nil }

// windowDir is where the window keeps its own things, like its cache.
func windowDir() string {
	d, err := os.UserCacheDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "Ferry")
}

// openWindow shows Ferry's window, or brings it to the front.
func openWindow(url string) error {
	mainWindow.show(url, "Ferry", 1080, 860, 0)
	return nil
}

// openScreen shows the window with a phone's screen.
func openScreen(url, phone string) { screenWindow.show(url, phone, 420, 880, 1) }

func closeScreen() {
	if wnd := screenWindow.handle(); wnd != nil {
		C.ferry_close(wnd)
	}
}

// shapeScreen makes that window fit the phone.
func shapeScreen(width, height int) {
	if wnd := screenWindow.handle(); wnd != nil {
		C.ferry_shape(wnd, C.int(width), C.int(height))
	}
}

func (w *ownWindow) show(url, title string, width, height, black int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.open {
		if wnd := w.handle(); wnd != nil {
			C.ferry_front(wnd)
		}
		return
	}
	w.open = true
	go func() {
		runtime.LockOSThread() // for good: the window belongs to this thread
		err := w.run(url, title, width, height, black)
		w.mu.Lock()
		w.open = false
		w.mu.Unlock()
		if err != nil {
			log.Print("window: ", err)
			if err := borrowWindow(url, width, height); err != nil {
				log.Print(err)
			}
		}
	}()
}

func (w *ownWindow) run(url, title string, width, height, black int) error {
	loader := filepath.Join(windowDir(), "WebView2Loader.dll")
	if b, _ := os.ReadFile(loader); !bytes.Equal(b, webviewLoader) {
		if err := os.MkdirAll(windowDir(), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(loader, webviewLoader, 0o600); err != nil {
			return err
		}
	}
	text := func(s string) *C.wchar_t { return (*C.wchar_t)(unsafe.Pointer(u16(s))) }
	if hr := C.ferry_window(text(loader), text(windowDir()), text(url), text(title), C.int(width), C.int(height), C.int(black), &w.wnd); hr < 0 {
		return fmt.Errorf("Windows returned error %08x", uint32(hr))
	}
	return nil
}

// identify shows each screen's number on it for a moment.
func identify(list []screens.Screen) {
	for i, d := range list {
		go func() {
			runtime.LockOSThread() // for good: the window belongs to this thread
			C.ferry_number((*C.wchar_t)(unsafe.Pointer(u16(strconv.Itoa(i+1)))), C.int(d.X), C.int(d.Y), C.int(d.H))
		}()
	}
}

// borrowWindow uses Edge or the usual browser on a PC without WebView2.
func borrowWindow(url string, width, height int) error {
	for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles", "LOCALAPPDATA"} {
		p := filepath.Join(os.Getenv(env), "Microsoft", "Edge", "Application", "msedge.exe")
		if _, err := os.Stat(p); err == nil && exec.Command(p, "--app="+url, fmt.Sprintf("--window-size=%d,%d", width, height)).Start() == nil {
			return nil
		}
	}
	return openExternal(url)
}

// letFront lets the copy of Ferry that's open come to the front. Windows only
// takes that from the program that was just started.
func letFront() { user32.NewProc("AllowSetForegroundWindow").Call(^uintptr(0)) }
