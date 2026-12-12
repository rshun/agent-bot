//go:build windows

package upgrade

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/rshun/agent-bot/internal/procutil"
)

const windowsStartupVerifyWindow = 1200 * time.Millisecond

// checkDirWritable verifies that dir exists and is not marked read-only on Windows.
func checkDirWritable(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s 不是目录", dir)
	}
	if info.Mode().Perm()&0o200 == 0 {
		return fmt.Errorf("目录 %s 为只读状态", dir)
	}
	return nil
}

// isUsableStdFile checks whether an inherited standard file descriptor refers to a live OS handle.
// In `-H=windowsgui` headless daemons (or after a parent terminal closes), os.Stdin/Stdout/Stderr
// may hold NULL (0), InvalidHandle (^uintptr(0)), or a closed handle that would fail DuplicateHandle.
func isUsableStdFile(f *os.File) bool {
	if f == nil {
		return false
	}
	fd := f.Fd()
	if fd == 0 || fd == ^uintptr(0) {
		return false
	}
	st, err := f.Stat()
	return err == nil && st != nil
}

func buildReplacementCmd(launchPath string, argv []string, envv []string) *exec.Cmd {
	var passArgs []string
	if len(argv) > 1 {
		passArgs = argv[1:]
	}
	cmd := exec.Command(launchPath, passArgs...)
	procutil.HideWindow(cmd)
	cmd.Env = envv
	if wd, err := os.Getwd(); err == nil && wd != "" {
		if info, statErr := os.Stat(wd); statErr == nil && info.IsDir() {
			cmd.Dir = wd
		}
	}
	if cmd.Dir == "" && launchPath != "" {
		cmd.Dir = filepath.Dir(launchPath)
	}
	if isUsableStdFile(os.Stdin) {
		cmd.Stdin = os.Stdin
	}
	if isUsableStdFile(os.Stdout) {
		cmd.Stdout = os.Stdout
	}
	if isUsableStdFile(os.Stderr) {
		cmd.Stderr = os.Stderr
	}
	return cmd
}

// RestartProcess spawns a replacement daemon instance on Windows after listeners and SQLite handles
// have been closed, and verifies that the new child survives its initial startup window before
// allowing the caller to exit cleanly. If the new binary crashes immediately at startup, an error
// is returned so the caller can roll back to `.prev` and recover automatically.
func RestartProcess(launchPath string, argv []string, envv []string) error {
	return restartProcessWithVerifyWindow(launchPath, argv, envv, windowsStartupVerifyWindow)
}

func restartProcessWithVerifyWindow(launchPath string, argv []string, envv []string, verifyWindow time.Duration) error {
	cmd := buildReplacementCmd(launchPath, argv, envv)
	if err := cmd.Start(); err != nil {
		return err
	}
	if verifyWindow <= 0 {
		_ = cmd.Process.Release()
		return nil
	}
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()
	timer := time.NewTimer(verifyWindow)
	defer timer.Stop()
	select {
	case waitErr := <-waitCh:
		if waitErr != nil {
			return fmt.Errorf("新版本进程启动后立即异常退出: %w", waitErr)
		}
		return errors.New("新版本守护进程启动后立即意外退出 (exit 0)")
	case <-timer.C:
		return nil
	}
}

// RecoverAfterRollback spawns the restored previous binary after a failed upgrade handover
// on Windows (where no systemd supervisor exists to restart on ExitCodeUpgrade).
func RecoverAfterRollback(launchPath string, argv []string, envv []string) error {
	cmd := buildReplacementCmd(launchPath, argv, envv)
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	return nil
}
