//go:build windows

package upgrade

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestWindowsRestartHelperProcess(t *testing.T) {
	switch os.Getenv("AGENT_BOT_TEST_RESTART_MODE") {
	case "crash":
		os.Exit(1)
	case "early_exit_zero":
		os.Exit(0)
	case "healthy_daemon":
		time.Sleep(600 * time.Millisecond)
		os.Exit(0)
	}
}

func TestRestartProcessDetectsEarlyCrashAndAllowsHealthyDaemon(t *testing.T) {
	if isUsableStdFile(nil) {
		t.Fatal("expected nil *os.File to report unusable")
	}

	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	argv := []string{selfExe, "-test.run=^TestWindowsRestartHelperProcess$"}
	baseEnv := os.Environ()

	// 1. Immediate startup failure (e.g. fatal config error) must return an error so caller rolls back.
	crashEnv := append(append([]string{}, baseEnv...), "AGENT_BOT_TEST_RESTART_MODE=crash")
	if err := restartProcessWithVerifyWindow(selfExe, argv, crashEnv, 350*time.Millisecond); err == nil || !strings.Contains(err.Error(), "异常退出") {
		t.Fatalf("expected immediate crash error, got: %v", err)
	}

	// 2. Unexpected immediate exit 0 for a daemon handover must also report an error.
	zeroEnv := append(append([]string{}, baseEnv...), "AGENT_BOT_TEST_RESTART_MODE=early_exit_zero")
	if err := restartProcessWithVerifyWindow(selfExe, argv, zeroEnv, 350*time.Millisecond); err == nil || !strings.Contains(err.Error(), "意外退出") {
		t.Fatalf("expected immediate exit-0 error, got: %v", err)
	}

	// 3. Healthy replacement daemon staying alive past verifyWindow succeeds cleanly.
	healthyEnv := append(append([]string{}, baseEnv...), "AGENT_BOT_TEST_RESTART_MODE=healthy_daemon")
	if err := restartProcessWithVerifyWindow(selfExe, argv, healthyEnv, 150*time.Millisecond); err != nil {
		t.Fatalf("expected healthy daemon handover to succeed, got: %v", err)
	}
}
