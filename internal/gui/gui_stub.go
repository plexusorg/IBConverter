//go:build nogui

package gui

// Launcher returns nil, since builds made with -tags nogui don't include the GUI.
func Launcher(string) func() error { return nil }
