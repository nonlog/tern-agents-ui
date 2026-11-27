//go:build windows

package chat

import (
	"syscall"
	"unsafe"
)

var (
	kernel32Title       = syscall.NewLazyDLL("kernel32.dll")
	procSetConsoleTitle = kernel32Title.NewProc("SetConsoleTitleW")
)

func setConsoleTitle(title string) {
	p, err := syscall.UTF16PtrFromString(title)
	if err != nil {
		return
	}
	_, _, _ = procSetConsoleTitle.Call(uintptr(unsafe.Pointer(p)))
}
