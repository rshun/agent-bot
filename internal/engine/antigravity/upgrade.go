package antigravity

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/procutil"
)

func (c *Client) goos() string {
	if v := strings.ToLower(strings.TrimSpace(c.GOOS)); v != "" {
		return v
	}
	return runtime.GOOS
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

// CheckCLIUpgrade inspects the installed Antigravity CLI version and directory write
// permissions, preparing official `agy update` execution without hitting undocumented internal hosts.
func (c *Client) CheckCLIUpgrade(ctx context.Context) engine.CLIStatus {
	var st engine.CLIStatus
	rawOut, err := c.execUpdateCmd(ctx, 10*time.Second, c.bin(), "--version")
	if err != nil {
		st.Error = "读取本地 Antigravity CLI 版本失败：" + RedactSensitive(err.Error())
		return st
	}
	line := firstLine(rawOut)
	if sem, ok := engine.ParseSemver(line); ok {
		st.Current = sem.String()
	} else {
		st.Current = line
	}

	targetPath, wErr := c.checkCLIWritable()
	st.Path = targetPath
	if wErr == nil {
		st.Writable = true
		st.DirectUpdateReady = true
	} else {
		st.WriteHint = cliWriteHint(c.goos(), targetPath, wErr)
	}
	return st
}

// UpgradeCLI upgrades the Antigravity CLI strictly via the official `agy update` command.
func (c *Client) UpgradeCLI(ctx context.Context) (engine.CLIUpgradeResult, error) {
	st := c.CheckCLIUpgrade(ctx)
	if st.Error != "" {
		return engine.CLIUpgradeResult{}, errors.New(st.Error)
	}
	if !st.Writable {
		return engine.CLIUpgradeResult{TargetPath: st.Path}, errors.New(st.WriteHint)
	}

	out, err := c.execUpdateCmd(ctx, 3*time.Minute, c.bin(), "update")
	if err != nil {
		return engine.CLIUpgradeResult{
			OldVersion: st.Current,
			NewVersion: st.Current,
			TargetPath: st.Path,
		}, fmt.Errorf("执行 agy update 失败：%s", RedactSensitive(err.Error()))
	}

	newVer, verErr := c.readCurrentVersion(ctx)
	if verErr != nil {
		return engine.CLIUpgradeResult{}, fmt.Errorf("agy update 后版本读取失败：%s", RedactSensitive(verErr.Error()))
	}
	cmp, ok := engine.CompareSemver(newVer, st.Current)
	if !ok || cmp < 0 {
		return engine.CLIUpgradeResult{}, errors.New("agy update 后版本无法验证或低于原版本，请检查 AGY_BIN")
	}
	changed := cmp > 0
	return engine.CLIUpgradeResult{
		Changed:    changed,
		OldVersion: st.Current,
		NewVersion: newVer,
		TargetPath: st.Path,
		Output:     RedactSensitive(out),
	}, nil
}

func (c *Client) readCurrentVersion(ctx context.Context) (string, error) {
	out, err := c.execUpdateCmd(ctx, 10*time.Second, c.bin(), "--version")
	if err != nil {
		return "", err
	}
	line := firstLine(out)
	if sem, ok := engine.ParseSemver(line); ok {
		return sem.String(), nil
	}
	return line, nil
}

func (c *Client) checkCLIWritable() (string, error) {
	bin := c.bin()
	var resolved string
	if filepath.IsAbs(bin) {
		if info, statErr := os.Stat(bin); statErr == nil && !info.IsDir() {
			resolved = bin
		}
	}
	if resolved == "" {
		var err error
		resolved, err = exec.LookPath(bin)
		if err != nil {
			return bin, err
		}
	}
	if abs, absErr := filepath.Abs(resolved); absErr == nil && abs != "" {
		resolved = abs
	}
	if real, symErr := filepath.EvalSymlinks(resolved); symErr == nil && real != "" {
		resolved = real
	}
	dir := filepath.Dir(resolved)
	f, err := os.CreateTemp(dir, ".agent-bot-agycheck-*")
	if err != nil {
		return resolved, err
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return resolved, nil
}

func cliWriteHint(goos, targetPath string, err error) string {
	dir := filepath.Dir(targetPath)
	if dir == "" || dir == "." {
		return err.Error()
	}
	if goos == "windows" {
		return fmt.Sprintf("Antigravity CLI 所在目录 (%s) 当前无写入权限，请在终端运行 agy update 或重装到用户目录。", dir)
	}
	return fmt.Sprintf(
		"Antigravity CLI 所在目录 (%s) 当前运行用户无写入权限。\n"+
			"建议将该用户下的 agy 安装到 ~/.local/bin（curl -fsSL https://antigravity.google/cli/install.sh | bash），即可免 root 执行官方升级。",
		dir,
	)
}
