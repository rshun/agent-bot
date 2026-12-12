package grok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/procutil"
)

const (
	// DefaultReleaseChannelBaseURL is the official xAI Grok CLI channel pointer base URL.
	DefaultReleaseChannelBaseURL = "https://storage.googleapis.com/grok-build-public-artifacts/cli"
	maxChannelPointerBytes       = 4 << 10
)

var allowedChannelPointerHosts = map[string]bool{
	"storage.googleapis.com": true,
	"x.ai":                   true,
	"grok.com":               true,
}

type grokUpdateCheckJSON struct {
	CurrentVersion  string  `json:"currentVersion"`
	LatestVersion   *string `json:"latestVersion"`
	UpdateAvailable *bool   `json:"updateAvailable"`
	Channel         string  `json:"channel"`
	Error           *string `json:"error"`
}

func (c *Client) releaseChannelBase() string {
	if u := strings.TrimSpace(c.ReleaseChannelBaseURL); u != "" {
		return strings.TrimRight(u, "/")
	}
	return DefaultReleaseChannelBaseURL
}

func (c *Client) updateHTTPClient(timeout time.Duration) *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: timeout}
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
// permissions, and remote latest release (via `grok update --check --json` with
// official GCS channel pointer fallback).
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

	latest, updateAvail, checkErr := c.fetchLatestCLIVersion(ctx, st.Current)
	if checkErr != nil {
		st.Error = RedactSensitive(checkErr.Error())
		return st
	}
	st.Latest = latest
	st.UpdateAvailable = updateAvail
	return st
}

// UpgradeCLI implements engine.CLIUpgrader using Grok CLI's built-in `grok update`
// when a newer version is actually available.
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

func (c *Client) fetchLatestCLIVersion(ctx context.Context, current string) (latest string, updateAvail bool, err error) {
	channel := "stable"
	var cliCheckErr error

	rawOut, cmdErr := c.execUpdateCmd(ctx, 15*time.Second, c.bin(), "update", "--check", "--json")
	if parsed, ok := parseUpdateCheckJSON(rawOut); ok {
		if ch := normalizeReleaseChannel(parsed.Channel); ch != "" {
			channel = ch
		}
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
				return normLatest, *parsed.UpdateAvailable && !sameCLIVersion(normLatest, current), nil
			}
			if cmp, cmpOK := engine.CompareSemver(normLatest, current); cmpOK {
				return normLatest, cmp > 0, nil
			}
			return normLatest, !sameCLIVersion(normLatest, current), nil
		}
		if parsedErr != "" {
			cliCheckErr = errors.New(firstLine(RedactSensitive(parsedErr)))
		}
	}
	if cliCheckErr == nil && cmdErr != nil {
		cliCheckErr = cmdErr
	}

	fallbackVer, fbErr := c.fetchChannelPointerVersion(ctx, channel)
	if fbErr == nil {
		avail := false
		if channel != "stable" || engine.IsStable(fallbackVer) {
			if cmp, cmpOK := engine.CompareSemver(fallbackVer, current); cmpOK && cmp > 0 {
				avail = true
			}
		}
		return fallbackVer, avail, nil
	}

	if cliCheckErr != nil && !isUnsupportedUpdateCheckFlag(cliCheckErr.Error()) {
		return "", false, fmt.Errorf("查询 Grok CLI 最新版本失败：%s", RedactSensitive(cliCheckErr.Error()))
	}
	return "", false, fbErr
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

func normalizeReleaseChannel(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "alpha":
		return "alpha"
	case "stable":
		return "stable"
	default:
		return ""
	}
}

func isUnsupportedUpdateCheckFlag(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "unexpected argument") ||
		strings.Contains(lower, "unknown option") ||
		strings.Contains(lower, "unknown flag") ||
		strings.Contains(lower, "unrecognized option") ||
		strings.Contains(lower, "flag provided but not defined")
}

func (c *Client) fetchChannelPointerVersion(ctx context.Context, channel string) (string, error) {
	if channel == "" {
		channel = "stable"
	}
	endpoint := fmt.Sprintf("%s/%s", c.releaseChannelBase(), channel)
	if err := c.validateChannelPointerURL(endpoint); err != nil {
		return "", err
	}

	reqCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "text/plain")
	req.Header.Set("User-Agent", "agent-bot-upgrader")

	resp, err := c.updateHTTPClient(12 * time.Second).Do(req)
	if err != nil {
		return "", fmt.Errorf("查询 Grok CLI 最新版本失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("查询 Grok CLI 最新版本失败（HTTP %d）", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxChannelPointerBytes))
	if err != nil {
		return "", fmt.Errorf("读取 Grok CLI 版本清单失败：%w", err)
	}
	sem, ok := engine.ParseSemver(firstLine(string(body)))
	if !ok {
		return "", fmt.Errorf("Grok CLI 渠道清单返回了无效版本号：%q", firstLine(string(body)))
	}
	return sem.String(), nil
}

func (c *Client) validateChannelPointerURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return errors.New("非法的 Grok CLI 版本查询地址")
	}
	if c.AllowInsecureHTTP && u.Scheme == "http" {
		host := strings.ToLower(u.Hostname())
		if host == "127.0.0.1" || host == "localhost" || host == "::1" {
			return nil
		}
	}
	if u.Scheme != "https" {
		return fmt.Errorf("拒绝非 HTTPS 版本查询地址 (%s)", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if !allowedChannelPointerHosts[host] {
		return fmt.Errorf("版本查询域名 %q 不在 Grok CLI 官方白名单内", host)
	}
	return nil
}
