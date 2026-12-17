//go:build windows

package cli

import (
	"os"

	"golang.org/x/sys/windows"
)

// enableColor reports whether f is a console, and turns on the escape code support that
// colors need. That fails on Windows versions older than 10, which then get plain text.
func enableColor(f *os.File) bool {
	h := windows.Handle(f.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return false
	}
	return windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
