package airplay

import (
	"log"
	"net"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Wi-Fi sends video and sound ahead of downloads if Windows is told that a
// connection carries them.

var (
	qwave       = windows.NewLazySystemDLL("qwave.dll")
	qosCreate   = qwave.NewProc("QOSCreateHandle")
	qosAdd      = qwave.NewProc("QOSAddSocketToFlow")
	qosMissing  sync.Once
	qosHandle   uintptr
	qosHandleOn = sync.OnceValue(func() error {
		if err := qosAdd.Find(); err != nil { // Windows Server can lack it
			return err
		}
		version := struct{ major, minor uint16 }{1, 0}
		if ok, _, err := qosCreate.Call(uintptr(unsafe.Pointer(&version)), uintptr(unsafe.Pointer(&qosHandle))); ok == 0 {
			return err
		}
		return nil
	})
)

// prefer asks for that. Windows wants to know where a UDP socket sends to.
func prefer(conn syscall.Conn, to *net.UDPAddr) {
	const video, voice, notAdaptive = 3, 4, 2
	err := qosHandleOn()
	if err == nil {
		kind, address := uintptr(video), unsafe.Pointer(nil)
		if to != nil {
			kind = voice
			if ip := to.IP.To4(); ip != nil {
				a := windows.RawSockaddrInet4{Family: windows.AF_INET, Addr: [4]byte(ip)}
				a.Port = uint16(to.Port)<<8 | uint16(to.Port)>>8
				address = unsafe.Pointer(&a)
			} else {
				a := windows.RawSockaddrInet6{Family: windows.AF_INET6, Addr: [16]byte(to.IP.To16())}
				a.Port = uint16(to.Port)<<8 | uint16(to.Port)>>8
				if card, err := net.InterfaceByName(to.Zone); err == nil {
					a.Scope_id = uint32(card.Index)
				}
				address = unsafe.Pointer(&a)
			}
		}
		raw, e := conn.SyscallConn()
		if err = e; err == nil {
			raw.Control(func(socket uintptr) {
				var flow uint32
				if ok, _, e := qosAdd.Call(qosHandle, socket, uintptr(address), kind, notAdaptive, uintptr(unsafe.Pointer(&flow))); ok == 0 {
					err = e
				}
			})
		}
	}
	if err != nil {
		qosMissing.Do(func() { log.Print("no priority on the network: ", err) })
	}
}
