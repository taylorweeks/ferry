package screens

import (
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32          = windows.NewLazySystemDLL("user32.dll")
	pEnumDevices    = user32.NewProc("EnumDisplayDevicesW")
	pGetSettings    = user32.NewProc("EnumDisplaySettingsW")
	pChangeSettings = user32.NewProc("ChangeDisplaySettingsExW")
	pSetDisplays    = user32.NewProc("SetDisplayConfig")
)

// mode is DEVMODEW, as it is for screens.
type mode struct {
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

func currentMode(id string) (m mode, ok bool) {
	name, err := windows.UTF16PtrFromString(id)
	if err != nil {
		return m, false
	}
	m.size = uint16(unsafe.Sizeof(m))
	const current = 0xffffffff
	r, _, _ := pGetSettings.Call(uintptr(unsafe.Pointer(name)), current, uintptr(unsafe.Pointer(&m)))
	return m, r != 0
}

// List returns the screens in the order that Windows numbers them.
func List() []Screen {
	list := []Screen{}
	for i := uintptr(0); ; i++ {
		var d struct { // DISPLAY_DEVICEW
			size        uint32
			name        [32]uint16
			description [128]uint16
			state       uint32
			id, key     [128]uint16
		}
		d.size = uint32(unsafe.Sizeof(d))
		if r, _, _ := pEnumDevices.Call(0, i, uintptr(unsafe.Pointer(&d)), 0); r == 0 {
			break
		}
		const attached, primary = 1, 4
		if d.state&attached == 0 {
			continue
		}
		id := windows.UTF16ToString(d.name[:])
		if m, ok := currentMode(id); ok {
			list = append(list, Screen{ID: id, X: m.x, Y: m.y, W: m.width, H: m.height, Main: d.state&primary != 0,
				Extra: windows.UTF16ToString(d.description[:]) == driverName})
		}
	}
	number := func(s Screen) int {
		n, _ := strconv.Atoi(strings.TrimPrefix(s.ID, `\\.\DISPLAY`))
		return n
	}
	slices.SortFunc(list, func(a, b Screen) int { return number(a) - number(b) })
	return list
}
