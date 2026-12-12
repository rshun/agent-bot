package opencode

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
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/procutil"
)

const (
	DefaultNPMRegistry   = "https://registry.npmjs.org"
	OpenCodeV2NPMPackage = "@opencode/cli"
	OpenCodeV1NPMPackage = "opencode-ai"
	maxNPMMetaBytes      = 2 << 20 // 2 MiB
)

func (c *Client) npmBin() string {
	if b := strings.TrimSpace(c.NPMBin); b != "" {
		return b
	}
	return "npm"
}

func (c *Client) npmRegistry() string {
	if u := strings.TrimSpace(c.NPMRegistry); u != "" {
		return strings.TrimRight(u, "/")
	}
	return DefaultNPMRegistry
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
	cmd.Env = engine.ScrubbedEnv()
	cmd.Stdin = nil

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	combined := strings.TrimSpace(stdout.String())
	errText := strings.TrimSpace(stderr.String())
	if err != nil {
		if runCtx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("命令执行超时 (%s)", timeout)
		}
		if errText != "" {
			return "", fmt.Errorf("%s", firstLine(errText))
		}
		if combined != "" {
			return "", fmt.Errorf("%s", firstLine(combined))
		}
		return "", err
	}
	if combined != "" {
		return combined, nil
	}
	return errText, nil
}

func npmPackageForVersion(current string) string {
	if sem, ok := engine.ParseSemver(current); ok && sem.Major == 1 {
		return OpenCodeV1NPMPackage
	}
	return OpenCodeV2NPMPackage
}

// CheckCLIUpgrade inspects the installed OpenCode CLI version, write permissions, and latest npm version
// (or falls back to OpenCode's built-in `opencode upgrade` when installed standalone without npm).
func (c *Client) CheckCLIUpgrade(ctx context.Context) engine.CLIStatus {
	var st engine.CLIStatus
	rawOut, err := c.execUpdateCmd(ctx, 10*time.Second, c.bin(), "--version")
	if err != nil {
		st.Error = "读取本地 OpenCode CLI 版本失败：" + RedactSensitive(err.Error())
		return st
	}
	line := firstLine(rawOut)
	if sem, ok := engine.ParseSemver(line); ok {
		st.Current = sem.String()
	} else {
		st.Current = line
	}

	pkgName := npmPackageForVersion(st.Current)
	prefix, npmErr := c.checkNPMWritable(ctx, pkgName)
	if npmErr == nil || prefix != "" {
		st.Path = prefix
		if npmErr == nil {
			st.Writable = true
		} else {
			st.WriteHint = npmWriteHint(prefix, npmErr)
		}

		latest, fetchErr := c.fetchLatestCLIVersion(ctx, pkgName)
		if fetchErr != nil {
			st.Error = RedactSensitive(fetchErr.Error())
			return st
		}
		st.Latest = latest
		if engine.IsStable(st.Latest) {
			if cmp, ok := engine.CompareSemver(st.Latest, st.Current); ok && cmp > 0 {
				st.UpdateAvailable = true
			}
		}
		return st
	}

	// Fallback for standalone installations (e.g. `~/.opencode/bin/opencode` without Node/npm).
	if binPath, lookErr := exec.LookPath(c.bin()); lookErr == nil && binPath != "" {
		st.Path = binPath
		if probeWritableDir(filepath.Dir(binPath)) == nil {
			st.Writable = true
			st.DirectUpdateReady = true
		} else {
			st.WriteHint = standaloneWriteHint(binPath)
		}
		return st
	}

	st.Error = RedactSensitive(npmErr.Error())
	return st
}

// UpgradeCLI upgrades OpenCode CLI via npm (with `--version` verification and automatic rollback)
// or via `opencode upgrade` for standalone installations.
func (c *Client) UpgradeCLI(ctx context.Context) (engine.CLIUpgradeResult, error) {
	st := c.CheckCLIUpgrade(ctx)
	if st.Error != "" {
		return engine.CLIUpgradeResult{}, errors.New(st.Error)
	}
	if !st.Writable {
		return engine.CLIUpgradeResult{TargetPath: st.Path}, errors.New(st.WriteHint)
	}

	if st.DirectUpdateReady && !st.UpdateAvailable {
		c.ResetLeader(ctx)
		out, err := c.execUpdateCmd(ctx, 5*time.Minute, c.bin(), "upgrade")
		if err != nil {
			return engine.CLIUpgradeResult{TargetPath: st.Path}, fmt.Errorf("执行 opencode upgrade 失败：%s", RedactSensitive(err.Error()))
		}
		verifyOut, verifyErr := c.execUpdateCmd(ctx, 15*time.Second, c.bin(), "--version")
		if verifyErr != nil {
			return engine.CLIUpgradeResult{TargetPath: st.Path}, fmt.Errorf("升级后 OpenCode CLI 自检失败：%s", RedactSensitive(verifyErr.Error()))
		}
		c.ResetLeader(context.Background())
		newVer := firstLine(verifyOut)
		if sem, ok := engine.ParseSemver(newVer); ok {
			newVer = sem.String()
		}
		return engine.CLIUpgradeResult{
			Changed:    newVer != "" && newVer != st.Current,
			OldVersion: st.Current,
			NewVersion: newVer,
			TargetPath: st.Path,
			Output:     firstLine(RedactSensitive(out)),
		}, nil
	}

	if !st.UpdateAvailable {
		return engine.CLIUpgradeResult{
			Changed:    false,
			OldVersion: st.Current,
			NewVersion: st.Current,
			TargetPath: st.Path,
		}, nil
	}

	pkgName := npmPackageForVersion(st.Current)
	c.ResetLeader(ctx)
	targetPkg := fmt.Sprintf("%s@%s", pkgName, st.Latest)
	installArgs := []string{"install", "-g", targetPkg, "--no-fund", "--no-audit"}
	if pkgName == OpenCodeV2NPMPackage {
		installArgs = append(installArgs, "--foreground-scripts")
	}
	if _, err := c.execUpdateCmd(ctx, 5*time.Minute, c.npmBin(), installArgs...); err != nil {
		return engine.CLIUpgradeResult{TargetPath: st.Path}, fmt.Errorf("执行 npm 升级失败：%s", RedactSensitive(err.Error()))
	}

	verifyOut, verifyErr := c.execUpdateCmd(ctx, 15*time.Second, c.bin(), "--version")
	if verifyErr != nil {
		rollbackMsg := "未找到可回滚的旧版本号"
		if oldSem, ok := engine.ParseSemver(st.Current); ok {
			oldPkg := fmt.Sprintf("%s@%s", pkgName, oldSem.String())
			if _, rbErr := c.execUpdateCmd(ctx, 5*time.Minute, c.npmBin(), "install", "-g", oldPkg, "--no-fund", "--no-audit"); rbErr == nil {
				rollbackMsg = "已自动回滚至 " + oldSem.String()
			} else {
				rollbackMsg = "自动回滚失败：" + RedactSensitive(rbErr.Error())
			}
		}
		return engine.CLIUpgradeResult{TargetPath: st.Path}, fmt.Errorf("升级后 OpenCode CLI 自检失败（%s），%s", RedactSensitive(verifyErr.Error()), rollbackMsg)
	}

	c.ResetLeader(context.Background())
	newVer := firstLine(verifyOut)
	if sem, ok := engine.ParseSemver(newVer); ok {
		newVer = sem.String()
	}
	if newVer == "" {
		newVer = st.Latest
	}
	return engine.CLIUpgradeResult{
		Changed:    true,
		OldVersion: st.Current,
		NewVersion: newVer,
		TargetPath: st.Path,
	}, nil
}

func (c *Client) fetchLatestCLIVersion(ctx context.Context, pkgName string) (string, error) {
	escapedPkg := strings.ReplaceAll(url.PathEscape(pkgName), "/", "%2f")
	regURL := fmt.Sprintf("%s/%s/latest", c.npmRegistry(), escapedPkg)
	reqCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodGet, regURL, nil)
	if reqErr == nil {
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "agent-bot-upgrader")
		if resp, doErr := c.updateHTTPClient(12 * time.Second).Do(req); doErr == nil {
			defer resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				if body, rErr := io.ReadAll(io.LimitReader(resp.Body, maxNPMMetaBytes)); rErr == nil {
					var meta struct {
						Version string `json:"version"`
					}
					if json.Unmarshal(body, &meta) == nil {
						if sem, ok := engine.ParseSemver(meta.Version); ok {
							return sem.String(), nil
						}
					}
				}
			}
		}
	}

	out, err := c.execUpdateCmd(ctx, 20*time.Second, c.npmBin(), "view", pkgName, "version")
	if err != nil {
		return "", fmt.Errorf("查询 npm 最新版本失败：%s", RedactSensitive(err.Error()))
	}
	if sem, ok := engine.ParseSemver(firstLine(out)); ok {
		return sem.String(), nil
	}
	return "", fmt.Errorf("npm 返回了无法解析的版本号：%q", firstLine(out))
}

func (c *Client) checkNPMWritable(ctx context.Context, pkgName string) (string, error) {
	out, err := c.execUpdateCmd(ctx, 10*time.Second, c.npmBin(), "config", "get", "prefix")
	if err != nil {
		return "", fmt.Errorf("无法执行 npm（请确认已安装 Node.js/npm 或使用独立二进制安装 OpenCode）：%s", RedactSensitive(err.Error()))
	}
	prefix := firstLine(out)
	if prefix == "" || prefix == "undefined" {
		return "", errors.New("npm config get prefix 返回空路径")
	}

	pkgParts := strings.Split(pkgName, "/")
	var dirs []string
	if runtime.GOOS == "windows" {
		pkgDir := filepath.Join(append([]string{prefix, "node_modules"}, pkgParts...)...)
		dirs = []string{prefix, filepath.Join(prefix, "node_modules"), pkgDir}
	} else {
		pkgDir := filepath.Join(append([]string{prefix, "lib", "node_modules"}, pkgParts...)...)
		dirs = []string{
			prefix,
			filepath.Join(prefix, "bin"),
			filepath.Join(prefix, "lib"),
			filepath.Join(prefix, "lib", "node_modules"),
			pkgDir,
		}
	}
	checked := 0
	for _, d := range dirs {
		info, statErr := os.Stat(d)
		if statErr != nil || !info.IsDir() {
			continue
		}
		checked++
		if wErr := probeWritableDir(d); wErr != nil {
			return prefix, wErr
		}
	}
	if checked == 0 {
		parent := filepath.Dir(prefix)
		if wErr := probeWritableDir(parent); wErr != nil {
			return prefix, wErr
		}
	}
	return prefix, nil
}

func probeWritableDir(dir string) error {
	f, err := os.CreateTemp(dir, ".agentbot-writecheck-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}

func npmWriteHint(prefix string, err error) string {
	return fmt.Sprintf(
		"当前用户对 npm 全局目录 %s 无写权限（%v）。建议将该用户下的 npm 全局前缀设为用户自有目录（例如 `mkdir -p ~/.npm-global && npm config set prefix ~/.npm-global && npm i -g @opencode/cli@latest`），即可免 root 零特权升级。",
		prefix, err,
	)
}

func standaloneWriteHint(binPath string) string {
	return fmt.Sprintf(
		"当前用户对 OpenCode 可执行文件目录 %s 无写权限。建议将 OpenCode 安装到当前用户目录（如 `~/.opencode/bin/opencode` 或 `~/.npm-global`），即可免 root 自动升级。",
		filepath.Dir(binPath),
	)
}
