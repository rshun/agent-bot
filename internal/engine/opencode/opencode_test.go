package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rshun/agent-bot/internal/actions"
	"github.com/rshun/agent-bot/internal/engine"
)

func TestParseStreamMultiStepToolsAndUsage(t *testing.T) {
	lines := []string{
		`{"type":"step_start","timestamp":1770612126000,"sessionID":"ses_abc123","part":{"type":"step-start"}}`,
		`{"type":"tool_use","sessionID":"ses_abc123","part":{"type":"tool","callID":"call_1","tool":"bash","state":{"status":"completed","input":{"command":"go test ./..."}}}}`,
		`{"type":"tool_use","sessionID":"ses_abc123","part":{"type":"tool","callID":"call_2","tool":"agentbot_pronounce","state":{"status":"completed","input":{"text":"serendipity"}}}}`,
		`{"type":"tool_use","sessionID":"ses_abc123","part":{"type":"tool","callID":"call_3","tool":"generate_image","state":{"status":"completed","input":{"prompt":"cat"},"output":{"path":"/tmp/media/cat.png"}}}}`,
		`{"type":"step_finish","sessionID":"ses_abc123","part":{"type":"step-finish","reason":"tool-calls","tokens":{"input":120,"output":40,"reasoning":15,"cache":{"read":30,"write":0}}}}`,
		`{"type":"step_start","timestamp":1770612127000,"sessionID":"ses_abc123","part":{"type":"step-start"}}`,
		`{"type":"text","sessionID":"ses_abc123","part":{"id":"prt_1","type":"text","text":"All tests passed."}}`,
		`{"type":"step_finish","sessionID":"ses_abc123","part":{"type":"step-finish","reason":"stop","tokens":{"input":80,"output":25,"reasoning":5,"cache":{"read":70,"write":0}}}}`,
	}

	var tools []string
	res, err := ParseStream(strings.NewReader(strings.Join(lines, "\n")+"\n"), func(tu ToolUse) {
		tools = append(tools, tu.Name)
	})
	if err != nil {
		t.Fatalf("ParseStream error: %v", err)
	}
	if res.SessionID != "ses_abc123" {
		t.Fatalf("SessionID = %q, want ses_abc123", res.SessionID)
	}
	if res.Text != "All tests passed." {
		t.Fatalf("Text = %q, want 'All tests passed.'", res.Text)
	}
	if res.StopReason != "stop" {
		t.Fatalf("StopReason = %q, want stop", res.StopReason)
	}
	wantTools := []string{"bash", "agentbot__pronounce", "generate_image"}
	if !slices.Equal(tools, wantTools) {
		t.Fatalf("tools = %v, want %v", tools, wantTools)
	}
	if len(res.GeneratedImages) != 1 || res.GeneratedImages[0] != filepath.Clean("/tmp/media/cat.png") {
		t.Fatalf("GeneratedImages = %v", res.GeneratedImages)
	}
	if res.Usage == nil || *res.Usage.InputTokens != 200 || *res.Usage.OutputTokens != 65 || *res.Usage.CachedInputTokens != 100 || *res.Usage.ReasoningOutputTokens != 20 {
		t.Fatalf("unexpected usage: %+v", res.Usage)
	}
}

func TestParseStreamStripsIntermediatePreToolStepText(t *testing.T) {
	lines := []string{
		`{"type":"step_start","sessionID":"ses_clean","part":{"type":"step-start"}}`,
		`{"type":"text","sessionID":"ses_clean","part":{"id":"p_pre1","type":"text","text":"我先检索知识库并执行命令排查..."}}`,
		`{"type":"tool_use","sessionID":"ses_clean","part":{"type":"tool","callID":"c1","tool":"bash","state":{"status":"completed","input":{"command":"systemctl status app"}}}}`,
		`{"type":"step_finish","sessionID":"ses_clean","part":{"type":"step-finish","reason":"tool-calls"}}`,
		`{"type":"step_start","sessionID":"ses_clean","part":{"type":"step-start"}}`,
		`{"type":"text","sessionID":"ses_clean","part":{"id":"p_final","type":"text","text":"服务运行正常。"}}`,
		`{"type":"tool_use","sessionID":"ses_clean","part":{"type":"tool","callID":"c2","tool":"agentbot_react","state":{"status":"completed","input":{"emoji":"👍"}}}}`,
		`{"type":"step_finish","sessionID":"ses_clean","part":{"type":"step-finish","reason":"stop"}}`,
	}
	res, err := ParseStream(strings.NewReader(strings.Join(lines, "\n")+"\n"), nil)
	if err != nil {
		t.Fatalf("ParseStream: %v", err)
	}
	if res.Text != "服务运行正常。" {
		t.Fatalf("expected pre-tool narration stripped, got %q", res.Text)
	}
}

func TestParseStreamErrorEventReturnsRunError(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"step_start","sessionID":"ses_err1","part":{"type":"step-start"}}`,
		`{"type":"text","sessionID":"ses_err1","part":{"id":"p1","type":"text","text":"Partial output"}}`,
		`{"type":"error","sessionID":"ses_err1","error":{"name":"ModelNotFoundError","data":{"message":"Model old/retired-v1 not found"}}}`,
	}, "\n")
	_, err := ParseStream(strings.NewReader(stream), nil)
	if err == nil {
		t.Fatal("expected error")
	}
	var re *RunError
	if !errors.As(err, &re) {
		t.Fatalf("expected *RunError, got %T", err)
	}
	if re.SessionID != "ses_err1" || re.PartialText != "Partial output" || !strings.Contains(re.Message, "not found") {
		t.Fatalf("unexpected RunError: %+v", re)
	}
}

func TestExtractStructuredJSON(t *testing.T) {
	fenced := "Here is the JSON:\n```json\n{\n  \"action\": \"add\",\n  \"content\": \"prefer Go\"\n}\n```"
	got := ExtractStructuredJSON(fenced)
	if string(got) != `{"action":"add","content":"prefer Go"}` {
		t.Fatalf("ExtractStructuredJSON = %s", got)
	}
}

func TestParseModelsAndJSONCConfiguredModel(t *testing.T) {
	cfgDir := t.TempDir()
	jsonc := `{
	  // User's preferred default model in JSONC
	  "model": "deepseek/deepseek-v4",
	  "autoupdate": false,
	}`
	if err := os.WriteFile(filepath.Join(cfgDir, "opencode.jsonc"), []byte(jsonc), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgModel := ReadConfiguredModel(cfgDir)
	if cfgModel != "deepseek/deepseek-v4" {
		t.Fatalf("ReadConfiguredModel = %q, want deepseek/deepseek-v4", cfgModel)
	}

	rawCatalog := strings.Join([]string{
		"INFO refreshing catalog",
		"openai/gpt-5.4",
		"deepseek/deepseek-v4",
		"anthropic/claude-sonnet-4-5",
	}, "\n")
	list := ParseModels(rawCatalog, cfgModel)
	if list.Default != "deepseek/deepseek-v4" || list.Current != "deepseek/deepseek-v4" {
		t.Fatalf("unexpected Default/Current: %+v", list)
	}
	if len(list.Names) != 3 {
		t.Fatalf("Names = %v", list.Names)
	}
}

func TestWorkspacePolicyV2AndV1ManagedCompatibility(t *testing.T) {
	ws := t.TempDir()
	pol := TurnPolicy{
		ShellTools: false,
		WebSearch:  false,
		WriteDirs:  []string{"/srv/notes"},
		MediaDir:   "/var/lib/agent-bot/media",
		DenyPaths:  []string{"/etc/agent-bot/opencode.env", "**/.env"},
	}

	if err := EnsureWorkspaceRules(ws); err != nil {
		t.Fatalf("EnsureWorkspaceRules: %v", err)
	}
	if err := EnsureTurnWorkspaceConfig(ws, "/home/opencode/bin/agent-bot", "http://127.0.0.1:43000/mcp", true, pol); err != nil {
		t.Fatalf("EnsureTurnWorkspaceConfig V2: %v", err)
	}
	rawV2, err := os.ReadFile(filepath.Join(ws, "opencode.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !actions.IsManagedOpenCodeConfig(rawV2) {
		t.Fatalf("V2 config should be recognized as managed:\n%s", rawV2)
	}
	if !strings.Contains(string(rawV2), `"codemode": false`) || !strings.Contains(string(rawV2), `"action": "shell"`) {
		t.Fatalf("unexpected V2 config:\n%s", rawV2)
	}

	// Switching to V1 layout on the same managed file also succeeds cleanly.
	if err := EnsureTurnWorkspaceConfig(ws, "/home/opencode/bin/agent-bot", "http://127.0.0.1:43000/mcp", false, pol); err != nil {
		t.Fatalf("EnsureTurnWorkspaceConfig V1: %v", err)
	}
	rawV1, err := os.ReadFile(filepath.Join(ws, "opencode.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !actions.IsManagedOpenCodeConfig(rawV1) || !strings.Contains(string(rawV1), `"bash": "deny"`) {
		t.Fatalf("unexpected V1 config:\n%s", rawV1)
	}
}

func TestMCPManagementV2AndDoctorHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","capabilities":{}}}`))
	}))
	defer srv.Close()

	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "opencode.json")
	// Pre-populate unrelated user fields to ensure MCP mutations preserve them.
	initial := `{"model":"deepseek/deepseek-chat","mcp":{"servers":{}}}`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	c := &Client{
		EngineHome:        cfgDir,
		MCPConfigPath:     cfgPath,
		ForceMajorVersion: 2,
		HTTP:              srv.Client(),
	}
	ctx := context.Background()

	added, err := c.MCPAdd(ctx, []string{"docs", srv.URL, "-H", "X-Test: ok"})
	if err != nil {
		t.Fatalf("MCPAdd: %v", err)
	}
	if added != "docs (http)" {
		t.Fatalf("added = %q", added)
	}

	list, err := c.MCPList(ctx)
	if err != nil || list != "docs" {
		t.Fatalf("MCPList = %q, err = %v", list, err)
	}

	doc, err := c.MCPDoctor(ctx, "docs")
	if err != nil || !strings.Contains(doc, "docs [http]: ok") {
		t.Fatalf("MCPDoctor = %q, err = %v", doc, err)
	}

	if _, err := c.MCPEnable(ctx, "docs", false); err != nil {
		t.Fatalf("MCPEnable(false): %v", err)
	}
	listDisabled, _ := c.MCPList(ctx)
	if listDisabled != "docs (disabled)" {
		t.Fatalf("MCPList after disable = %q", listDisabled)
	}

	if _, err := c.MCPRemove(ctx, "docs"); err != nil {
		t.Fatalf("MCPRemove: %v", err)
	}

	// Verify user's top-level `"model"` setting survived intact.
	finalBytes, _ := os.ReadFile(cfgPath)
	var finalDoc map[string]any
	if err := json.Unmarshal(finalBytes, &finalDoc); err != nil {
		t.Fatal(err)
	}
	if finalDoc["model"] != "deepseek/deepseek-chat" {
		t.Fatalf("user model field lost: %s", finalBytes)
	}
}

func TestCheckAndUpgradeNPMAndRollback(t *testing.T) {
	prefix := t.TempDir()
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/@opencode%2fcli/latest" && r.URL.Path != "/@opencode/cli/latest" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"2.2.6"}`))
	}))
	defer reg.Close()

	installedVer := "2.2.0"
	failVerify := false
	var calls []string

	c := &Client{
		Bin:         "opencode",
		NPMBin:      "npm",
		NPMRegistry: reg.URL,
		HTTP:        reg.Client(),
		RunUpdateCmd: func(_ context.Context, _ time.Duration, name string, args ...string) (string, error) {
			cmdLine := name + " " + strings.Join(args, " ")
			calls = append(calls, cmdLine)
			switch {
			case name == "opencode" && len(args) == 1 && args[0] == "--version":
				if failVerify {
					return "", errors.New("broken binary")
				}
				return "opencode v" + installedVer, nil
			case name == "npm" && len(args) >= 3 && args[0] == "config" && args[1] == "get" && args[2] == "prefix":
				return prefix, nil
			case name == "npm" && len(args) >= 3 && args[0] == "install":
				pkg := args[2]
				if strings.HasSuffix(pkg, "@2.2.6") {
					installedVer = "2.2.6"
				} else if strings.HasSuffix(pkg, "@2.2.0") {
					installedVer = "2.2.0"
					failVerify = false
				}
				return "installed " + pkg, nil
			default:
				return "", fmt.Errorf("unexpected cmd: %s", cmdLine)
			}
		},
	}

	st := c.CheckCLIUpgrade(context.Background())
	if !st.UpdateAvailable || !st.Writable || st.Current != "2.2.0" || st.Latest != "2.2.6" {
		t.Fatalf("unexpected CLIStatus: %+v", st)
	}

	res, err := c.UpgradeCLI(context.Background())
	if err != nil {
		t.Fatalf("UpgradeCLI: %v", err)
	}
	if !res.Changed || res.OldVersion != "2.2.0" || res.NewVersion != "2.2.6" {
		t.Fatalf("unexpected UpgradeCLI result: %+v", res)
	}

	// Test automatic rollback when post-upgrade `--version` fails.
	installedVer = "2.2.0"
	calls = nil
	c.RunUpdateCmd = func(_ context.Context, _ time.Duration, name string, args ...string) (string, error) {
		cmdLine := name + " " + strings.Join(args, " ")
		calls = append(calls, cmdLine)
		switch {
		case name == "opencode" && len(args) == 1 && args[0] == "--version":
			if installedVer == "2.2.6" {
				return "", errors.New("postinstall native binary missing")
			}
			return "opencode v" + installedVer, nil
		case name == "npm" && args[0] == "config":
			return prefix, nil
		case name == "npm" && args[0] == "install":
			if strings.Contains(args[2], "@2.2.6") {
				installedVer = "2.2.6"
			} else if strings.Contains(args[2], "@2.2.0") {
				installedVer = "2.2.0"
			}
			return "ok", nil
		default:
			return "", fmt.Errorf("unexpected: %s", cmdLine)
		}
	}
	if _, err := c.UpgradeCLI(context.Background()); err == nil || !strings.Contains(err.Error(), "已自动回滚至 2.2.0") {
		t.Fatalf("expected rollback error, got %v", err)
	}
}

func TestAllowanceReadsProviderNamesOnly(t *testing.T) {
	authFile := filepath.Join(t.TempDir(), "auth.json")
	placeholderAuth := `{"deepseek":{"type":"api","key":"placeholder"},"openai":{"type":"oauth"}}`
	if err := os.WriteFile(authFile, []byte(placeholderAuth), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Client{AuthPath: authFile}
	a, err := c.Allowance(context.Background())
	if err != nil {
		t.Fatalf("Allowance: %v", err)
	}
	if !strings.Contains(a.Tier, "deepseek, openai") || strings.Contains(a.Tier, "placeholder") {
		t.Fatalf("unexpected Tier: %q", a.Tier)
	}
}

func TestBuildArgsV2VsV1(t *testing.T) {
	c := &Client{
		Workspace: "/tmp/ws",
		InboxDir:  t.TempDir(),
	}
	opts := ReplyOptions{
		SessionID: "ses_123",
		Model:     "deepseek/deepseek-chat",
		Prompt:    "hello",
		Images:    []Image{{MIME: "image/png", Data: []byte("PNG")}},
	}

	argsV2, promptV2, cleanV2, err := c.buildArgs(opts, true, "/tmp/ws")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanV2()
	if !slices.Contains(argsV2, "--standalone") || slices.Contains(argsV2, "--dir") || !slices.Contains(argsV2, "--session") || !slices.Contains(argsV2, "--file") {
		t.Fatalf("unexpected V2 args: %v", argsV2)
	}
	if !strings.Contains(promptV2, "hello") {
		t.Fatalf("unexpected prompt: %q", promptV2)
	}

	argsV1, _, cleanV1, err := c.buildArgs(opts, false, "/tmp/ws")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanV1()
	if slices.Contains(argsV1, "--standalone") || !slices.Contains(argsV1, "--dir") {
		t.Fatalf("unexpected V1 args: %v", argsV1)
	}
}

var (
	_ engine.Engine                 = (*Client)(nil)
	_ engine.NamedEngine            = (*Client)(nil)
	_ engine.DefaultModelConfigurer = (*Client)(nil)
	_ engine.MCPEngine              = (*Client)(nil)
	_ engine.CLIUpgrader            = (*Client)(nil)
)
