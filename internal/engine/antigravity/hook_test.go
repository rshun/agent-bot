package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rshun/agent-bot/internal/actions"
)

func TestEnsureWorkspaceHooksAndRules(t *testing.T) {
	ws := t.TempDir()
	botBin := filepath.Join(t.TempDir(), "agent-bot")

	if err := EnsureWorkspaceHooks(ws, botBin); err != nil {
		t.Fatalf("EnsureWorkspaceHooks: %v", err)
	}
	hooksPath := filepath.Join(ws, ".agents", "hooks.json")
	rawHooks, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawHooks), managedHookName) || !strings.Contains(string(rawHooks), "agy-hook") {
		t.Fatalf("unexpected hooks.json:\n%s", rawHooks)
	}

	// Refuse overwriting user-managed hooks.json.
	manualHooks := `{"custom-hook":{"PreToolUse":[]}}`
	if err := os.WriteFile(hooksPath, []byte(manualHooks), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureWorkspaceHooks(ws, botBin); !errors.Is(err, ErrUnmanagedConfig) {
		t.Fatalf("expected ErrUnmanagedConfig for manual hooks, got %v", err)
	}

	if err := EnsureWorkspaceRules(ws); err != nil {
		t.Fatalf("EnsureWorkspaceRules: %v", err)
	}
	rulesPath := filepath.Join(ws, ".agents", "GEMINI.md")
	rawRules, err := os.ReadFile(rulesPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(rawRules), managedRulesHead+"\n") || !strings.Contains(string(rawRules), "/dir add rw") {
		t.Fatalf("unexpected GEMINI.md:\n%s", rawRules)
	}
}

func runHookCase(t *testing.T, policyJSON string, payload string) hookOutput {
	t.Helper()
	var out bytes.Buffer
	if err := RunPreToolHook(strings.NewReader(payload), &out, policyJSON); err != nil {
		t.Fatalf("RunPreToolHook: %v", err)
	}
	var dec hookOutput
	if err := json.Unmarshal(out.Bytes(), &dec); err != nil {
		t.Fatalf("unmarshal hook output %q: %v", out.String(), err)
	}
	return dec
}

func TestRunPreToolHookDecisions(t *testing.T) {
	ws := t.TempDir()
	rwDir := filepath.Join(ws, "allowed")
	if err := os.MkdirAll(rwDir, 0o750); err != nil {
		t.Fatal(err)
	}
	deniedEnv := filepath.Join(ws, ".env")

	policyBytes, _ := json.Marshal(TurnPolicy{
		ShellTools: false,
		WebSearch:  false,
		WriteDirs:  []string{rwDir},
		DenyPaths:  []string{"**/.env", "**/*.pem"},
	})
	pol := string(policyBytes)

	// Missing policy fails closed.
	if dec := runHookCase(t, "", `{"toolCall":{"name":"view_file","args":{"AbsolutePath":"/tmp/a"}}}`); dec.Decision != "deny" {
		t.Fatalf("missing policy should deny, got %#v", dec)
	}

	// Shell denied when ShellTools=false.
	if dec := runHookCase(t, pol, `{"toolCall":{"name":"run_command","args":{"CommandLine":"ls"}}}`); dec.Decision != "deny" || !strings.Contains(dec.Reason, "/shell on") {
		t.Fatalf("shell should deny with /shell on hint, got %#v", dec)
	}

	// Web search denied when WebSearch=false.
	if dec := runHookCase(t, pol, `{"toolCall":{"name":"search_web","args":{"query":"news"}}}`); dec.Decision != "deny" {
		t.Fatalf("search_web should deny, got %#v", dec)
	}

	// Write inside WriteDirs approved.
	okWrite, _ := json.Marshal(map[string]any{
		"toolCall": map[string]any{
			"name": "write_to_file",
			"args": map[string]any{"TargetFile": filepath.Join(rwDir, "out.txt")},
		},
	})
	if dec := runHookCase(t, pol, string(okWrite)); dec.Decision != "auto_approve" {
		t.Fatalf("write inside WriteDirs should auto_approve, got %#v", dec)
	}

	// Write outside WriteDirs denied with /dir hint and never /auth on.
	badWrite, _ := json.Marshal(map[string]any{
		"toolCall": map[string]any{
			"name": "write_to_file",
			"args": map[string]any{"TargetFile": filepath.Join(ws, "outside.txt")},
		},
	})
	if dec := runHookCase(t, pol, string(badWrite)); dec.Decision != "deny" || !strings.Contains(dec.Reason, "/dir add rw") {
		t.Fatalf("outside write should deny with /dir hint, got %#v", dec)
	}

	// Denied pattern (.env) blocked on both read and write.
	envRead, _ := json.Marshal(map[string]any{
		"toolCall": map[string]any{
			"name": "view_file",
			"args": map[string]any{"AbsolutePath": deniedEnv},
		},
	})
	if dec := runHookCase(t, pol, string(envRead)); dec.Decision != "deny" {
		t.Fatalf(".env read should deny, got %#v", dec)
	}

	// JSONSchemaOnly blocks all tools.
	schemaPol, _ := json.Marshal(TurnPolicy{JSONSchemaOnly: true, ShellTools: true, WebSearch: true})
	if dec := runHookCase(t, string(schemaPol), `{"toolCall":{"name":"view_file","args":{"AbsolutePath":"/tmp/a"}}}`); dec.Decision != "deny" {
		t.Fatalf("JSONSchemaOnly should deny all tools, got %#v", dec)
	}

	// Interactive question prompts must be denied in headless/background mode so CLI turns never hang waiting for TTY input.
	if dec := runHookCase(t, pol, `{"toolCall":{"name":"ask_question","args":{"questions":[]}}}`); dec.Decision != "deny" {
		t.Fatalf("ask_question must be denied in headless mode, got %#v", dec)
	}
}

func TestRunPreToolHookInteractiveApproval(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ws := t.TempDir()
	rwDir := filepath.Join(ws, "allowed")
	_ = os.MkdirAll(rwDir, 0o750)
	outsideFile := filepath.Join(ws, "outside.txt")
	deniedEnv := filepath.Join(ws, ".env")

	srv, err := actions.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ctx) }()
	defer srv.Close()

	var approveNext bool
	var lastReq actions.ApprovalRequest
	turn := &actions.Turn{
		Approve: func(_ context.Context, req actions.ApprovalRequest) (actions.ApprovalDecision, error) {
			lastReq = req
			if approveNext {
				return actions.ApprovalDecision{Allowed: true, Scope: "once"}, nil
			}
			return actions.ApprovalDecision{Allowed: false, Scope: "deny", Reason: "用户拒绝执行"}, nil
		},
	}
	tokEnv, end := srv.Begin(turn)
	defer end()
	_, tok, _ := strings.Cut(tokEnv, "=")

	polBytes, _ := json.Marshal(TurnPolicy{
		ShellTools: true,
		WriteDirs:  []string{rwDir},
		DenyPaths:  []string{"**/.env"},
	})
	pol := string(polBytes)

	evalWithServer := func(payload string) hookOutput {
		var out bytes.Buffer
		if err := RunPreToolHookWithApproval(ctx, strings.NewReader(payload), &out, pol, srv.ApprovalURL(), tok); err != nil {
			t.Fatalf("RunPreToolHookWithApproval: %v", err)
		}
		var dec hookOutput
		if err := json.Unmarshal(out.Bytes(), &dec); err != nil {
			t.Fatal(err)
		}
		return dec
	}

	// 1. High-risk `git push` denied when user clicks Reject, approved when user clicks Allow.
	approveNext = false
	if dec := evalWithServer(`{"toolCall":{"name":"run_command","args":{"CommandLine":"git push origin feat/x"}}}`); dec.Decision != "deny" || lastReq.Rule != "git_push" {
		t.Fatalf("expected denied git push, got dec=%#v req=%#v", dec, lastReq)
	}
	approveNext = true
	if dec := evalWithServer(`{"toolCall":{"name":"run_command","args":{"CommandLine":"git push origin feat/x"}}}`); dec.Decision != "auto_approve" {
		t.Fatalf("expected approved git push, got %#v", dec)
	}

	// 2. Out-of-scope file write approved via chat button, whereas protected `.env` NEVER asks approval and ALWAYS denies!
	outsidePayload, _ := json.Marshal(map[string]any{
		"toolCall": map[string]any{"name": "write_file", "args": map[string]any{"Path": outsideFile}},
	})
	approveNext = true
	if dec := evalWithServer(string(outsidePayload)); dec.Decision != "auto_approve" || lastReq.Kind != "file_write" {
		t.Fatalf("expected outside write approved after button click, got dec=%#v req=%#v", dec, lastReq)
	}

	lastReq = actions.ApprovalRequest{}
	envWritePayload, _ := json.Marshal(map[string]any{
		"toolCall": map[string]any{"name": "write_file", "args": map[string]any{"Path": deniedEnv}},
	})
	if dec := evalWithServer(string(envWritePayload)); dec.Decision != "deny" || lastReq.Kind != "" {
		t.Fatalf("protected .env write must deny immediately without prompting user, got dec=%#v req=%#v", dec, lastReq)
	}
}
