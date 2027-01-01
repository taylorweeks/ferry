package screens

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

//go:embed driver
var driver embed.FS

const (
	driverName = "USB Mobile Monitor Virtual Display"
	driverID   = "usbmmidd"

	// The driver takes this with 1 to add a screen and 0 to take one away.
	plug = 0x23340c

	// Every TV gets this size, which is also the most that Ferry sends.
	extraWidth, extraHeight = 1920, 1080

	appearsWithin = 8 * time.Second
	extendAfter   = 3 * time.Second
)

var driverInterface = windows.GUID{Data1: 0xb5ffd75f, Data2: 0xda40, Data3: 0x4353, Data4: [8]byte{0x8f, 0xf8, 0xb6, 0xda, 0xf6, 0xf1, 0xd8, 0xca}}

func driverPath() string {
	const present = 0
	l, err := windows.CM_Get_Device_Interface_List("", &driverInterface, present)
	if err != nil || len(l) == 0 {
		return ""
	}
	return l[0]
}

// Ready reports if the driver is there. Without it, Add can't work.
func Ready() bool { return driverPath() != "" }

func tell(add uint32) error {
	path, err := windows.UTF16PtrFromString(driverPath())
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return fmt.Errorf("open the display driver: %w", err)
	}
	defer windows.CloseHandle(h)
	var reply, n uint32
	return windows.DeviceIoControl(h, plug, (*byte)(unsafe.Pointer(&add)), 4, (*byte)(unsafe.Pointer(&reply)), 4, &n, nil)
}

func extra() (Screen, bool) {
	l := List()
	i := slices.IndexFunc(l, func(s Screen) bool { return s.Extra })
	if i < 0 {
		return Screen{}, false
	}
	return l[i], true
}

var turn sync.Mutex // one change at a time

// Add gives this PC one more screen, next to the others, and returns its name.
func Add() (string, error) {
	turn.Lock()
	defer turn.Unlock()
	if !Ready() {
		return "", errors.New("the display driver isn't installed")
	}
	if _, there := extra(); !there {
		if err := tell(1); err != nil {
			return "", fmt.Errorf("add a screen: %w", err)
		}
	}
	began, extended := time.Now(), false
	for time.Since(began) < appearsWithin {
		if s, there := extra(); there {
			if err := resize(s); err != nil {
				return s.ID, err
			}
			return s.ID, nil
		}
		if !extended && time.Since(began) > extendAfter {
			// Windows remembers if screens were mirrored or off. Ask it to extend.
			const apply, extend = 0x80, 0x4
			pSetDisplays.Call(0, 0, 0, 0, apply|extend)
			extended = true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return "", errors.Join(errors.New("the new screen didn't appear"), remove())
}

// resize makes the extra screen as large as the TV's picture.
func resize(s Screen) error {
	if s.W == extraWidth && s.H == extraHeight {
		return nil
	}
	m, ok := currentMode(s.ID)
	name, err := windows.UTF16PtrFromString(s.ID)
	if !ok || err != nil {
		return errors.Join(errors.New("the new screen has no size"), err)
	}
	const width, height, remember = 0x80000, 0x100000, 1
	m.width, m.height, m.fields = extraWidth, extraHeight, width|height
	if r, _, _ := pChangeSettings.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&m)), 0, remember, 0); r != 0 {
		return fmt.Errorf("resize the new screen: %d", int32(r))
	}
	return nil
}

// Remove takes the extra screen away again. Windows moves what was on it.
func Remove() error {
	turn.Lock()
	defer turn.Unlock()
	return remove()
}

func remove() error {
	if !Ready() {
		return nil
	}
	for range 4 { // the most there can be, if something went wrong before
		if _, there := extra(); !there {
			break
		}
		if err := tell(0); err != nil {
			return fmt.Errorf("remove the extra screen: %w", err)
		}
		for range 40 {
			if _, there := extra(); !there {
				return nil
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	return nil
}

// ---------- the driver itself, which takes an administrator ----------

var (
	newdev     = windows.NewLazySystemDLL("newdev.dll")
	pUpdate    = newdev.NewProc("UpdateDriverForPlugAndPlayDevicesW")
	pUninstall = newdev.NewProc("DiUninstallDriverW")
)

// unpacked runs f with the driver's files in a folder. Windows checks their
// signature itself.
func unpacked(f func(inf *uint16) error) error {
	dir, err := os.MkdirTemp("", "ferry-screen-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	files, err := fs.Sub(driver, "driver")
	if err != nil {
		return err
	}
	if err := os.CopyFS(dir, files); err != nil {
		return err
	}
	inf, err := windows.UTF16PtrFromString(filepath.Join(dir, "usbmmIdd.inf"))
	if err != nil {
		return err
	}
	return f(inf)
}

func InstallDriver() error {
	if Ready() {
		return nil
	}
	display := windows.GUID{Data1: 0x4d36e968, Data2: 0xe325, Data3: 0x11ce, Data4: [8]byte{0xbf, 0xc1, 0x08, 0x00, 0x2b, 0xe1, 0x03, 0x18}}
	list, err := windows.SetupDiCreateDeviceInfoListEx(&display, 0, "")
	if err != nil {
		return err
	}
	defer list.Close()
	device, err := list.CreateDeviceInfo("Display", &display, "", 0, windows.DICD_GENERATE_ID)
	if err != nil {
		return fmt.Errorf("make the device: %w", err)
	}
	if err := list.SetDeviceRegistryProperty(device, windows.SPDRP_HARDWAREID, multiString(driverID)); err != nil {
		return fmt.Errorf("name the device: %w", err)
	}
	if err := list.CallClassInstaller(windows.DIF_REGISTERDEVICE, device); err != nil {
		return fmt.Errorf("register the device: %w", err)
	}
	err = unpacked(func(inf *uint16) error {
		name, _ := windows.UTF16PtrFromString(driverID)
		var reboot uint32
		const force = 1
		if r, _, err := pUpdate.Call(0, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(inf)), force, uintptr(unsafe.Pointer(&reboot))); r == 0 {
			return fmt.Errorf("install the driver: %w", err)
		}
		return nil
	})
	if err != nil {
		return errors.Join(err, list.CallClassInstaller(windows.DIF_REMOVE, device))
	}
	for range 100 {
		if Ready() {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("the driver didn't start")
}

// multiString is a Windows list of strings with just one in it.
func multiString(s string) []byte {
	var b []byte
	for _, c := range s + "\x00\x00" {
		b = append(b, byte(c), 0)
	}
	return b
}

// UninstallDriver removes the driver and its device.
func UninstallDriver() error {
	return unpacked(func(inf *uint16) error {
		var reboot uint32
		if r, _, err := pUninstall.Call(0, uintptr(unsafe.Pointer(inf)), 0, uintptr(unsafe.Pointer(&reboot))); r == 0 {
			return fmt.Errorf("remove the driver: %w", err)
		}
		return nil
	})
}
