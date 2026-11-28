//go:build windows

package chat

import (
	"bytes"
	"io"
	"os"
	"strings"
	"sync"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	readConsoleInputW = kernel32DLL.NewProc("ReadConsoleInputW")
)

type winConsoleRecord struct {
	EventType  uint16
	Padding    uint16
	Down       int32
	Repeat     uint16
	VirtualKey uint16
	Scan       uint16
	Char       uint16
	Control    uint32
}

// winConsoleReader reads Windows console input in batches (up to 256 INPUT_RECORDs
// per ReadConsoleInputW call) instead of 1 record at a time, and coalesces
// incomplete ESC / TSP (OSC 877 / APC) frames so ConPTY jitter never splits
// "\x1b]877;tsp;e;{...}\x07" across tern-sdk's 30ms FlushDelay into a phantom
// Escape interrupt + leaked protocol text in the composer.
type winConsoleReader struct {
	h         windows.Handle
	done      chan struct{}
	closeOnce sync.Once
	buf       []byte
	high      uint16
}

func newConsoleInput(f *os.File) io.ReadCloser {
	if f == nil {
		return nil
	}
	h := windows.Handle(f.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return nil
	}
	return &winConsoleReader{h: h, done: make(chan struct{})}
}

func (r *winConsoleReader) Close() error {
	r.closeOnce.Do(func() { close(r.done) })
	return nil
}

func (r *winConsoleReader) Read(p []byte) (int, error) {
	if len(r.buf) > 0 {
		n := copy(p, r.buf)
		r.buf = r.buf[n:]
		return n, nil
	}
	var recs [256]winConsoleRecord
	for {
		select {
		case <-r.done:
			return 0, io.EOF
		default:
		}
		state, err := windows.WaitForSingleObject(r.h, 25)
		if err != nil {
			return 0, err
		}
		if state == uint32(windows.WAIT_TIMEOUT) {
			continue
		}
		out, err := r.drainBatch(&recs)
		if err != nil {
			return 0, err
		}
		if len(out) == 0 {
			continue
		}
		// If the batch ends with a lone ESC, partial TSP opener, or an unclosed
		// TSP sequence, wait briefly (up to 40ms) for the rest of the frame so
		// tern-sdk receives the full OSC 877 / APC message atomically.
		for waits := 0; waits < 8 && needsMoreEscapeBytes(out); waits++ {
			select {
			case <-r.done:
				goto emit
			default:
			}
			st, werr := windows.WaitForSingleObject(r.h, 5)
			if werr != nil || st == uint32(windows.WAIT_TIMEOUT) {
				if len(out) == 1 && out[0] == 0x1b && waits >= 2 {
					// Real Escape keypress: ~15ms with no follow-up bytes.
					break
				}
				continue
			}
			more, derr := r.drainBatch(&recs)
			if derr != nil || len(more) == 0 {
				break
			}
			out = append(out, more...)
		}
	emit:
		n := copy(p, out)
		if n < len(out) {
			r.buf = append(r.buf[:0], out[n:]...)
		}
		return n, nil
	}
}

func (r *winConsoleReader) drainBatch(recs *[256]winConsoleRecord) ([]byte, error) {
	var count uint32
	res, _, callErr := readConsoleInputW.Call(
		uintptr(r.h),
		uintptr(unsafe.Pointer(&recs[0])),
		uintptr(len(recs)),
		uintptr(unsafe.Pointer(&count)),
	)
	if res == 0 {
		return nil, callErr
	}
	var out []byte
	for i := uint32(0); i < count; i++ {
		rec := recs[i]
		if rec.EventType != 1 || rec.Down == 0 {
			continue
		}
		var text string
		if rec.Char >= 0xd800 && rec.Char <= 0xdbff {
			r.high = rec.Char
			continue
		}
		if rec.Char >= 0xdc00 && rec.Char <= 0xdfff && r.high != 0 {
			text = string(utf16.DecodeRune(rune(r.high), rune(rec.Char)))
		} else if rec.Char != 0 {
			text = string(rune(rec.Char))
		} else {
			text = winConsoleKey(rec.VirtualKey, rec.Control)
		}
		r.high = 0
		if text == "" {
			continue
		}
		if rec.Repeat > 1 {
			text = strings.Repeat(text, int(rec.Repeat))
		}
		out = append(out, text...)
	}
	return out, nil
}

var (
	winOscTSP = []byte("\x1b]877;tsp;")
	winApcTSP = []byte("\x1b_tsp;")
)

// needsMoreEscapeBytes reports whether b ends with an undecided ESC/TSP prefix
// or an unclosed TSP frame (missing BEL or ST).
func needsMoreEscapeBytes(b []byte) bool {
	esc := bytes.LastIndexByte(b, 0x1b)
	if esc < 0 {
		return false
	}
	tail := b[esc:]
	if len(tail) == 1 {
		return true
	}
	if (len(tail) < len(winOscTSP) && bytes.HasPrefix(winOscTSP, tail)) ||
		(len(tail) < len(winApcTSP) && bytes.HasPrefix(winApcTSP, tail)) {
		return true
	}
	if bytes.HasPrefix(tail, winOscTSP) || bytes.HasPrefix(tail, winApcTSP) {
		if bytes.IndexByte(tail, 0x07) >= 0 {
			return false
		}
		if idx := bytes.Index(tail[2:], []byte("\x1b\\")); idx >= 0 {
			return false
		}
		return true
	}
	return false
}

func winConsoleKey(key uint16, control uint32) string {
	switch key {
	case 0x25:
		return "\x1b[D"
	case 0x26:
		return "\x1b[A"
	case 0x27:
		return "\x1b[C"
	case 0x28:
		return "\x1b[B"
	case 0x21:
		return "\x1b[5~"
	case 0x22:
		return "\x1b[6~"
	case 0x23:
		return "\x1b[F"
	case 0x24:
		return "\x1b[H"
	case 0x2d:
		return "\x1b[2~"
	case 0x2e:
		return "\x1b[3~"
	case 0x20:
		if control&0xc != 0 {
			return "\x00"
		}
	}
	return ""
}
