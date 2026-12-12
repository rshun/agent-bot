//go:build !windows

package main

func attachParentConsoleForCLI() {}

func isWindowsPlatform() bool {
	return false
}
