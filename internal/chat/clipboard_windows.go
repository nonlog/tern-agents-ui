//go:build windows

package chat

import (
	"context"
	"fmt"
	"os/exec"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

var (
	user32DLL            = syscall.NewLazyDLL("user32.dll")
	kernel32DLL          = syscall.NewLazyDLL("kernel32.dll")
	procOpenClipboard    = user32DLL.NewProc("OpenClipboard")
	procCloseClipboard   = user32DLL.NewProc("CloseClipboard")
	procEmptyClipboard   = user32DLL.NewProc("EmptyClipboard")
	procIsClipAvail      = user32DLL.NewProc("IsClipboardFormatAvailable")
	procGetClipboardData = user32DLL.NewProc("GetClipboardData")
	procSetClipboardData = user32DLL.NewProc("SetClipboardData")
	procGlobalAlloc      = kernel32DLL.NewProc("GlobalAlloc")
	procGlobalFree       = kernel32DLL.NewProc("GlobalFree")
	procGlobalLock       = kernel32DLL.NewProc("GlobalLock")
	procGlobalUnlock     = kernel32DLL.NewProc("GlobalUnlock")
	procGlobalSize       = kernel32DLL.NewProc("GlobalSize")
)

const (
	cfUnicodeText = 13
	cfDIB         = 8
	cfDIBV5       = 17
	gmemMoveable  = 0x0002
)

func winClipboardHasImage() bool {
	r1, _, _ := procIsClipAvail.Call(cfDIB)
	if r1 != 0 {
		return true
	}
	r2, _, _ := procIsClipAvail.Call(cfDIBV5)
	return r2 != 0
}

func winClipboardText(_ context.Context) (string, error) {
	if r, _, _ := procIsClipAvail.Call(cfUnicodeText); r == 0 {
		return "", fmt.Errorf("the clipboard holds no text")
	}
	if r, _, err := procOpenClipboard.Call(0); r == 0 {
		return "", fmt.Errorf("open clipboard: %w", err)
	}
	defer procCloseClipboard.Call()
	h, _, err := procGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		return "", fmt.Errorf("get clipboard data: %w", err)
	}
	ptr, _, err := procGlobalLock.Call(h)
	if ptr == 0 {
		return "", fmt.Errorf("global lock: %w", err)
	}
	defer procGlobalUnlock.Call(h)
	size, _, _ := procGlobalSize.Call(h)
	if size < 2 {
		return "", nil
	}
	maxU16 := int(size / 2)
	slice := unsafe.Slice((*uint16)(unsafe.Pointer(ptr)), maxU16)
	n := 0
	for n < len(slice) && slice[n] != 0 {
		n++
	}
	return string(utf16.Decode(slice[:n])), nil
}

func setClipboardText(text string) error {
	u16 := utf16.Encode([]rune(text))
	u16 = append(u16, 0)
	byteLen := uintptr(len(u16) * 2)

	if r, _, err := procOpenClipboard.Call(0); r == 0 {
		return fmt.Errorf("open clipboard: %w", err)
	}
	defer procCloseClipboard.Call()

	procEmptyClipboard.Call()
	h, _, err := procGlobalAlloc.Call(gmemMoveable, byteLen)
	if h == 0 {
		return fmt.Errorf("global alloc: %w", err)
	}
	ptr, _, err := procGlobalLock.Call(h)
	if ptr == 0 {
		procGlobalFree.Call(h)
		return fmt.Errorf("global lock: %w", err)
	}
	dst := unsafe.Slice((*uint16)(unsafe.Pointer(ptr)), len(u16))
	copy(dst, u16)
	procGlobalUnlock.Call(h)

	if r, _, err := procSetClipboardData.Call(cfUnicodeText, h); r == 0 {
		procGlobalFree.Call(h)
		return fmt.Errorf("set clipboard data: %w", err)
	}
	return nil
}

func openExternalTarget(target string) error {
	return exec.Command("cmd", "/c", "start", "", target).Start()
}
