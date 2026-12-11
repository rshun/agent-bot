package core

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rshun/agent-bot/internal/actions"
	engpkg "github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/platform"
)

type capturedButtonMsg struct {
	chatID string
	text   string
	rows   [][]platform.Button
}

type buttonCaptureRecorder struct {
	mu   sync.Mutex
	msgs []capturedButtonMsg
}

func (b *buttonCaptureRecorder) Send(_ context.Context, chatID, text string) error {
	b.mu.Lock()
	b.msgs = append(b.msgs, capturedButtonMsg{chatID: chatID, text: text})
	b.mu.Unlock()
	return nil
}

func (b *buttonCaptureRecorder) SendWithButtons(_ context.Context, chatID, text string, rows [][]platform.Button) error {
	b.mu.Lock()
	b.msgs = append(b.msgs, capturedButtonMsg{chatID: chatID, text: text, rows: rows})
	b.mu.Unlock()
	return nil
}

func (b *buttonCaptureRecorder) waitCount(t *testing.T, n int) []capturedButtonMsg {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		if len(b.msgs) >= n {
			cp := append([]capturedButtonMsg(nil), b.msgs...)
			b.mu.Unlock()
			return cp
		}
		b.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	t.Fatalf("timed out waiting for %d messages; got %d: %#v", n, len(b.msgs), b.msgs)
	return nil
}

func extractEnvMap(envs []string) map[string]string {
	m := make(map[string]string, len(envs))
	for _, kv := range envs {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

func findButtonCommand(rows [][]platform.Button, substr string) string {
	for _, row := range rows {
		for _, btn := range row {
			if strings.Contains(btn.Label, substr) || strings.Contains(btn.Command, substr) {
				return btn.Command
			}
		}
	}
	return ""
}

func TestInteractiveApprovalBypassLaneOnceSessionDenyAndReset(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc, eng := testService(t)
	srv, err := actions.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ctx) }()
	defer srv.Close()
	svc.Actions = srv

	// Restrict admins to "1" while allowing "2" to chat in group so we can test unauthorized approval clicks.
	groupID := "-100778899"
	svc.AllowedUsers = map[string]map[string]struct{}{
		platform.Telegram: {"1": {}, "2": {}},
	}
	svc.AdminUsers = map[string]map[string]struct{}{
		platform.Telegram: {"1": {}},
	}
	svc.AllowedGroups = map[string]map[string]struct{}{
		platform.Telegram: {groupID: {}},
	}

	var nextReq actions.ApprovalRequest
	eng.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		envMap := extractEnvMap(opts.Env)
		dec, reqErr := actions.RequestApproval(
			ctx,
			envMap[actions.ApprovalURLEnv],
			envMap[actions.TokenEnv],
			nextReq,
		)
		if reqErr != nil {
			return engpkg.HeadlessResult{}, reqErr
		}
		if !dec.Allowed {
			return engpkg.HeadlessResult{
				SessionID: opts.SessionID,
				Text:      "BLOCKED:" + dec.Reason,
			}, nil
		}
		return engpkg.HeadlessResult{
			SessionID: opts.SessionID,
			Text:      "EXECUTED:" + dec.Scope,
		}, nil
	}

	out := &buttonCaptureRecorder{}

	// 1. Trigger `git push` with a bearer token in command args -> verify popup redacts token & has 3 buttons,
	//    and clicking `✅ 允许一次` bypasses the busy lane without deadlocking!
	nextReq = actions.ApprovalRequest{
		Kind:    "shell",
		Rule:    "git_push",
		Summary: "Git 推送提交到远端仓库 (git push)",
		Command: "git push https://example.com/repo.git --header 'Authorization: Bearer dummy_push_token_999'",
	}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, MessageID: "10",
		UserID: "1", IsGroup: true, Text: "推送当前分支", TextMessage: true,
	}, out)

	msgs := out.waitCount(t, 1)
	card := msgs[0]
	if !strings.Contains(card.text, "高风险操作待确认") || strings.Contains(card.text, "dummy_push_token_999") {
		t.Fatalf("unexpected or unredacted approval card:\n%s", card.text)
	}
	onceCmd := findButtonCommand(card.rows, "允许一次")
	if onceCmd == "" {
		t.Fatalf("missing 允许一次 button in %#v", card.rows)
	}

	// Non-requester, non-admin user "2" tries to approve -> MUST be refused without consuming pending approval!
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, MessageID: "11",
		UserID: "2", IsGroup: true, DirectBotCallback: true, Text: onceCmd, TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 2)
	if !strings.Contains(msgs[1].text, "仅发起该操作的对话用户或管理员") {
		t.Fatalf("expected unauthorized user to be rejected, got: %s", msgs[1].text)
	}

	// Requester "1" clicks `✅ 允许一次` -> turn unblocks and completes!
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, MessageID: "12",
		UserID: "1", IsGroup: true, DirectBotCallback: true, Text: onceCmd, TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 4)
	if !strings.Contains(msgs[2].text, "已允许一次") || !strings.Contains(msgs[3].text, "EXECUTED:once") {
		t.Fatalf("expected approval confirmation + turn completion, got: %#v", msgs[2:4])
	}

	// 2. Second `git push`: `once` did NOT persist, so popup appears again; user clicks `🔓 本会话允许`.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, MessageID: "13",
		UserID: "1", IsGroup: true, Text: "再推一次", TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 5)
	sessionCmd := findButtonCommand(msgs[4].rows, "本会话允许")
	if sessionCmd == "" {
		t.Fatalf("missing 本会话允许 button in %#v", msgs[4].rows)
	}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, MessageID: "14",
		UserID: "1", IsGroup: true, DirectBotCallback: true, Text: sessionCmd, TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 7)
	if !strings.Contains(msgs[6].text, "EXECUTED:session") {
		t.Fatalf("expected EXECUTED:session, got: %s", msgs[6].text)
	}

	// 3. Third `git push` in same session: auto-approved by session grant WITHOUT popping up another card!
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, MessageID: "15",
		UserID: "1", IsGroup: true, Text: "第三次推送", TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 8)
	if !strings.Contains(msgs[7].text, "EXECUTED:session") {
		t.Fatalf("expected silent session auto-approval for git_push, got: %s", msgs[7].text)
	}

	// 4. Different risk rule (`file_delete`: `rm -rf`) is NOT covered by `git_push` session grant -> pops up card; user clicks `❌ 拒绝`!
	nextReq = actions.ApprovalRequest{
		Kind:    "shell",
		Rule:    "file_delete",
		Summary: "删除文件或目录 (rm)",
		Command: "rm -rf /tmp/old-build",
	}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, MessageID: "16",
		UserID: "1", IsGroup: true, Text: "清理构建目录", TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 9)
	denyCmd := findButtonCommand(msgs[8].rows, "拒绝")
	if denyCmd == "" {
		t.Fatalf("missing 拒绝 button in %#v", msgs[8].rows)
	}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, MessageID: "17",
		UserID: "1", IsGroup: true, DirectBotCallback: true, Text: denyCmd, TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 11)
	if !strings.Contains(msgs[10].text, "BLOCKED:") {
		t.Fatalf("expected BLOCKED reply after rejection, got: %s", msgs[10].text)
	}

	// 5. `/reset` clears session-level grants so `git push` prompts again!
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, MessageID: "18",
		UserID: "1", IsGroup: true, Text: "/reset", TextMessage: true,
	}, out)
	out.waitCount(t, 12)

	nextReq = actions.ApprovalRequest{
		Kind:    "shell",
		Rule:    "git_push",
		Summary: "Git 推送提交到远端仓库 (git push)",
		Command: "git push origin dev",
	}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, MessageID: "19",
		UserID: "1", IsGroup: true, Text: "重置后再推送", TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 13)
	if !strings.Contains(msgs[12].text, "高风险操作待确认") {
		t.Fatalf("expected approval prompt again after /reset, got: %s", msgs[12].text)
	}
	denyAfterReset := findButtonCommand(msgs[12].rows, "拒绝")
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, MessageID: "20",
		UserID: "1", IsGroup: true, DirectBotCallback: true, Text: denyAfterReset, TextMessage: true,
	}, out)
	out.waitCount(t, 15)

	// 6. Verify all approval decisions are recorded in `/audit approval` with sensitive tokens redacted!
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "9", UserID: "1",
		Text: "/audit approval", TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 16)
	auditText := msgs[15].text
	for _, want := range []string{"approved_once", "approved_session", "approved_by_session_cache", "denied_user"} {
		if !strings.Contains(auditText, want) {
			t.Fatalf("expected %q in /audit approval output:\n%s", want, auditText)
		}
	}
	if strings.Contains(auditText, "dummy_push_token_999") {
		t.Fatalf("audit leaked unredacted token:\n%s", auditText)
	}
}

func TestInteractiveApprovalSuspendsIdleWatchdogAndTimesOutCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc, eng := testService(t)
	srv, err := actions.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ctx) }()
	defer srv.Close()
	svc.Actions = srv

	// Part 1: Tight 45ms ActivityWatchdog idle timeout MUST NOT fire while waiting 120ms for user button click!
	eng.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		wd := engpkg.NewActivityWatchdog(ctx, 5*time.Second, 45*time.Millisecond)
		defer wd.Stop()
		if opts.OnIdleSuspender != nil {
			opts.OnIdleSuspender(wd.SuspendIdle)
		}
		envMap := extractEnvMap(opts.Env)
		dec, reqErr := actions.RequestApproval(
			wd.Context(),
			envMap[actions.ApprovalURLEnv],
			envMap[actions.TokenEnv],
			actions.ApprovalRequest{
				Kind:    "file_write",
				Rule:    "out_of_scope_write",
				Summary: "写入未授权目录文件",
				Target:  "/srv/external/config.json",
			},
		)
		if wd.Cause() == engpkg.TimeoutIdle {
			t.Errorf("ActivityWatchdog triggered false idle timeout while waiting for user approval!")
		}
		if reqErr != nil || !dec.Allowed {
			return engpkg.HeadlessResult{SessionID: opts.SessionID, Text: "DENIED"}, nil
		}
		return engpkg.HeadlessResult{SessionID: opts.SessionID, Text: "WRITE_APPROVED"}, nil
	}

	out := &buttonCaptureRecorder{}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "9", UserID: "1",
		Text: "写入外部文件", TextMessage: true,
	}, out)
	msgs := out.waitCount(t, 1)
	// Sleep well past the 45ms idle timeout before clicking `✅ 允许一次`.
	time.Sleep(120 * time.Millisecond)
	onceCmd := findButtonCommand(msgs[0].rows, "允许一次")
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "9", UserID: "1",
		Text: onceCmd, TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 3)
	if !strings.Contains(msgs[2].text, "WRITE_APPROVED") {
		t.Fatalf("expected WRITE_APPROVED without idle timeout kill, got: %s", msgs[2].text)
	}

	// Part 2: Unanswered approval request times out cleanly and auto-denies.
	svc.ApprovalTimeout = 90 * time.Millisecond
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "9", UserID: "1",
		Text: "第二次未点击审批", TextMessage: true,
	}, out)
	msgs = out.waitCount(t, 6)
	joined := msgs[4].text + "\n" + msgs[5].text
	if !strings.Contains(joined, "等待超时") || !strings.Contains(joined, "DENIED") {
		t.Fatalf("expected timeout notice and DENIED result, got:\n%s", joined)
	}
}
