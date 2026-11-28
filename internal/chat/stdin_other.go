//go:build !windows

package chat

import (
	"io"
	"os"
)

func newConsoleInput(*os.File) io.ReadCloser { return nil }
