//go:build ignore

package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/rshun/agent-bot/internal/winsetup"
)

func main() {
	for _, arch := range []string{"amd64", "arm64"} {
		data, err := winsetup.BuildWindowsResourceSyso(arch)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		out := filepath.Join("cmd", "agent-bot", fmt.Sprintf("rsrc_windows_%s.syso", arch))
		if err := os.WriteFile(out, data, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("wrote %s (%d bytes)\n", out, len(data))
	}
}
