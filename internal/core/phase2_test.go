package core

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	engpkg "github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/platform"
)

type namedFakeEngine struct {
	*fakeEngine
	name        string
	displayName string
}

func (n *namedFakeEngine) EngineName() string  { return n.name }
func (n *namedFakeEngine) DisplayName() string { return n.displayName }

type sentFileRecord struct {
	chatID  string
	replyTo string
	name    string
	data    []byte
}

type fileCaptureRecorder struct {
	routedRecorder
	fileMu sync.Mutex
	files  []sentFileRecord
}

func (f *fileCaptureRecorder) FileLimit() int64 {
	return 50 << 20
}

func (f *fileCaptureRecorder) SendFile(_ context.Context, chatID, replyTo string, file platform.OutFile) error {
	rc, _, err := file.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return err
	}
	f.fileMu.Lock()
	f.files = append(f.files, sentFileRecord{
		chatID:  chatID,
		replyTo: replyTo,
		name:    file.Name,
		data:    data,
	})
	f.fileMu.Unlock()
	return nil
}

func (f *fileCaptureRecorder) latestFile(t *testing.T) sentFileRecord {
	t.Helper()
	f.fileMu.Lock()
	defer f.fileMu.Unlock()
	if len(f.files) == 0 {
		t.Fatal("expected at least one file sent via FileSender, got 0")
	}
	return f.files[len(f.files)-1]
}

func TestPresetBuiltinCustomAndTopicIsolation(t *testing.T) {
	ctx := context.Background()
	svc, eng := testService(t)
	groupID := "-100998877"
	svc.AllowedUsers = map[string]map[string]struct{}{
		platform.Telegram: {"u1": {}},
	}
	svc.AllowedGroups = map[string]map[string]struct{}{
		platform.Telegram: {groupID: {}},
	}

	var mu sync.Mutex
	var promptsByChat = map[string]string{}
	eng.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		if len(opts.JSONSchema) > 0 {
			if strings.Contains(opts.Prompt, "[Active Role Preset:") {
				t.Errorf("JSONSchema call must not be polluted by role preset: %s", opts.Prompt)
			}
			return engpkg.HeadlessResult{
				Text: `{"is_task":true,"action":"create","kind":"daily","hour":9,"minute":0,"summary":"早报","prompt":"生成早报","target_platform":"none","target_dest":""}`,
			}, nil
		}
		mu.Lock()
		promptsByChat[opts.Prompt] = opts.Prompt
		mu.Unlock()
		return engpkg.HeadlessResult{
			SessionID: opts.SessionID,
			Text:      "ok:" + opts.Prompt,
		}, nil
	}

	out := &routedRecorder{}

	// 1. Add custom preset and bind it to Topic 10, while Topic 20 uses built-in "reviewer".
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "u1",
		Text: "/preset add sec 🛡️ 安全专家 :: 聚焦检查越权漏洞与敏感信息脱敏", TextMessage: true,
	}, out)
	msgs := out.waitCount(t, 1)
	if !strings.Contains(msgs[0].text, "已保存自定义角色预设 `sec`") {
		t.Fatalf("unexpected preset add reply: %s", msgs[0].text)
	}

	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, ThreadID: "10", IsGroup: true,
		MessageID: "1", UserID: "u1", Text: "/preset use sec", TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 2)
	if !strings.Contains(msgs[1].text, "🛡️ 安全专家") {
		t.Fatalf("unexpected preset use reply: %s", msgs[1].text)
	}

	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, ThreadID: "20", IsGroup: true,
		MessageID: "2", UserID: "u1", Text: "/preset reviewer", TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 3)
	if !strings.Contains(msgs[2].text, "代码评审官") {
		t.Fatalf("unexpected shorthand preset reply: %s", msgs[2].text)
	}

	// 2. Verify each topic receives only its own preset, and Topic 30 has none.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, ThreadID: "10", IsGroup: true,
		MessageID: "3", UserID: "u1", Text: "检查接口鉴权", TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 4)
	if !strings.Contains(msgs[3].text, "[Active Role Preset: 🛡️ 安全专家 (sec)") {
		t.Fatalf("expected custom sec preset in topic 10, got: %s", msgs[3].text)
	}

	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, ThreadID: "20", IsGroup: true,
		MessageID: "4", UserID: "u1", Text: "审查这段 diff", TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 5)
	if !strings.Contains(msgs[4].text, "[Active Role Preset: 🔍 代码评审官 (reviewer)") {
		t.Fatalf("expected reviewer preset in topic 20, got: %s", msgs[4].text)
	}

	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, ThreadID: "30", IsGroup: true,
		MessageID: "5", UserID: "u1", Text: "普通闲聊", TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 6)
	if strings.Contains(msgs[5].text, "[Active Role Preset:") {
		t.Fatalf("expected no preset in topic 30, got: %s", msgs[5].text)
	}

	// 3. Activate preset in DM and ensure natural-language /task JSONSchema call is NOT polluted.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "u1",
		Text: "/preset use brief", TextMessage: true,
	}, out)
	out.waitCount(t, 7)

	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "u1",
		Text: "每天早上9点提醒我看早报", TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 8)
	if !strings.Contains(msgs[7].text, "早报") {
		t.Fatalf("expected natural task creation to succeed cleanly, got: %s", msgs[7].text)
	}

	// 4. Built-in presets cannot be deleted; `/preset off` exits cleanly.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "u1",
		Text: "/preset del reviewer", TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 9)
	if !strings.Contains(msgs[8].text, "内置角色预设") {
		t.Fatalf("expected built-in preset deletion refusal, got: %s", msgs[8].text)
	}

	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "u1",
		Text: "/preset off", TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 10)
	if !strings.Contains(msgs[9].text, "已退出角色预设") {
		t.Fatalf("unexpected preset off reply: %s", msgs[9].text)
	}
}

func TestProjectAddUseSwitchAndSandboxPolicy(t *testing.T) {
	ctx := context.Background()
	svc, eng, _ := sandboxService(t)
	dirRW := t.TempDir()
	realRW, err := filepath.EvalSymlinks(dirRW)
	if err != nil {
		t.Fatal(err)
	}
	dirRO := t.TempDir()
	realRO, err := filepath.EvalSymlinks(dirRO)
	if err != nil {
		t.Fatal(err)
	}

	out := &routedRecorder{}
	ask := func(text string, wantCount int) string {
		svc.Handle(ctx, platform.Inbound{
			Platform: platform.Telegram, ChatID: "9", UserID: "1",
			Text: text, TextMessage: true,
		}, out)
		msgs := out.waitCount(t, wantCount)
		return msgs[wantCount-1].text
	}

	// 1. Reject relative or forbidden dataDir paths.
	if got := ask("/project add bad rw relative/path", 1); !strings.Contains(got, "绝对路径") {
		t.Fatalf("expected relative path rejection, got: %s", got)
	}
	if got := ask("/project add secret rw "+svc.Sandbox.Policy.DataDir, 2); !strings.Contains(got, "⚠️") {
		t.Fatalf("expected bot DataDir rejection, got: %s", got)
	}

	// 2. Register one rw project and one ro project.
	if got := ask("/project add bot rw "+dirRW, 3); !strings.Contains(got, "已登记项目 `bot`") {
		t.Fatalf("unexpected project add rw reply: %s", got)
	}
	if got := ask("/project add docs ro "+dirRO, 4); !strings.Contains(got, "已登记项目 `docs`") {
		t.Fatalf("unexpected project add ro reply: %s", got)
	}

	// 3. Start an initial chat session before switching projects.
	ask("先聊两句", 5)
	chatBefore, _ := svc.Store.Chat(ctx, platform.Telegram, "9")
	if chatBefore.SessionID == "" {
		t.Fatal("expected initial session ID")
	}

	// 4. `/project use bot` archives old session, clears active SessionID, and injects ReadDirs + WriteDirs + workspace prompt.
	if got := ask("/project use bot", 6); !strings.Contains(got, "已切换当前工作区到项目 `bot`") || !strings.Contains(got, "归档") {
		t.Fatalf("unexpected project use reply: %s", got)
	}
	ask("修改内部模块", 7)

	eng.mu.Lock()
	lastCall := eng.calls[len(eng.calls)-1]
	eng.mu.Unlock()
	if !lastCall.NewSession {
		t.Fatalf("expected clean new session after `/project use`, got NewSession=false")
	}
	if !strings.Contains(lastCall.Prompt, "[Active Project Workspace]") || !strings.Contains(lastCall.Prompt, realRW) {
		t.Fatalf("expected active project prompt block with %s, got: %s", realRW, lastCall.Prompt)
	}
	if !slices.Contains(lastCall.ReadDirs, realRW) || !slices.Contains(lastCall.WriteDirs, realRW) {
		t.Fatalf("expected %s in both ReadDirs (%v) and WriteDirs (%v)", realRW, lastCall.ReadDirs, lastCall.WriteDirs)
	}

	// 5. Switch to read-only project with `--keep`: keeps session, puts realRO in ReadDirs ONLY (not WriteDirs!).
	chatBot, _ := svc.Store.Chat(ctx, platform.Telegram, "9")
	if got := ask("/project use docs --keep", 8); !strings.Contains(got, "`docs`") {
		t.Fatalf("unexpected project use --keep reply: %s", got)
	}
	ask("只读查阅文档", 9)

	eng.mu.Lock()
	roCall := eng.calls[len(eng.calls)-1]
	eng.mu.Unlock()
	if roCall.NewSession || roCall.SessionID != chatBot.SessionID {
		t.Fatalf("expected --keep to preserve session %q, got NewSession=%v sid=%q", chatBot.SessionID, roCall.NewSession, roCall.SessionID)
	}
	if !slices.Contains(roCall.ReadDirs, realRO) {
		t.Fatalf("expected %s in ReadDirs, got %v", realRO, roCall.ReadDirs)
	}
	if slices.Contains(roCall.WriteDirs, realRO) {
		t.Fatalf("read-only project %s must NEVER be added to WriteDirs: %v", realRO, roCall.WriteDirs)
	}
}

func TestExportAndSameEngineImportConstraint(t *testing.T) {
	ctx := context.Background()

	// Instance A: Codex engine
	codexSvc, codexBase := testService(t)
	codexEng := &namedFakeEngine{fakeEngine: codexBase, name: "codex", displayName: "Codex"}
	codexSvc.Engine = codexEng
	codexBase.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		return engpkg.HeadlessResult{
			SessionID: opts.SessionID,
			Text:      "Codex答复：已处理（测试脱敏 Authorization: Bearer dummy_reply_secret_987654）",
		}, nil
	}

	// Instance B: Antigravity (agy) engine
	agySvc, agyBase := testService(t)
	agyEng := &namedFakeEngine{fakeEngine: agyBase, name: "antigravity", displayName: "Antigravity"}
	agySvc.Engine = agyEng
	agyBase.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		return engpkg.HeadlessResult{
			SessionID: opts.SessionID,
			Text:      "AGY答复：架构分析完成",
		}, nil
	}

	// Instance C: Second Codex engine (cross-machine restore test)
	codexSvc2, codexBase2 := testService(t)
	codexEng2 := &namedFakeEngine{fakeEngine: codexBase2, name: "codex", displayName: "Codex"}
	codexSvc2.Engine = codexEng2
	var importedTurnPrompt string
	codexBase2.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		importedTurnPrompt = opts.Prompt
		return engpkg.HeadlessResult{
			SessionID: opts.SessionID,
			Text:      "无缝续聊成功",
		}, nil
	}

	codexOut := &fileCaptureRecorder{}
	// Run 2 turns on Codex instance A (with a dummy bearer secret in user input to verify redaction).
	codexSvc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "9", UserID: "1",
		Text: "第一轮问题，附带测试凭据 Bearer dummy_user_secret_123456", TextMessage: true,
	}, codexOut)
	codexOut.waitCount(t, 1)

	codexSvc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "9", UserID: "1",
		Text: "第二轮追问：优化连接池", TextMessage: true,
	}, codexOut)
	codexOut.waitCount(t, 2)

	// Export from Codex instance A.
	codexSvc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "9", UserID: "1",
		Text: "/export", TextMessage: true,
	}, codexOut)
	exportMsgs := codexOut.waitCount(t, 3)
	if !strings.Contains(exportMsgs[2].text, "引擎锁定：`codex`") {
		t.Fatalf("unexpected export confirmation: %s", exportMsgs[2].text)
	}
	codexFile := codexOut.latestFile(t)
	exportedMD := string(codexFile.data)
	if !strings.Contains(exportedMD, "engine: codex") || !strings.Contains(exportedMD, "turn_count: 2") {
		t.Fatalf("unexpected exported frontmatter:\n%s", exportedMD)
	}
	if strings.Contains(exportedMD, "dummy_user_secret_123456") || strings.Contains(exportedMD, "dummy_reply_secret_987654") {
		t.Fatalf("exported markdown leaked unredacted secret:\n%s", exportedMD)
	}

	// Cross-engine test 1: Try importing Codex markdown into Antigravity (agy) -> MUST BE REJECTED!
	agyOut := &fileCaptureRecorder{}
	agySvc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "9", UserID: "1",
		Text: "/import", TextMessage: true,
		Files: []platform.Attachment{{
			Name: codexFile.name,
			Size: int64(len(codexFile.data)),
			Load: func(context.Context) ([]byte, error) { return codexFile.data, nil },
		}},
	}, agyOut)
	agyMsgs := agyOut.waitCount(t, 1)
	if !strings.Contains(agyMsgs[0].text, "导入被拒绝") || !strings.Contains(agyMsgs[0].text, "`codex`") || !strings.Contains(agyMsgs[0].text, "`antigravity`") {
		t.Fatalf("expected agy to reject codex export, got: %s", agyMsgs[0].text)
	}
	if _, hasSeed := agySvc.peekImportSeed(ctx, platform.Telegram, "9"); hasSeed {
		t.Fatal("rejected cross-engine import must never leave an import_seed")
	}

	// Cross-engine test 2: Export from Antigravity and try importing into Codex -> MUST BE REJECTED!
	agySvc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "9", UserID: "1",
		Text: "AGY 对话第一轮", TextMessage: true,
	}, agyOut)
	agyOut.waitCount(t, 2)
	agySvc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "9", UserID: "1",
		Text: "/export", TextMessage: true,
	}, agyOut)
	agyOut.waitCount(t, 3)
	agyFile := agyOut.latestFile(t)

	codexSvc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "9", UserID: "1",
		Text: "/import", TextMessage: true,
		Files: []platform.Attachment{{
			Name: agyFile.name,
			Size: int64(len(agyFile.data)),
			Load: func(context.Context) ([]byte, error) { return agyFile.data, nil },
		}},
	}, codexOut)
	codexMsgs := codexOut.waitCount(t, 4)
	if !strings.Contains(codexMsgs[3].text, "导入被拒绝") || !strings.Contains(codexMsgs[3].text, "`antigravity`") {
		t.Fatalf("expected codex to reject antigravity export, got: %s", codexMsgs[3].text)
	}

	// Same-engine test: Import Codex markdown into Codex instance C (cross-machine seed mode) -> MUST SUCCEED!
	codexOut2 := &fileCaptureRecorder{}
	codexSvc2.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "9", UserID: "1",
		Text: "/import", TextMessage: true,
		Files: []platform.Attachment{{
			Name: codexFile.name,
			Size: int64(len(codexFile.data)),
			Load: func(context.Context) ([]byte, error) { return codexFile.data, nil },
		}},
	}, codexOut2)
	c2Msgs := codexOut2.waitCount(t, 1)
	if !strings.Contains(c2Msgs[0].text, "已校验同引擎（`codex`）并导入会话") {
		t.Fatalf("expected same-engine codex import to succeed, got: %s", c2Msgs[0].text)
	}
	if codexSvc2.shellEnabled(ctx) {
		t.Fatal("session import must never auto-enable /shell")
	}
	if dirs, _ := codexSvc2.writeDirs(ctx); len(dirs) != 0 {
		t.Fatalf("session import must never grant writable dirs, got: %v", dirs)
	}

	// Next user message on Codex instance C seamlessly receives the imported turns and creates a native session.
	codexSvc2.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "9", UserID: "1",
		Text: "第三轮：继续刚才的连接池话题", TextMessage: true,
	}, codexOut2)
	codexOut2.waitCount(t, 2)
	if !strings.Contains(importedTurnPrompt, "[Imported Same-Engine Conversation History") ||
		!strings.Contains(importedTurnPrompt, "第二轮追问：优化连接池") {
		t.Fatalf("expected imported conversation history in prompt, got:\n%s", importedTurnPrompt)
	}
	if _, stillPending := codexSvc2.peekImportSeed(ctx, platform.Telegram, "9"); stillPending {
		t.Fatal("import_seed should be consumed and cleared after new native session starts")
	}
	c2Chat, _ := codexSvc2.Store.Chat(ctx, platform.Telegram, "9")
	backfilledTurns, err := codexSvc2.Store.ChatTurnsBySession(ctx, c2Chat.SessionID)
	if err != nil || len(backfilledTurns) != 3 {
		t.Fatalf("expected 3 turns (2 imported + 1 new) recorded under new session %q, got %d (err=%v)", c2Chat.SessionID, len(backfilledTurns), err)
	}
}

func TestAuditToolCallsPermissionsAndExport(t *testing.T) {
	ctx := context.Background()
	svc, eng, _ := sandboxService(t)
	dir := t.TempDir()

	eng.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		if opts.OnTool != nil {
			cmdPayload, _ := json.Marshal(map[string]any{
				"CommandLine": "curl -H 'Authorization: Bearer dummy_cli_token_abcdef' https://example.com/health",
				"Cwd":         "/srv/app",
			})
			opts.OnTool(engpkg.ToolUse{Name: "run_command", Input: cmdPayload})

			writePayload, _ := json.Marshal(map[string]any{
				"Path": "/srv/app/internal/handler.go",
			})
			opts.OnTool(engpkg.ToolUse{Name: "edit_file", Input: writePayload})
		}
		return engpkg.HeadlessResult{
			SessionID: opts.SessionID,
			Text:      "已完成检查与修改",
		}, nil
	}

	out := &fileCaptureRecorder{}
	run := func(text string, n int) string {
		svc.Handle(ctx, platform.Inbound{
			Platform: platform.Telegram, ChatID: "9", UserID: "1",
			Text: text, TextMessage: true,
		}, out)
		msgs := out.waitCount(t, n)
		return msgs[n-1].text
	}

	run("/shell on", 1)
	run("/dir add rw "+dir, 2)
	run("帮我检查服务并修一下 handler.go", 3)

	allAudit := run("/audit", 4)
	if !strings.Contains(allAudit, "run_command") ||
		!strings.Contains(allAudit, "/srv/app/internal/handler.go") ||
		!strings.Contains(allAudit, "shell_on") ||
		!strings.Contains(allAudit, "dir_grant") {
		t.Fatalf("missing expected entries in /audit output:\n%s", allAudit)
	}
	if strings.Contains(allAudit, "dummy_cli_token_abcdef") {
		t.Fatalf("/audit leaked unredacted token:\n%s", allAudit)
	}

	shellOnly := run("/audit shell", 5)
	if !strings.Contains(shellOnly, "run_command") || strings.Contains(shellOnly, "handler.go") {
		t.Fatalf("expected /audit shell to filter shell commands only:\n%s", shellOnly)
	}

	writeOnly := run("/audit write", 6)
	if !strings.Contains(writeOnly, "/srv/app/internal/handler.go") || strings.Contains(writeOnly, "run_command") {
		t.Fatalf("expected /audit write to filter file writes only:\n%s", writeOnly)
	}

	exportReply := run("/audit export today", 7)
	if !strings.Contains(exportReply, "已导出操作审计报告") {
		t.Fatalf("unexpected /audit export reply: %s", exportReply)
	}
	report := out.latestFile(t)
	reportMD := string(report.data)
	if !strings.Contains(reportMD, "/srv/app/internal/handler.go") || strings.Contains(reportMD, "dummy_cli_token_abcdef") {
		t.Fatalf("unexpected audit markdown report:\n%s", reportMD)
	}
}
