package grok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/procutil"
)

type grokUpdateCheckJSON struct {
	CurrentVersion  string  `json:"currentVersion"`
	LatestVersion   *string `json:"latestVersion"`
	UpdateAvailable *bool   `json:"updateAvailable"`
	Channel         string  `json:"channel"`
	Error           *string `json:"error"`
}

func (c *Client) execUpdateCmd(ctx context.Context, timeout time.Duration, name string, args ...string) (string, error) {
	if c.RunUpdateCmd != nil {
		return c.RunUpdateCmd(ctx, timeout, name, args...)
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, name, args...)
	procutil.HideWindow(cmd)
	cmd.Env = envForCLIUpdate()
	cmd.Stdin = nil
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cmd.Dir = home
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	outStr := strings.TrimSpace(stdout.String())
	errStr := strings.TrimSpace(stderr.String())
	if err != nil {
		if runCtx.Err() == context.DeadlineExceeded {
			return outStr, fmt.Errorf("命令执行超时 (%s)", timeout)
		}
		if errStr != "" {
			return outStr, fmt.Errorf("%s", firstLine(RedactSensitive(errStr)))
		}
		if outStr != "" {
			return outStr, fmt.Errorf("%s", firstLine(RedactSensitive(outStr)))
		}
		return "", err
	}
	if outStr != "" {
		return outStr, nil
	}
	return errStr, nil
}

func (c *Client) readLocalCLIVersion(ctx context.Context) (string, error) {
	if c.RunUpdateCmd != nil {
		out, err := c.execUpdateCmd(ctx, 10*time.Second, c.bin(), "--version")
		if err != nil {
			return "", err
		}
		return normalizeCLIVersion(out), nil
	}
	ver, err := c.Version(ctx)
	if err != nil {
		return "", err
	}
	return normalizeCLIVersion(ver), nil
}

func normalizeCLIVersion(raw string) string {
	line := firstLine(raw)
	if sem, ok := engine.ParseSemver(line); ok {
		return sem.String()
	}
	return line
}

func sameCLIVersion(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if strings.EqualFold(a, b) {
		return true
	}
	if cmp, ok := engine.CompareSemver(a, b); ok {
		return cmp == 0
	}
	return false
}

// CheckCLIUpgrade inspects the installed Grok CLI version, binary directory write
// permissions, and remote latest release strictly via the official `grok update --check --json` command.
func (c *Client) CheckCLIUpgrade(ctx context.Context) engine.CLIStatus {
	var st engine.CLIStatus
	curVer, err := c.readLocalCLIVersion(ctx)
	if err != nil {
		st.Error = "读取本地 Grok CLI 版本失败：" + RedactSensitive(err.Error())
		return st
	}
	st.Current = curVer

	targetPath, pfErr := c.CheckUpdatePreflight()
	st.Path = targetPath
	if pfErr == nil {
		st.Writable = true
	} else {
		st.WriteHint = RedactSensitive(pfErr.Error())
	}

	latest, updateAvail, directReady, checkErr := c.fetchLatestCLIVersion(ctx, st.Current)
	if checkErr != nil {
		st.Error = RedactSensitive(checkErr.Error())
		return st
	}
	st.Latest = latest
	st.UpdateAvailable = updateAvail
	st.DirectUpdateReady = directReady && st.Writable
	return st
}

// UpgradeCLI implements engine.CLIUpgrader using Grok CLI's official built-in `grok update`.
func (c *Client) UpgradeCLI(ctx context.Context) (engine.CLIUpgradeResult, error) {
	st := c.CheckCLIUpgrade(ctx)
	if st.Error != "" {
		return engine.CLIUpgradeResult{TargetPath: st.Path}, errors.New(st.Error)
	}
	if !st.UpdateAvailable && !st.DirectUpdateReady {
		return engine.CLIUpgradeResult{
			Changed:    false,
			OldVersion: st.Current,
			NewVersion: st.Current,
			TargetPath: st.Path,
		}, nil
	}
	if !st.Writable {
		return engine.CLIUpgradeResult{TargetPath: st.Path}, errors.New(st.WriteHint)
	}

	if c.RunUpdateCmd != nil {
		c.ResetLeader(ctx)
		out, err := c.execUpdateCmd(ctx, 3*time.Minute, c.bin(), "update")
		c.ResetLeader(context.Background())
		if err != nil {
			return engine.CLIUpgradeResult{
				OldVersion: st.Current,
				NewVersion: st.Current,
				TargetPath: st.Path,
			}, fmt.Errorf("执行 grok update 失败：%s", RedactSensitive(err.Error()))
		}
		newVer, verErr := c.readLocalCLIVersion(ctx)
		if verErr != nil || newVer == "" {
			newVer = st.Latest
		}
		if newVer == "" {
			newVer = st.Current
		}
		return engine.CLIUpgradeResult{
			Changed:    !sameCLIVersion(st.Current, newVer),
			OldVersion: st.Current,
			NewVersion: newVer,
			TargetPath: st.Path,
			Output:     clipRunes(RedactSensitive(out), 600),
		}, nil
	}

	res, err := c.UpdateCLI(ctx)
	oldVer := normalizeCLIVersion(res.BeforeVersion)
	if oldVer == "" {
		oldVer = st.Current
	}
	newVer := normalizeCLIVersion(res.AfterVersion)
	if newVer == "" {
		newVer = oldVer
	}
	return engine.CLIUpgradeResult{
		Changed:    res.Updated && !sameCLIVersion(oldVer, newVer),
		OldVersion: oldVer,
		NewVersion: newVer,
		TargetPath: res.TargetPath,
		Output:     res.Output,
	}, err
}

func (c *Client) fetchLatestCLIVersion(ctx context.Context, current string) (latest string, updateAvail bool, directReady bool, err error) {
	rawOut, cmdErr := c.execUpdateCmd(ctx, 15*time.Second, c.bin(), "update", "--check", "--json")
	if parsed, ok := parseUpdateCheckJSON(rawOut); ok {
		var parsedErr string
		if parsed.Error != nil {
			parsedErr = strings.TrimSpace(*parsed.Error)
		}
		var parsedLatest string
		if parsed.LatestVersion != nil {
			parsedLatest = strings.TrimSpace(*parsed.LatestVersion)
		}
		if parsedErr == "" && parsedLatest != "" {
			normLatest := normalizeCLIVersion(parsedLatest)
			if parsed.UpdateAvailable != nil {
				return normLatest, *parsed.UpdateAvailable && !sameCLIVersion(normLatest, current), false, nil
			}
			if cmp, cmpOK := engine.CompareSemver(normLatest, current); cmpOK {
				return normLatest, cmp > 0, false, nil
			}
			return normLatest, !sameCLIVersion(normLatest, current), false, nil
		}
		if parsedErr != "" {
			return "", false, false, fmt.Errorf("查询 Grok CLI 最新版本失败：%s", firstLine(RedactSensitive(parsedErr)))
		}
	}
	if cmdErr != nil {
		if isUnsupportedUpdateCheckFlag(cmdErr.Error()) {
			// Older official CLI without `--check` can still run `grok update` directly.
			return "", false, true, nil
		}
		return "", false, false, fmt.Errorf("查询 Grok CLI 最新版本失败：%s", RedactSensitive(cmdErr.Error()))
	}
	return "", false, true, nil
}

func parseUpdateCheckJSON(raw string) (grokUpdateCheckJSON, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return grokUpdateCheckJSON{}, false
	}
	var direct grokUpdateCheckJSON
	if strings.HasPrefix(trimmed, "{") && json.Unmarshal([]byte(trimmed), &direct) == nil {
		if direct.CurrentVersion != "" || direct.LatestVersion != nil || direct.UpdateAvailable != nil || direct.Error != nil {
			return direct, true
		}
	}
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") || !strings.HasSuffix(line, "}") {
			continue
		}
		var item grokUpdateCheckJSON
		if json.Unmarshal([]byte(line), &item) == nil {
			if item.CurrentVersion != "" || item.LatestVersion != nil || item.UpdateAvailable != nil || item.Error != nil {
				return item, true
			}
		}
	}
	return grokUpdateCheckJSON{}, false
}

func isUnsupportedUpdateCheckFlag(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "unexpected argument") ||
		strings.Contains(lower, "unknown option") ||
		strings.Contains(lower, "unknown flag") ||
		strings.Contains(lower, "unrecognized option") ||
		strings.Contains(lower, "flag provided but not defined")
}
