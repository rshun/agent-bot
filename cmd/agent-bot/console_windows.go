//go:build windows

package main

import (
	"os"
	"syscall"
)

const attachParentProcess = ^uintptr(0) // (DWORD)-1

var (
	modKernel32       = syscall.NewLazyDLL("kernel32.dll")
	procAttachConsole = modKernel32.NewProc("AttachConsole")
)

// attachParentConsoleForCLI attaches stdout/stderr to the parent terminal when a
// `-H=windowsgui` binary is invoked interactively with CLI flags (e.g. --version, --help),
// while leaving redirected pipes (such as upgrade smoke checks) untouched.
func attachParentConsoleForCLI() {
	hasStdout := false
	if st, err := os.Stdout.Stat(); err == nil && st != nil {
		hasStdout = true
	}
	hasStderr := false
	if st, err := os.Stderr.Stat(); err == nil && st != nil {
		hasStderr = true
	}
	if hasStdout && hasStderr {
		return
	}
	r1, _, _ := procAttachConsole.Call(attachParentProcess)
	if r1 == 0 {
		return
	}
	if !hasStdout {
		if out, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0); err == nil {
			os.Stdout = out
		}
	}
	if !hasStderr {
		if errOut, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0); err == nil {
			os.Stderr = errOut
		}
	}
}

func isWindowsPlatform() bool {
	return true
}
