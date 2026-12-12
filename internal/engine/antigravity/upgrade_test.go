package antigravity

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckAndUpgradeCLIOfficialUpdateCommand(t *testing.T) {
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "agy")
	if err := os.WriteFile(binPath, []byte("fake-agy"), 0o755); err != nil {
		t.Fatal(err)
	}

	curVer := "agy 1.5.18"
	updateCalled := false
	c := &Client{
		Bin:  binPath,
		GOOS: "linux",
		RunUpdateCmd: func(_ context.Context, _ time.Duration, _ string, args ...string) (string, error) {
			switch strings.Join(args, " ") {
			case "--version":
				return curVer, nil
			case "update":
				updateCalled = true
				curVer = "agy 1.6.0"
				return "Updated agy to 1.6.0", nil
			default:
				return "", errors.New("unexpected command")
			}
		},
	}

	st := c.CheckCLIUpgrade(context.Background())
	if st.Error != "" || !st.DirectUpdateReady || !st.Writable || st.Current != "1.5.18" {
		t.Fatalf("unexpected CLIStatus: %#v", st)
	}

	res, err := c.UpgradeCLI(context.Background())
	if err != nil {
		t.Fatalf("UpgradeCLI: %v", err)
	}
	if !updateCalled || !res.Changed || res.OldVersion != "1.5.18" || res.NewVersion != "1.6.0" {
		t.Fatalf("unexpected CLIUpgradeResult: %#v (updateCalled=%v)", res, updateCalled)
	}
}

func TestUpgradeCLIVerifiesAgyVersion(t *testing.T) {
	for _, version := range []string{"1.5.18", "1.5.17", "", "invalid"} {
		t.Run(version, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "agy")
			if err := os.WriteFile(bin, []byte("fake"), 0o600); err != nil {
				t.Fatal(err)
			}
			updated := false
			c := &Client{Bin: bin}
			c.RunUpdateCmd = func(_ context.Context, _ time.Duration, _ string, args ...string) (string, error) {
				switch strings.Join(args, " ") {
				case "--version":
					if !updated {
						return "agy 1.5.18", nil
					}
					if version == "" {
						return "", errors.New("read failed")
					}
					return version, nil
				case "update":
					updated = true
					return "", nil
				}
				return "", errors.New("unexpected command")
			}
			res, err := c.UpgradeCLI(t.Context())
			if !updated || (err == nil) != (version == "1.5.18") || res.Changed {
				t.Fatalf("updated=%v, changed=%v, err=%v", updated, res.Changed, err)
			}
		})
	}
}
