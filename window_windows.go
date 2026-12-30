package main

/*
#include <stddef.h>
#include <stdint.h>
long ferry_window(const wchar_t *loader, const wchar_t *data, const wchar_t *url, void **opened);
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
	"sync"
	"sync/atomic"
	"unsafe"
)

// Microsoft's own file for finding WebView2 on this PC.
//
//go:embed build/WebView2Loader.dll
var webviewLoader []byte

var window struct {
	sync.Mutex
	open bool           // or opening
	wnd  unsafe.Pointer // set by C while it's on the screen
}

func windowOpen() bool { return atomic.LoadPointer(&window.wnd) != nil }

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
	window.Lock()
	defer window.Unlock()
	if window.open {
		if wnd := atomic.LoadPointer(&window.wnd); wnd != nil {
			C.ferry_front(wnd)
		}
		return nil
	}
	window.open = true
	go func() {
		runtime.LockOSThread() // for good: the window belongs to this thread
		err := showOwnWindow(url)
		window.Lock()
		window.open = false
		window.Unlock()
		if err != nil {
			log.Print("window: ", err)
			if err := borrowWindow(url); err != nil {
				log.Print(err)
			}
		}
	}()
	return nil
}

func showOwnWindow(url string) error {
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
	if hr := C.ferry_window(text(loader), text(windowDir()), text(url), &window.wnd); hr < 0 {
		return fmt.Errorf("Windows returned error %08x", uint32(hr))
	}
	return nil
}

// borrowWindow uses Edge or the usual browser on a PC without WebView2.
func borrowWindow(url string) error {
	for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles", "LOCALAPPDATA"} {
		p := filepath.Join(os.Getenv(env), "Microsoft", "Edge", "Application", "msedge.exe")
		if _, err := os.Stat(p); err == nil && exec.Command(p, "--app="+url, "--window-size=1080,860").Start() == nil {
			return nil
		}
	}
	return openExternal(url)
}

// letFront lets the copy of Ferry that's open come to the front. Windows only
// takes that from the program that was just started.
func letFront() { user32.NewProc("AllowSetForegroundWindow").Call(^uintptr(0)) }
