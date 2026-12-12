package risk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/rshun/agent-bot/internal/actions"
	"github.com/rshun/agent-bot/internal/procutil"
)

const (
	// OrigPathEnv preserves the host PATH without the managed risk-shim directory.
	OrigPathEnv = "AGENTBOT_ORIG_PATH"
	// ShimDirEnv records the managed risk-shim directory so ResolveRealBinary skips it.
	ShimDirEnv = "AGENTBOT_SHIM_DIR"

	shimMarkerPOSIX = "# managed by agent-bot; do not edit"
	shimMarkerWin   = "REM managed by agent-bot; do not edit"
)

// DefaultShimmedBins lists the high-risk CLI binaries wrapped inside `<DATA_DIR>/risk-shims`
// so Codex, Grok, and OpenCode shell commands trigger interactive chat approval on risky subcommands.
var DefaultShimmedBins = []string{
	"git",
	"docker",
	"docker-compose",
	"systemctl",
	"service",
	"kubectl",
	"ufw",
	"iptables",
	"rm",
	"chmod",
	"chown",
}

// EnsureShimDir writes lightweight wrapper scripts into shimDir that route DefaultShimmedBins
// through `<botBin> risk-shim <tool> "$@"`. Existing non-managed files are never overwritten.
func EnsureShimDir(shimDir, botBin string) error {
	shimDir = strings.TrimSpace(shimDir)
	botBin = strings.TrimSpace(botBin)
	if shimDir == "" || botBin == "" {
		return nil
	}
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		return err
	}
	for _, tool := range DefaultShimmedBins {
		if runtime.GOOS == "windows" {
			cmdPath := filepath.Join(shimDir, tool+".cmd")
			content := fmt.Sprintf("@echo off\r\n%s\r\n\"%s\" risk-shim %s %%*\r\nexit /b %%ERRORLEVEL%%\r\n",
				shimMarkerWin, botBin, tool)
			if err := writeManagedShimFile(cmdPath, content, shimMarkerWin, 0o755); err != nil {
				return err
			}
		}
		shPath := filepath.Join(shimDir, tool)
		escapedBin := strings.ReplaceAll(botBin, `'`, `'\''`)
		shContent := fmt.Sprintf("#!/bin/sh\n%s\nexec '%s' risk-shim %s \"$@\"\n",
			shimMarkerPOSIX, escapedBin, tool)
		if err := writeManagedShimFile(shPath, shContent, shimMarkerPOSIX, 0o755); err != nil {
			return err
		}
	}
	return nil
}

func writeManagedShimFile(path, content, marker string, mode os.FileMode) error {
	cur, err := os.ReadFile(path)
	if err == nil {
		if string(cur) == content {
			return nil
		}
		if !strings.Contains(string(cur), marker) {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".shim-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return err
	}
	_ = tmp.Chmod(mode)
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// PrependShimPathEnv returns environment entries (`AGENTBOT_ORIG_PATH`, `AGENTBOT_SHIM_DIR`, `PATH`)
// placing shimDir ahead of basePath without duplicating shimDir across nested runs.
func PrependShimPathEnv(shimDir, basePath string) []string {
	shimDir = strings.TrimSpace(shimDir)
	if shimDir == "" {
		return nil
	}
	cleanShim := cleanPathCompare(shimDir)
	var kept []string
	for _, seg := range filepath.SplitList(basePath) {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		if cleanPathCompare(seg) == cleanShim {
			continue
		}
		kept = append(kept, seg)
	}
	origPath := strings.Join(kept, string(os.PathListSeparator))
	newPath := shimDir
	if origPath != "" {
		newPath = shimDir + string(os.PathListSeparator) + origPath
	}
	return []string{
		OrigPathEnv + "=" + origPath,
		ShimDirEnv + "=" + shimDir,
		"PATH=" + newPath,
	}
}

func cleanPathCompare(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

// ResolveRealBinary locates tool in searchPath while skipping skipShimDir so a shim
// never recursively invokes itself.
func ResolveRealBinary(tool, searchPath, skipShimDir string) (string, error) {
	tool = filepath.Base(strings.TrimSpace(tool))
	if tool == "" || tool == "." {
		return "", errors.New("empty binary name")
	}
	skipClean := ""
	if strings.TrimSpace(skipShimDir) != "" {
		skipClean = cleanPathCompare(skipShimDir)
	}
	var exts []string
	if runtime.GOOS == "windows" {
		exts = []string{"", ".exe", ".cmd", ".bat"}
		if pe := os.Getenv("PATHEXT"); pe != "" {
			for _, e := range strings.Split(pe, ";") {
				e = strings.ToLower(strings.TrimSpace(e))
				if e != "" {
					exts = append(exts, e)
				}
			}
		}
	} else {
		exts = []string{""}
	}

	for _, dir := range filepath.SplitList(searchPath) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		if skipClean != "" && cleanPathCompare(dir) == skipClean {
			continue
		}
		for _, ext := range exts {
			cand := filepath.Join(dir, tool+ext)
			info, err := os.Stat(cand)
			if err != nil || info.IsDir() {
				continue
			}
			if runtime.GOOS != "windows" && (info.Mode()&0o111) == 0 {
				continue
			}
			return cand, nil
		}
	}
	return "", fmt.Errorf("%s: command not found in PATH", tool)
}

func formatCommandDisplay(tool string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, tool)
	for _, a := range args {
		if strings.ContainsAny(a, " \t\n\"'") {
			parts = append(parts, fmt.Sprintf("%q", a))
		} else {
			parts = append(parts, a)
		}
	}
	return strings.Join(parts, " ")
}

// RunShim executes `agent-bot risk-shim <tool> [args...]`:
// safe commands pass directly through to the real binary on AGENTBOT_ORIG_PATH;
// high-risk commands block for interactive chat approval via AGENTBOT_APPROVAL_URL first.
func RunShim(ctx context.Context, shimArgs []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(shimArgs) == 0 {
		fmt.Fprintln(stderr, "agent-bot risk-shim: missing target binary name")
		return 2
	}
	tool := shimArgs[0]
	toolArgs := shimArgs[1:]

	if match, risky := ClassifyExec(tool, toolArgs); risky {
		approvalURL := strings.TrimSpace(os.Getenv(actions.ApprovalURLEnv))
		turnToken := strings.TrimSpace(os.Getenv(actions.TokenEnv))
		cmdDisplay := formatCommandDisplay(tool, toolArgs)
		if approvalURL == "" || turnToken == "" {
			fmt.Fprintf(stderr, "[agent-bot] High-risk operation blocked (%s): interactive chat approval is unavailable.\n", match.Summary)
			return 126
		}
		dec, err := actions.RequestApproval(ctx, approvalURL, turnToken, actions.ApprovalRequest{
			Kind:    "shell",
			Rule:    match.Rule,
			Summary: match.Summary,
			Command: cmdDisplay,
		})
		if err != nil {
			fmt.Fprintf(stderr, "[agent-bot] High-risk operation blocked (%s): approval request failed (%v).\n", match.Summary, err)
			return 126
		}
		if !dec.Allowed {
			reason := strings.TrimSpace(dec.Reason)
			if reason == "" {
				reason = "denied by user in chat"
			}
			fmt.Fprintf(stderr, "[agent-bot] High-risk operation rejected in chat (%s): %s\n", match.Summary, reason)
			return 126
		}
	}

	skipDir := os.Getenv(ShimDirEnv)
	origPath := os.Getenv(OrigPathEnv)
	if origPath == "" {
		origPath = os.Getenv("PATH")
	}
	realBin, err := ResolveRealBinary(tool, origPath, skipDir)
	if err != nil {
		fmt.Fprintf(stderr, "[agent-bot] %v\n", err)
		return 127
	}

	cmd := exec.CommandContext(ctx, realBin, toolArgs...)
	procutil.HideWindow(cmd)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// Restore clean original PATH so child helpers (e.g. git-remote-https) run directly.
	var childEnv []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(strings.TrimSpace(k), "PATH") {
			continue
		}
		childEnv = append(childEnv, kv)
	}
	childEnv = append(childEnv, "PATH="+origPath)
	cmd.Env = childEnv

	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(stderr, "[agent-bot] exec %s failed: %v\n", realBin, err)
		return 1
	}
	return 0
}
