//go:build !windows

package chat

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

func winClipboardHasImage() bool                       { return false }
func winClipboardText(context.Context) (string, error) { return "", fmt.Errorf("not windows") }

func setClipboardText(text string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("pbcopy")
	default:
		if _, err := exec.LookPath("wl-copy"); err == nil {
			cmd = exec.Command("wl-copy")
		} else {
			cmd = exec.Command("xclip", "-selection", "clipboard")
		}
	}
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}

func openExternalTarget(target string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", target).Start()
	}
	return exec.Command("xdg-open", target).Start()
}
