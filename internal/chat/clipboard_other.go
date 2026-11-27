//go:build !windows

package chat

import (
	"context"
	"fmt"
)

func winClipboardHasImage() bool                         { return false }
func winClipboardText(context.Context) (string, error)   { return "", fmt.Errorf("not windows") }
