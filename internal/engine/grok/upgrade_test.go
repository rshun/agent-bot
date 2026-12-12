package grok

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckCLIUpgradeUpToDateAndUpdateAvailable(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "grok")
	if err := os.WriteFile(binPath, []byte("fake-grok"), 0o755); err != nil {
		t.Fatal(err)
	}

	updateCalled := false
	cLatest := &Client{
		Bin: binPath,
		RunUpdateCmd: func(_ context.Context, _ time.Duration, _ string, args ...string) (string, error) {
			switch strings.Join(args, " ") {
			case "--version":
				return "grok 1.0.104 (c886b8920efa)", nil
			case "update --check --json":
				return `{"currentVersion":"1.0.104","latestVersion":"1.0.104","updateAvailable":false,"installer":"internal","channel":"stable","autoUpdate":null,"error":null}`, nil
			case "update":
				updateCalled = true
				return "Already up to date", nil
			default:
				return "", nil
			}
		},
	}

	st := cLatest.CheckCLIUpgrade(context.Background())
	if st.Error != "" || st.UpdateAvailable || st.DirectUpdateReady || !st.Writable {
		t.Fatalf("expected up-to-date CLIStatus with no update flags, got %#v", st)
	}
	if st.Current != "1.0.104" || st.Latest != "1.0.104" {
		t.Fatalf("expected normalized 1.0.104 versions, got current=%q latest=%q", st.Current, st.Latest)
	}
	noopRes, err := cLatest.UpgradeCLI(context.Background())
	if err != nil {
		t.Fatalf("UpgradeCLI when up to date failed: %v", err)
	}
	if noopRes.Changed || updateCalled || noopRes.OldVersion != "1.0.104" || noopRes.NewVersion != "1.0.104" {
		t.Fatalf("expected no-op UpgradeCLI without invoking `grok update`, res=%#v updateCalled=%v", noopRes, updateCalled)
	}

	curVerOut := "grok 1.0.77 (50ca579fa996)"
	var lifecycle []string
	cOutdated := &Client{
		Bin: binPath,
		RunUpdateCmd: func(_ context.Context, _ time.Duration, _ string, args ...string) (string, error) {
			joined := strings.Join(args, " ")
			switch joined {
			case "--version":
				return curVerOut, nil
			case "update --check --json":
				return `{"currentVersion":"1.0.77","latestVersion":"1.0.104","updateAvailable":true,"installer":"internal","channel":"stable","autoUpdate":null,"error":null}`, nil
			case "leader kill":
				lifecycle = append(lifecycle, "leader_kill")
				return "", nil
			case "update":
				lifecycle = append(lifecycle, "update")
				curVerOut = "grok 1.0.104 (c886b8920efa)"
				return "Successfully updated grok to 1.0.104", nil
			default:
				return "", fmt.Errorf("unexpected command %q", joined)
			}
		},
	}

	stOutdated := cOutdated.CheckCLIUpgrade(context.Background())
	if stOutdated.Error != "" || !stOutdated.UpdateAvailable || stOutdated.DirectUpdateReady {
		t.Fatalf("expected UpdateAvailable=true, got %#v", stOutdated)
	}

	upgRes, err := cOutdated.UpgradeCLI(context.Background())
	if err != nil {
		t.Fatalf("UpgradeCLI failed: %v", err)
	}
	if !upgRes.Changed || upgRes.OldVersion != "1.0.77" || upgRes.NewVersion != "1.0.104" {
		t.Fatalf("unexpected CLIUpgradeResult: %#v", upgRes)
	}
	if strings.Join(lifecycle, ",") != "leader_kill,update,leader_kill" {
		t.Fatalf("unexpected leader lifecycle: %v", lifecycle)
	}
}

func TestCheckCLIUpgradeOfficialDirectUpdateFallbackAndRedaction(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "grok")
	if err := os.WriteFile(binPath, []byte("fake-grok"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Legacy CLI without `--check` marks DirectUpdateReady=true without calling any unofficial remote endpoint.
	c := &Client{
		Bin: binPath,
		RunUpdateCmd: func(_ context.Context, _ time.Duration, _ string, args ...string) (string, error) {
			if strings.Join(args, " ") == "--version" {
				return "grok 1.0.90", nil
			}
			return "", errors.New("error: unexpected argument '--check' found")
		},
	}
	stLegacy := c.CheckCLIUpgrade(context.Background())
	if stLegacy.Error != "" || !stLegacy.DirectUpdateReady || stLegacy.UpdateAvailable {
		t.Fatalf("expected DirectUpdateReady=true for legacy official CLI, got %#v", stLegacy)
	}

	// CLI check returning error redacts secrets cleanly.
	cFail := &Client{
		Bin: binPath,
		RunUpdateCmd: func(_ context.Context, _ time.Duration, _ string, args ...string) (string, error) {
			if strings.Join(args, " ") == "--version" {
				return "grok 1.0.104", nil
			}
			return `{"currentVersion":"1.0.104","latestVersion":null,"updateAvailable":false,"error":"fetch failed token=sk-FakeSecretToken999"}`, nil
		},
	}
	stFail := cFail.CheckCLIUpgrade(context.Background())
	if stFail.Error == "" || strings.Contains(stFail.Error, "FakeSecretToken999") {
		t.Fatalf("expected redacted error when check fails, got %#v", stFail)
	}
}
