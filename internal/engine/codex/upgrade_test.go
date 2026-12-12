package codex

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestUpgradeCLIVerifiesActiveBinary(t *testing.T) {
	for _, version := range []string{"0.177.1", "", "invalid", "0.177.3"} {
		t.Run(version, func(t *testing.T) {
			prefix := t.TempDir()
			installed := false
			c := &Client{NPMRegistry: "invalid://offline"}
			c.RunUpdateCmd = func(_ context.Context, _ time.Duration, _ string, args ...string) (string, error) {
				switch strings.Join(args, " ") {
				case "--version":
					if installed {
						return version, nil
					}
					return "codex-cli 0.177.1", nil
				case "config get prefix":
					return prefix, nil
				case "view @openai/codex version":
					return "0.177.3", nil
				case "install -g @openai/codex@0.177.3 --no-fund --no-audit":
					installed = true
					return "", nil
				}
				return "", errors.New("unexpected command")
			}
			res, err := c.UpgradeCLI(t.Context())
			want := version == "0.177.3"
			if !installed || (err == nil) != want || res.Changed != want {
				t.Fatalf("installed=%v, changed=%v, err=%v", installed, res.Changed, err)
			}
		})
	}
}
