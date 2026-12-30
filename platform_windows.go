package main

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	advapi32 = syscall.NewLazyDLL("advapi32.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")

	pMessageBox       = user32.NewProc("MessageBoxW")
	pOpenClipboard    = user32.NewProc("OpenClipboard")
	pCloseClipboard   = user32.NewProc("CloseClipboard")
	pEmptyClipboard   = user32.NewProc("EmptyClipboard")
	pGetClipboardData = user32.NewProc("GetClipboardData")
	pSetClipboardData = user32.NewProc("SetClipboardData")
	pRegisterClass    = user32.NewProc("RegisterClassExW")
	pCreateWindow     = user32.NewProc("CreateWindowExW")
	pDestroyWindow    = user32.NewProc("DestroyWindow")
	pDefWindowProc    = user32.NewProc("DefWindowProcW")
	pGetMessage       = user32.NewProc("GetMessageW")
	pTranslateMessage = user32.NewProc("TranslateMessage")
	pDispatchMessage  = user32.NewProc("DispatchMessageW")
	pPostQuit         = user32.NewProc("PostQuitMessage")
	pPostMessage      = user32.NewProc("PostMessageW")
	pRegisterMessage  = user32.NewProc("RegisterWindowMessageW")
	pLoadIcon         = user32.NewProc("LoadIconW")
	pCreatePopupMenu  = user32.NewProc("CreatePopupMenu")
	pAppendMenu       = user32.NewProc("AppendMenuW")
	pTrackPopupMenu   = user32.NewProc("TrackPopupMenu")
	pDestroyMenu      = user32.NewProc("DestroyMenu")
	pGetCursorPos     = user32.NewProc("GetCursorPos")
	pSetForeground    = user32.NewProc("SetForegroundWindow")
	pGetModuleHandle  = kernel32.NewProc("GetModuleHandleW")
	pGlobalAlloc      = kernel32.NewProc("GlobalAlloc")
	pGlobalFree       = kernel32.NewProc("GlobalFree")
	pGlobalLock       = kernel32.NewProc("GlobalLock")
	pGlobalUnlock     = kernel32.NewProc("GlobalUnlock")
	pGlobalSize       = kernel32.NewProc("GlobalSize")
	pMoveMemory       = kernel32.NewProc("RtlMoveMemory")
	pShellExecute     = shell32.NewProc("ShellExecuteW")
	pNotifyIcon       = shell32.NewProc("Shell_NotifyIconW")
	pBrowseForFolder  = shell32.NewProc("SHBrowseForFolderW")
	pPathFromIDList   = shell32.NewProc("SHGetPathFromIDListW")
	pForeground       = user32.NewProc("GetForegroundWindow")
	pOleInitialize    = ole32.NewProc("OleInitialize")
	pOleUninitialize  = ole32.NewProc("OleUninitialize")
	pCreateInstance   = ole32.NewProc("CoCreateInstance")
	pTaskMemFree      = ole32.NewProc("CoTaskMemFree")
	pRegCreateKey     = advapi32.NewProc("RegCreateKeyExW")
	pRegSetValue      = advapi32.NewProc("RegSetValueExW")
	pRegDeleteValue   = advapi32.NewProc("RegDeleteValueW")
	pRegDeleteTree    = advapi32.NewProc("RegDeleteTreeW")
)

func u16(s string) *uint16 {
	p, err := syscall.UTF16PtrFromString(strings.ReplaceAll(s, "\x00", ""))
	if err != nil {
		p, _ = syscall.UTF16PtrFromString("")
	}
	return p
}

func fatal(msg string) {
	log.Print(msg)
	t, c := u16(msg), u16("Ferry")
	pMessageBox.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), 0x10)
	os.Exit(1)
}

// ---------- opening things ----------

func openExternal(target string) error {
	verb, t := u16("open"), u16(target)
	r, _, _ := pShellExecute.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(t)), 0, 0, 1)
	if r <= 32 {
		return fmt.Errorf("Windows couldn't open %s (code %d)", target, r)
	}
	return nil
}

func revealFile(p string) error {
	if _, err := os.Stat(p); err != nil {
		return errors.New("That file was moved or deleted.")
	}
	c := exec.Command("explorer.exe")
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: `explorer.exe /select,"` + p + `"`}
	return c.Start()
}

func systemProtection() string {
	return filepath.Join(os.Getenv("SystemRoot"), "System32", "SystemPropertiesProtection.exe")
}

// openWindow shows Ferry in its own Edge window, or the usual browser without Edge.
func openWindow(url string) error {
	for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles", "LOCALAPPDATA"} {
		p := filepath.Join(os.Getenv(env), "Microsoft", "Edge", "Application", "msedge.exe")
		if _, err := os.Stat(p); err == nil {
			if exec.Command(p, "--app="+url, "--window-size=1080,860").Start() == nil {
				return nil
			}
		}
	}
	return openExternal(url)
}

// ---------- clipboard ----------

func withClipboard(f func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for i := 0; i < 40; i++ {
		if r, _, _ := pOpenClipboard.Call(0); r != 0 {
			defer pCloseClipboard.Call()
			return f()
		}
		time.Sleep(25 * time.Millisecond)
	}
	return errors.New("Another program is holding the clipboard. Try again.")
}

func readClipboard() (string, error) {
	var out string
	err := withClipboard(func() error {
		h, _, _ := pGetClipboardData.Call(13) // Unicode text
		if h == 0 {
			return nil
		}
		size, _, _ := pGlobalSize.Call(h)
		src, _, _ := pGlobalLock.Call(h)
		if src == 0 || size < 2 {
			return nil
		}
		defer pGlobalUnlock.Call(h)
		buf := make([]uint16, size/2)
		pMoveMemory.Call(uintptr(unsafe.Pointer(&buf[0])), src, uintptr(len(buf)*2))
		out = strings.ReplaceAll(syscall.UTF16ToString(buf), "\r\n", "\n")
		return nil
	})
	return out, err
}

func writeClipboard(s string) error {
	s = strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(s, "\x00", ""), "\r\n", "\n"), "\n", "\r\n")
	buf, err := syscall.UTF16FromString(s)
	if err != nil {
		return err
	}
	return withClipboard(func() error {
		pEmptyClipboard.Call()
		h, _, _ := pGlobalAlloc.Call(2, uintptr(len(buf)*2))
		if h == 0 {
			return errors.New("Windows ran out of memory for the clipboard.")
		}
		dst, _, _ := pGlobalLock.Call(h)
		if dst == 0 {
			pGlobalFree.Call(h)
			return errors.New("Windows wouldn't share the clipboard.")
		}
		pMoveMemory.Call(dst, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2))
		pGlobalUnlock.Call(h)
		if r, _, _ := pSetClipboardData.Call(13, h); r == 0 {
			pGlobalFree.Call(h)
			return errors.New("Windows wouldn't update the clipboard.")
		}
		return nil
	})
}

// ---------- registry (current user only) ----------

const hkcu = 0x80000001

func regSet(key, name, value string) error {
	k, n := u16(key), u16(name)
	var h uintptr
	if r, _, _ := pRegCreateKey.Call(hkcu, uintptr(unsafe.Pointer(k)), 0, 0, 0, 0x2, 0, uintptr(unsafe.Pointer(&h)), 0); r != 0 { // KEY_SET_VALUE
		return syscall.Errno(r)
	}
	defer syscall.RegCloseKey(syscall.Handle(h))
	v, err := syscall.UTF16FromString(value)
	if err != nil {
		return err
	}
	if r, _, _ := pRegSetValue.Call(h, uintptr(unsafe.Pointer(n)), 0, 1, uintptr(unsafe.Pointer(&v[0])), uintptr(len(v)*2)); r != 0 {
		return syscall.Errno(r)
	}
	return nil
}

func setSystem(name string, on bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	const menu = `Software\Classes\*\shell\Ferry`
	const run = `Software\Microsoft\Windows\CurrentVersion\Run`
	if name == "startMenu" {
		p := filepath.Join(os.Getenv("APPDATA"), "Microsoft", "Windows", "Start Menu", "Programs", "Ferry.lnk")
		if on {
			return makeShortcut(p, exe)
		}
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	var r uintptr
	switch {
	case name == "rightMenu" && on:
		if err := regSet(menu, "", "Send to iPhone"); err != nil {
			return err
		}
		if err := regSet(menu, "Icon", `"`+exe+`"`); err != nil {
			return err
		}
		return regSet(menu+`\command`, "", `"`+exe+`" --send "%1"`)
	case name == "rightMenu":
		k := u16(menu)
		r, _, _ = pRegDeleteTree.Call(hkcu, uintptr(unsafe.Pointer(k)))
	case on:
		return regSet(run, "Ferry", `"`+exe+`" --quiet`)
	default:
		k, n := u16(run), u16("Ferry")
		var h syscall.Handle
		if err := syscall.RegOpenKeyEx(hkcu, k, 0, 0x2, &h); err != nil {
			return err
		}
		defer syscall.RegCloseKey(h)
		r, _, _ = pRegDeleteValue.Call(uintptr(h), uintptr(unsafe.Pointer(n)))
	}
	if r != 0 && syscall.Errno(r) != syscall.ERROR_FILE_NOT_FOUND {
		return syscall.Errno(r)
	}
	return nil
}

// ---------- Start menu shortcut and folder picker ----------

// withOLE runs f on its own thread with Windows' COM system ready.
func withOLE(f func() error) error {
	done := make(chan error)
	go func() {
		runtime.LockOSThread() // never unlocked, so the thread ends with f
		pOleInitialize.Call(0)
		err := f()
		pOleUninitialize.Call()
		done <- err
	}()
	return <-done
}

// The conversions to uintptr below are written out inside each call on purpose:
// that is what makes Go keep the memory alive and in place until Windows is done.

// comObject is any COM interface: a pointer to its table of functions.
type comObject struct{ table *[32]uintptr }

//go:uintptrescapes
func (o *comObject) call(method int, args ...uintptr) error {
	r, _, _ := syscall.SyscallN(o.table[method], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	if int32(r) < 0 {
		return fmt.Errorf("Windows returned error %08x", uint32(r))
	}
	return nil
}

func makeShortcut(file, target string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	tail := [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}
	class := syscall.GUID{Data1: 0x00021401, Data4: tail}
	linkID := syscall.GUID{Data1: 0x000214F9, Data4: tail}
	fileID := syscall.GUID{Data1: 0x0000010B, Data4: tail}
	return withOLE(func() error {
		var link, pf *comObject
		if r, _, _ := pCreateInstance.Call(uintptr(unsafe.Pointer(&class)), 0, 1, uintptr(unsafe.Pointer(&linkID)), uintptr(unsafe.Pointer(&link))); int32(r) < 0 || link == nil {
			return fmt.Errorf("Windows couldn't make a shortcut (%08x)", uint32(r))
		}
		defer link.call(2)                                                          // Release
		if err := link.call(20, uintptr(unsafe.Pointer(u16(target)))); err != nil { // SetPath
			return err
		}
		if err := link.call(9, uintptr(unsafe.Pointer(u16(filepath.Dir(target))))); err != nil { // SetWorkingDirectory
			return err
		}
		if err := link.call(0, uintptr(unsafe.Pointer(&fileID)), uintptr(unsafe.Pointer(&pf))); err != nil { // QueryInterface
			return err
		}
		defer pf.call(2)
		return pf.call(6, uintptr(unsafe.Pointer(u16(file))), 1) // Save
	})
}

// pickFolder shows Windows' folder window. It returns "" if it's cancelled.
func pickFolder() (string, error) {
	owner, _, _ := pForeground.Call()
	var path string
	err := withOLE(func() error {
		title := u16("Choose where Ferry saves files from your iPhone")
		name := make([]uint16, 260)
		bi := struct {
			owner, root uintptr
			name, title *uint16
			flags       uint32
			fn, param   uintptr
			image       int32
		}{owner: owner, name: &name[0], title: title, flags: 0x1 | 0x40}
		id, _, _ := pBrowseForFolder.Call(uintptr(unsafe.Pointer(&bi)))
		if id == 0 {
			return nil
		}
		defer pTaskMemFree.Call(id)
		out := make([]uint16, 32768)
		if r, _, _ := pPathFromIDList.Call(id, uintptr(unsafe.Pointer(&out[0]))); r == 0 {
			return errors.New("Ferry can't save there. Choose an ordinary folder.")
		}
		path = syscall.UTF16ToString(out)
		return nil
	})
	return path, err
}

// ---------- Wi-Fi card ----------

var cardCache struct {
	sync.Mutex
	at   time.Time
	list []Card
}

func wifiCards() []Card {
	cardCache.Lock()
	defer cardCache.Unlock()
	if time.Since(cardCache.at) < 30*time.Second {
		return cardCache.list
	}
	cardCache.at = time.Now()
	list := []Card{}
	size := uint32(64 << 10)
	buf := make([]byte, size)
	first := (*syscall.IpAdapterInfo)(unsafe.Pointer(&buf[0]))
	if err := syscall.GetAdaptersInfo(first, &size); err != nil {
		log.Print("adapters: ", err)
		return cardCache.list
	}
	for ai := first; ai != nil; ai = ai.Next {
		d := ai.Description[:]
		if i := bytes.IndexByte(d, 0); i >= 0 {
			d = d[:i]
		}
		n := string(d)
		if ai.Type == 71 && !strings.Contains(n, "Virtual") { // 71 = Wi-Fi
			list = append(list, Card{Name: n, Level: cardLevel(n)})
		}
	}
	cardCache.list = list
	return list
}

// ---------- icon by the clock ----------

type wndClass struct {
	size, style                              uint32
	proc                                     uintptr
	clsExtra, wndExtra                       int32
	instance, icon, cursor, background, menu uintptr
	name                                     *uint16
	iconSm                                   uintptr
}

type notifyData struct {
	size            uint32
	wnd             uintptr
	id, flags, msg  uint32
	icon            uintptr
	tip             [128]uint16
	state, stateMsk uint32
	info            [256]uint16
	version         uint32
	infoTitle       [64]uint16
	infoFlags       uint32
	guid            [16]byte
	balloonIcon     uintptr
}

type point struct{ x, y int32 }

type winMsg struct {
	wnd     uintptr
	msg     uint32
	wp, lp  uintptr
	time    uint32
	pt      point
	private uint32
}

const trayMsg = 0x8000 + 1

var tray struct {
	sync.Mutex
	wnd, icon uintptr
}

func put(dst []uint16, s string) {
	src := syscall.StringToUTF16(strings.ReplaceAll(s, "\x00", ""))
	if len(src) > len(dst) {
		src = src[:len(dst)]
		src[len(src)-1] = 0
	}
	copy(dst, src)
}

func trayIcon(op uintptr, title, text string) bool {
	tray.Lock()
	d := notifyData{wnd: tray.wnd, id: 1, flags: 1 | 2 | 4, msg: trayMsg, icon: tray.icon}
	tray.Unlock()
	if d.wnd == 0 {
		return false
	}
	d.size = uint32(unsafe.Sizeof(d))
	put(d.tip[:], "Ferry")
	if title != "" {
		d.flags |= 0x10
		put(d.info[:], text)
		put(d.infoTitle[:], title)
		d.infoFlags = 1
	}
	r, _, _ := pNotifyIcon.Call(op, uintptr(unsafe.Pointer(&d)))
	return r != 0
}

func notify(title, text string) { go trayIcon(1, title, text) }

func runTray(a *App) {
	runtime.LockOSThread()
	inst, _, _ := pGetModuleHandle.Call(0)
	icon, _, _ := pLoadIcon.Call(inst, 1)
	if icon == 0 {
		icon, _, _ = pLoadIcon.Call(0, 32512)
	}
	tn := u16("TaskbarCreated")
	taskbar, _, _ := pRegisterMessage.Call(uintptr(unsafe.Pointer(tn)))

	menu := func(wnd uintptr) {
		m, _, _ := pCreatePopupMenu.Call()
		defer pDestroyMenu.Call(m)
		stop := "Stop showing on TV"
		if !a.tvBusy() {
			stop = "-"
		}
		for i, s := range []string{"Open Ferry", "Show received files", stop, "", "Quit Ferry"} {
			if s == "-" {
				continue
			}
			if s == "" {
				pAppendMenu.Call(m, 0x800, 0, 0)
				continue
			}
			p := u16(s)
			pAppendMenu.Call(m, 0, uintptr(i+1), uintptr(unsafe.Pointer(p)))
		}
		var pt point
		pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
		pSetForeground.Call(wnd) // so the menu closes when you click away
		c, _, _ := pTrackPopupMenu.Call(m, 0x100|0x20, uintptr(pt.x), uintptr(pt.y), 0, wnd, 0)
		pPostMessage.Call(wnd, 0, 0, 0)
		switch c {
		case 1:
			go a.showWindow()
		case 2:
			go a.openFolder()
		case 3:
			go a.stopTV()
		case 5:
			pDestroyWindow.Call(wnd)
		}
	}
	proc := syscall.NewCallback(func(wnd, msg, wp, lp uintptr) uintptr {
		switch {
		case msg == trayMsg:
			switch lp {
			case 0x0202: // left click
				go a.showWindow()
			case 0x0205: // right click
				menu(wnd)
			case 0x0400 + 5: // notification clicked
				go a.showWindow()
			}
			return 0
		case msg == 0x0002: // destroyed
			trayIcon(2, "", "")
			pPostQuit.Call(0)
			return 0
		case taskbar != 0 && msg == taskbar: // Explorer restarted
			trayIcon(0, "", "")
			return 0
		}
		r, _, _ := pDefWindowProc.Call(wnd, msg, wp, lp)
		return r
	})
	cn := u16("FerryTray")
	wc := wndClass{proc: proc, instance: inst, icon: icon, name: cn}
	wc.size = uint32(unsafe.Sizeof(wc))
	pRegisterClass.Call(uintptr(unsafe.Pointer(&wc)))
	wnd, _, err := pCreateWindow.Call(0, uintptr(unsafe.Pointer(cn)), uintptr(unsafe.Pointer(cn)), 0, 0, 0, 0, 0, 0, 0, inst, 0)
	if wnd == 0 {
		log.Print("tray window: ", err)
		select {} // keep serving without the icon
	}
	tray.Lock()
	tray.wnd, tray.icon = wnd, icon
	tray.Unlock()
	// At sign-in the taskbar may not be up yet.
	go func() {
		for i := 0; i < 30 && !trayIcon(0, "", ""); i++ {
			time.Sleep(2 * time.Second)
		}
	}()
	var m winMsg
	for {
		r, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
}
