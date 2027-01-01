package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	ole32    = windows.NewLazySystemDLL("ole32.dll")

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
	pEnumDevices      = user32.NewProc("EnumDisplayDevicesW")
	pDisplaySettings  = user32.NewProc("EnumDisplaySettingsW")
	pGetCursorPos     = user32.NewProc("GetCursorPos")
	pSetForeground    = user32.NewProc("SetForegroundWindow")
	pGlobalAlloc      = kernel32.NewProc("GlobalAlloc")
	pGlobalFree       = kernel32.NewProc("GlobalFree")
	pGlobalLock       = kernel32.NewProc("GlobalLock")
	pGlobalUnlock     = kernel32.NewProc("GlobalUnlock")
	pGlobalSize       = kernel32.NewProc("GlobalSize")
	pThreadState      = kernel32.NewProc("SetThreadExecutionState")
	pSetProcessInfo   = kernel32.NewProc("SetProcessInformation")
	pNotifyIcon       = shell32.NewProc("Shell_NotifyIconW")
	pBrowseForFolder  = shell32.NewProc("SHBrowseForFolderW")
	pPathFromIDList   = shell32.NewProc("SHGetPathFromIDListW")
	pOleInitialize    = ole32.NewProc("OleInitialize")
	pOleUninitialize  = ole32.NewProc("OleUninitialize")
	pCreateInstance   = ole32.NewProc("CoCreateInstance")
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
	windows.MessageBox(0, u16(msg), u16("Ferry"), windows.MB_ICONERROR)
	os.Exit(1)
}

// displays lists the screens in the order that Windows numbers them.
func displays() []display {
	type device struct {
		size        uint32
		name        [32]uint16
		description [128]uint16
		state       uint32
		id, key     [128]uint16
	}
	type mode struct { // DEVMODEW, as it is for screens
		name                 [32]uint16
		version, driver      uint16
		size, extra          uint16
		fields               uint32
		x, y                 int32
		turned, fixed        uint32
		color, duplex        int16
		resolution, trueType int16
		collate              int16
		form                 [32]uint16
		perInch              uint16
		bits, width, height  uint32
		flags, frequency     uint32
		_                    [8]uint32
	}
	list := []display{}
	for i := uintptr(0); ; i++ {
		d := device{}
		d.size = uint32(unsafe.Sizeof(d))
		if r, _, _ := pEnumDevices.Call(0, i, uintptr(unsafe.Pointer(&d)), 0); r == 0 {
			break
		}
		const attached, primary, current = 1, 4, 0xffffffff
		m := mode{}
		m.size = uint16(unsafe.Sizeof(m))
		if d.state&attached == 0 {
			continue
		}
		if r, _, _ := pDisplaySettings.Call(uintptr(unsafe.Pointer(&d.name)), current, uintptr(unsafe.Pointer(&m))); r == 0 {
			continue
		}
		list = append(list, display{ID: windows.UTF16ToString(d.name[:]), X: m.x, Y: m.y, W: m.width, H: m.height, Main: d.state&primary != 0})
	}
	number := func(d display) int {
		n, _ := strconv.Atoi(strings.TrimPrefix(d.ID, `\\.\DISPLAY`))
		return n
	}
	slices.SortFunc(list, func(a, b display) int { return number(a) - number(b) })
	return list
}

// keepAwake stops the PC and its screen from sleeping while this copy runs.
func keepAwake() {
	go func() {
		runtime.LockOSThread() // the setting belongs to this thread
		pThreadState.Call(0x80000000 | 1 | 2)
		select {}
	}()
}

// dontThrottle stops Windows 11 from slowing this copy down, and its timers,
// when it has no window in sight. It also goes ahead of ordinary programs.
func dontThrottle() {
	self := windows.CurrentProcess()
	if err := windows.SetPriorityClass(self, windows.ABOVE_NORMAL_PRIORITY_CLASS); err != nil {
		log.Print("priority: ", err)
	}
	const powerThrottling, version, speed, timers = 4, 1, 1, 4
	state := struct{ version, control, state uint32 }{version, speed | timers, 0}
	set := func() bool {
		r, _, _ := pSetProcessInfo.Call(uintptr(self), powerThrottling, uintptr(unsafe.Pointer(&state)), unsafe.Sizeof(state))
		return r != 0
	}
	if !set() { // Windows 10 doesn't know about the timers
		state.control = speed
		set()
	}
}

// ---------- opening things ----------

func openExternal(target string) error {
	if err := windows.ShellExecute(0, u16("open"), u16(target), nil, nil, windows.SW_SHOWNORMAL); err != nil {
		return fmt.Errorf("Windows couldn't open %s: %w", target, err)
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

func downloadsDir() string {
	d, err := windows.KnownFolderPath(windows.FOLDERID_Downloads, 0)
	if err != nil {
		h, _ := os.UserHomeDir()
		d = filepath.Join(h, "Downloads")
	}
	return d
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

// winMemory views n characters of memory that Windows owns.
func winMemory(p, n uintptr) []uint16 {
	return unsafe.Slice(*(**uint16)(unsafe.Pointer(&p)), n)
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
		out = strings.ReplaceAll(syscall.UTF16ToString(winMemory(src, size/2)), "\r\n", "\n")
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
		copy(winMemory(dst, uintptr(len(buf))), buf)
		pGlobalUnlock.Call(h)
		if r, _, _ := pSetClipboardData.Call(13, h); r == 0 {
			pGlobalFree.Call(h)
			return errors.New("Windows wouldn't update the clipboard.")
		}
		return nil
	})
}

// ---------- Windows settings, for the current user only ----------

func regSet(key, name, value string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetStringValue(name, value)
}

func setSystem(name string, on bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	const menu = `Software\Classes\*\shell\Ferry`
	const run = `Software\Microsoft\Windows\CurrentVersion\Run`
	link := filepath.Join(os.Getenv("APPDATA"), "Microsoft", "Windows", "Start Menu", "Programs", "Ferry.lnk")
	switch {
	case name == "startMenu" && on:
		return makeShortcut(link, exe)
	case name == "startMenu":
		err = os.Remove(link)
	case name == "rightMenu" && on:
		return errors.Join(regSet(menu, "", "Send to iPhone"), regSet(menu, "Icon", `"`+exe+`"`),
			regSet(menu+`\command`, "", `"`+exe+`" --send "%1"`))
	case name == "rightMenu":
		if err = registry.DeleteKey(registry.CURRENT_USER, menu+`\command`); err == nil {
			err = registry.DeleteKey(registry.CURRENT_USER, menu)
		}
	case on:
		return regSet(run, "Ferry", `"`+exe+`" --quiet`)
	default:
		var k registry.Key
		if k, err = registry.OpenKey(registry.CURRENT_USER, run, registry.SET_VALUE); err == nil {
			defer k.Close()
			err = k.DeleteValue("Ferry")
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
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
	var path string
	err := withOLE(func() error {
		title := u16("Choose where Ferry saves files from your iPhone")
		name := make([]uint16, 260)
		bi := struct {
			owner       windows.HWND
			root        uintptr
			name, title *uint16
			flags       uint32
			fn, param   uintptr
			image       int32
		}{owner: windows.GetForegroundWindow(), name: &name[0], title: title, flags: 0x1 | 0x40}
		id, _, _ := pBrowseForFolder.Call(uintptr(unsafe.Pointer(&bi)))
		if id == 0 {
			return nil
		}
		defer windows.CoTaskMemFree(*(*unsafe.Pointer)(unsafe.Pointer(&id)))
		out := make([]uint16, 32768)
		if r, _, _ := pPathFromIDList.Call(id, uintptr(unsafe.Pointer(&out[0]))); r == 0 {
			return errors.New("Ferry can't save there. Choose an ordinary folder.")
		}
		path = syscall.UTF16ToString(out)
		return nil
	})
	return path, err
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

var noTray = make(chan struct{}, 1) // asks to quit when there's no icon

// closeTray quits Ferry, as its menu does.
func closeTray() {
	tray.Lock()
	defer tray.Unlock()
	if tray.wnd == 0 {
		select {
		case noTray <- struct{}{}:
		default:
		}
		return
	}
	pPostMessage.Call(tray.wnd, 0x10, 0, 0) // close
}

func put(dst []uint16, s string) {
	src, _ := syscall.UTF16FromString(strings.ReplaceAll(s, "\x00", ""))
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
	var module windows.Handle
	_ = windows.GetModuleHandleEx(0, nil, &module) // Ferry.exe itself
	inst := uintptr(module)
	icon, _, _ := pLoadIcon.Call(inst, 1)
	if icon == 0 {
		icon, _, _ = pLoadIcon.Call(0, 32512)
	}
	taskbar, _, _ := pRegisterMessage.Call(uintptr(unsafe.Pointer(u16("TaskbarCreated"))))

	menu := func(wnd uintptr) {
		m, _, _ := pCreatePopupMenu.Call()
		defer pDestroyMenu.Call(m)
		for i, s := range []string{"Open Ferry", "Show received files", "Stop showing on TV", "", "Quit Ferry"} {
			if s == "" { // a line
				pAppendMenu.Call(m, 0x800, 0, 0)
				continue
			}
			if i == 2 && !a.tvBusy() {
				continue
			}
			pAppendMenu.Call(m, 0, uintptr(i+1), uintptr(unsafe.Pointer(u16(s))))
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
		case msg == 0x007E: // a screen came, went or changed
			go a.changed()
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
		<-noTray // keep serving without the icon
		return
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
