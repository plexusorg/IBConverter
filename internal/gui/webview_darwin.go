//go:build darwin && !nogui

package gui

// ensureWebView does nothing on a Mac, where the web view comes with macOS.
func ensureWebView() error { return nil }
