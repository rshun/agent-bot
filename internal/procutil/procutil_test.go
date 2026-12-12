package procutil

import (
	"os/exec"
	"runtime"
	"testing"
)

func TestHideWindowSafe(t *testing.T) {
	HideWindow(nil)
	cmd := exec.Command("go", "version")
	HideWindow(cmd)
	if runtime.GOOS == "windows" && cmd.SysProcAttr == nil {
		t.Fatal("expected SysProcAttr to be populated on Windows")
	}
}
