//go:build windows && !nogui

package gui

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// webView2Setup is Microsoft's link to its WebView2 installer, which downloads and installs the
// current version.
const webView2Setup = "https://go.microsoft.com/fwlink/p/?LinkId=2124703"

// webView2Client is the key WebView2's installer writes under EdgeUpdate\Clients. Its "pv" value
// is the installed version.
const webView2Client = `Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}`

const (
	mbYesNo         = 0x04
	mbIconError     = 0x10
	mbIconInfo      = 0x40
	mbSetForeground = 0x10000
	idYes           = 6
)

// errNoWebView2 means WebView2 isn't installed and the user chose not to install it.
var errNoWebView2 = errors.New("Microsoft WebView2 isn't installed")

// ensureWebView checks that WebView2, which draws the window, is installed. If it isn't, it
// offers to download and install it from Microsoft.
func ensureWebView() error {
	if webView2Installed() {
		return nil
	}
	if messageBox("IBConverter needs Microsoft WebView2 to show its window, and it isn't installed on this PC.\n\nDownload and install it from Microsoft now?", mbYesNo|mbIconInfo) != idYes {
		return errNoWebView2
	}
	if err := installWebView2(); err != nil {
		messageBox(fmt.Sprintf("Couldn't install WebView2: %v\n\nYou can install it yourself from https://developer.microsoft.com/microsoft-edge/webview2/", err), mbIconError)
		return err
	}
	if !webView2Installed() {
		messageBox("WebView2 still isn't installed. You can install it yourself from https://developer.microsoft.com/microsoft-edge/webview2/", mbIconError)
		return errNoWebView2
	}
	return nil
}

// webView2Installed looks for WebView2 the way Microsoft documents: a "pv" version under its
// EdgeUpdate key, installed for the whole PC or for just this user.
func webView2Installed() bool {
	keys := []struct {
		root registry.Key
		path string
	}{
		{registry.LOCAL_MACHINE, `SOFTWARE\WOW6432Node\` + webView2Client},
		{registry.LOCAL_MACHINE, `SOFTWARE\` + webView2Client},
		{registry.CURRENT_USER, `Software\` + webView2Client},
	}
	for _, k := range keys {
		key, err := registry.OpenKey(k.root, k.path, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		version, _, err := key.GetStringValue("pv")
		key.Close()
		if err == nil && version != "" && version != "0.0.0.0" {
			return true
		}
	}
	return false
}

// installWebView2 downloads Microsoft's WebView2 installer and runs it. It downloads with
// Windows' own URLDownloadToFileW, which uses the PC's proxy settings and adds nothing to the
// size of IBConverter.
func installWebView2() error {
	dir, err := os.MkdirTemp("", "IBConverter-WebView2-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	setup := filepath.Join(dir, "MicrosoftEdgeWebview2Setup.exe")

	url, _ := windows.UTF16PtrFromString(webView2Setup)
	path, _ := windows.UTF16PtrFromString(setup)
	download := windows.NewLazySystemDLL("urlmon.dll").NewProc("URLDownloadToFileW")
	if hr, _, _ := download.Call(0, uintptr(unsafe.Pointer(url)), uintptr(unsafe.Pointer(path)), 0, 0); hr != 0 {
		return fmt.Errorf("the download failed (error 0x%08x)", uint32(hr))
	}
	return exec.Command(setup).Run()
}

func messageBox(text string, style uint32) int32 {
	t, _ := windows.UTF16PtrFromString(text)
	c, _ := windows.UTF16PtrFromString("IBConverter")
	ret, _ := windows.MessageBox(0, t, c, style|mbSetForeground)
	return ret
}
