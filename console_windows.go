//go:build windows

package main

import (
	"os"
	"syscall"
)

// attachConsole lets the GUI build (linked with -H windowsgui, so double-clicking it
// doesn't open a console) still print to the terminal it was started from. Streams that
// are already redirected to a file or pipe are left alone. Console builds already have a
// console, so AttachConsole fails and nothing changes.
func attachConsole() {
	const attachParentProcess = 0xFFFFFFFF // ATTACH_PARENT_PROCESS, (DWORD)-1
	ok, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("AttachConsole").Call(attachParentProcess)
	if ok == 0 {
		return
	}
	reopen := func(f **os.File, name string, flag int) {
		if *f != nil && (*f).Fd() != 0 && (*f).Fd() != uintptr(syscall.InvalidHandle) {
			return
		}
		if c, err := os.OpenFile(name, flag, 0); err == nil {
			*f = c
		}
	}
	reopen(&os.Stdin, "CONIN$", os.O_RDONLY)
	reopen(&os.Stdout, "CONOUT$", os.O_WRONLY)
	reopen(&os.Stderr, "CONOUT$", os.O_WRONLY)
}
