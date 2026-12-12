package risk

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/rshun/agent-bot/internal/actions"
)

func TestClassifyShellCommandSafetyAndRisk(t *testing.T) {
	safeCases := []string{
		"git status --short",
		"git diff --cached",
		"git log -n 5 --oneline",
		"git branch --show-current",
		"git switch -c feat/test",
		`git commit -m "docs: explain why rm -rf and git push --force need approval"`,
		`echo "do not run systemctl stop nginx"`,
		"docker ps -a",
		"docker logs my-app",
		"docker compose ps",
		"systemctl status agent-bot",
		"kubectl get pods -n prod",
		"go test -count=1 ./...",
	}
	for _, cmd := range safeCases {
		if m, risky := ClassifyShellCommand(cmd); risky {
			t.Errorf("expected safe command %q NOT to trigger risk prompt, got %+v", cmd, m)
		}
	}

	riskyCases := []struct {
		cmd      string
		wantRule string
	}{
		{"git push origin feat/login", "git_push"},
		{"git -C /srv/repo push -u origin dev", "git_push"},
		{"git push --force origin feat/login", "git_push_force"},
		{"git reset --hard HEAD~1", "git_destructive"},
		{"git clean -fdx", "git_destructive"},
		{"git checkout .", "git_destructive"},
		{"git restore .", "git_destructive"},
		{"git rebase origin/master", "git_rebase"},
		{"cd /tmp/build && rm -rf dist", "file_delete"},
		{"powershell -Command \"Remove-Item -Recurse ./out\"", "file_delete"},
		{"find /var/log/app -name '*.old' -delete", "file_delete"},
		{"docker compose down -v", "docker_risk"},
		{"docker system prune -af", "docker_risk"},
		{"sudo systemctl stop nginx", "system_risk"},
		{"chmod -R 777 /srv/www", "system_risk"},
		{"kubectl -n prod delete pod api-0", "system_risk"},
		{"sh -c 'git status && git push origin head'", "git_push"},
	}
	for _, tc := range riskyCases {
		m, risky := ClassifyShellCommand(tc.cmd)
		if !risky {
			t.Errorf("expected risky command %q to trigger approval (want %s), got safe", tc.cmd, tc.wantRule)
			continue
		}
		if m.Rule != tc.wantRule {
			t.Errorf("command %q: got rule %q, want %q", tc.cmd, m.Rule, tc.wantRule)
		}
	}
}

func TestRunShimBlocksDeniedAndExecutesApproved(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Create a fake "real" git executable in a temp bin directory so we never touch real remotes.
	realBinDir := t.TempDir()
	shimDir := t.TempDir()
	markerFile := filepath.Join(t.TempDir(), "git-executed.txt")

	if runtime.GOOS == "windows" {
		fakeGit := filepath.Join(realBinDir, "git.cmd")
		script := "@echo off\r\necho %* > \"" + markerFile + "\"\r\necho FAKE_GIT_OK %*\r\n"
		if err := os.WriteFile(fakeGit, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	} else {
		fakeGit := filepath.Join(realBinDir, "git")
		script := "#!/bin/sh\necho \"$*\" > \"" + markerFile + "\"\necho \"FAKE_GIT_OK $*\"\n"
		if err := os.WriteFile(fakeGit, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	srv, err := actions.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ctx) }()
	defer srv.Close()

	allowNext := false
	turn := &actions.Turn{
		Approve: func(_ context.Context, req actions.ApprovalRequest) (actions.ApprovalDecision, error) {
			if allowNext {
				return actions.ApprovalDecision{Allowed: true, Scope: "once"}, nil
			}
			return actions.ApprovalDecision{Allowed: false, Scope: "deny", Reason: "用户点击了拒绝"}, nil
		},
	}
	tokEnv, end := srv.Begin(turn)
	defer end()
	_, token, _ := strings.Cut(tokEnv, "=")

	t.Setenv(OrigPathEnv, realBinDir)
	t.Setenv(ShimDirEnv, shimDir)
	t.Setenv(actions.ApprovalURLEnv, srv.ApprovalURL())
	t.Setenv(actions.TokenEnv, token)

	// 1. Safe `git status` executes directly without needing approval (even when allowNext=false).
	var outBuf, errBuf bytes.Buffer
	code := RunShim(ctx, []string{"git", "status"}, strings.NewReader(""), &outBuf, &errBuf)
	if code != 0 || !strings.Contains(outBuf.String(), "FAKE_GIT_OK status") {
		t.Fatalf("expected safe git status to pass through (code=%d out=%q err=%q)", code, outBuf.String(), errBuf.String())
	}

	// 2. Risky `git push` when user clicks Reject -> exit 126 and real binary is NOT invoked!
	outBuf.Reset()
	errBuf.Reset()
	code = RunShim(ctx, []string{"git", "push", "origin", "feat/demo"}, strings.NewReader(""), &outBuf, &errBuf)
	if code != 126 || !strings.Contains(errBuf.String(), "用户点击了拒绝") {
		t.Fatalf("expected denied git push to exit 126 with reason, got code=%d err=%q", code, errBuf.String())
	}
	if data, _ := os.ReadFile(markerFile); strings.Contains(string(data), "push") {
		t.Fatalf("denied git push must NOT invoke underlying binary, marker had: %s", string(data))
	}

	// 3. Risky `git push` when user clicks Approve -> exit 0 and real binary runs!
	allowNext = true
	outBuf.Reset()
	errBuf.Reset()
	code = RunShim(ctx, []string{"git", "push", "origin", "feat/demo"}, strings.NewReader(""), &outBuf, &errBuf)
	if code != 0 || !strings.Contains(outBuf.String(), "FAKE_GIT_OK push origin feat/demo") {
		t.Fatalf("expected approved git push to succeed (code=%d out=%q err=%q)", code, outBuf.String(), errBuf.String())
	}
}
