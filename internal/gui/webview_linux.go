//go:build linux && !nogui

package gui

import (
	"fmt"
	"os"
	"os/exec"

	"github.com/ebitengine/purego"
	"golang.org/x/term"
)

// webViewLibraries are the libraries that draw the window, each with the names to try for it.
// Loading WebKitGTK also loads what it depends on, so a missing dependency shows up here too.
var webViewLibraries = [][]string{
	{"libgtk-4.so.1", "libgtk-4.so"},
	{"libwebkitgtk-6.0.so.4", "libwebkitgtk-6.0.so"},
}

// ensureWebView checks that GTK 4 and WebKitGTK 6, which draw the window, are installed. If they
// aren't, the error says how to install them, and how to convert without the window.
func ensureWebView() error {
	if webViewInstalled() {
		return nil
	}
	if !term.IsTerminal(int(os.Stderr.Fd())) {
		// Opened from a file manager, so nobody would see the error. Show a notification instead.
		if notify, err := exec.LookPath("notify-send"); err == nil {
			_ = exec.Command(notify, "IBConverter",
				"IBConverter needs GTK 4 and WebKitGTK 6 to show its window. Open it from a terminal to see how to install them.").Run()
		}
	}
	return fmt.Errorf(`the window needs GTK 4 and WebKitGTK 6, which aren't installed.

To install them:
  Debian or Ubuntu: sudo apt install libgtk-4-1 libwebkitgtk-6.0-4
  Fedora:           sudo dnf install gtk4 webkitgtk6.0
  Arch:             sudo pacman -S gtk4 webkitgtk-6.0

Or convert without the window:
  %s indefinitebans.yml`, os.Args[0])
}

func webViewInstalled() bool {
	for _, names := range webViewLibraries {
		found := false
		for _, name := range names {
			if h, err := purego.Dlopen(name, purego.RTLD_LAZY|purego.RTLD_GLOBAL); err == nil && h != 0 {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
