//go:build !windows

package cli

import (
	"os"

	"golang.org/x/term"
)

// enableColor reports whether f is a terminal.
func enableColor(f *os.File) bool {
	return term.IsTerminal(int(f.Fd()))
}
