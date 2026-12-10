package core

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	engpkg "github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/store"
)

type buttonCaptureReplier struct {
	mu      sync.Mutex
	msgs    []string
	buttons [][][]platform.Button
}

func (b *buttonCaptureReplier) Send(_ context.Context, _, text string) error {
	b.mu.Lock()
	b.msgs = append(b.msgs, text)
	b.buttons = append(b.buttons, nil)
	b.mu.Unlock()
	return nil
}

func (b *buttonCaptureReplier) SendWithButtons(_ context.Context, _, text string, rows [][]platform.Button) error {
	b.mu.Lock()
	b.msgs = append(b.msgs, text)
	b.buttons = append(b.buttons, rows)
	b.mu.Unlock()
	return nil
}

func (b *buttonCaptureReplier) waitCount(t *testing.T, n int) ([]string, [][][]platform.Button) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		cur := len(b.msgs)
		if cur >= n {
			msgs := append([]string(nil), b.msgs...)
			btns := append([][][]platform.Button(nil), b.buttons...)
			b.mu.Unlock()
			return msgs, btns
		}
		b.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	t.Fatalf("timed out waiting for %d messages; got %#v", n, b.msgs)
	return nil, nil
}

func TestForegroundTimeoutPreservesSessionPartialTextAndContinue(t *testing.T) {
	ctx := context.Background()
	svc, engine := testService(t)

	turn := 0
	engine.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		turn++
		if turn == 1 {
			if opts.OnSession != nil {
				opts.OnSession("sess-long-timeout-1")
			}
			return engpkg.HeadlessResult{}, &engpkg.RunError{
				Message:      "Antigravity CLI timed out.",
				SessionID:    "sess-long-timeout-1",
				PartialText:  "已完成前 3 个模块的静态扫描",
				TimedOut:     true,
				IdleTimedOut: false,
			}
		}
		if opts.NewSession || opts.SessionID != "sess-long-timeout-1" {
			t.Errorf("expected /continue to resume sess-long-timeout-1, got NewSession=%v SessionID=%q", opts.NewSession, opts.SessionID)
		}
		return engpkg.HeadlessResult{
			Text:      "剩余 2 个模块扫描完毕，全部通过。",
			SessionID: opts.SessionID,
		}, nil
	}

	out := &buttonCaptureReplier{}
	svc.Handle(ctx, platform.Inbound{
		Platform: "telegram", ChatID: "9", UserID: "1", Text: "扫描全部 5 个模块", TextMessage: true,
	}, out)

	msgs, btns := out.waitCount(t, 1)
	if !strings.Contains(msgs[0], "已完成前 3 个模块的静态扫描") || !strings.Contains(msgs[0], "当前进度已保存在会话中") {
		t.Fatalf("expected partial text and saved-session hint on timeout, got %q", msgs[0])
	}
	if len(btns[0]) == 0 || btns[0][0][0].Command != "/continue" || btns[0][0][1].Command != "/bg resume" {
		t.Fatalf("expected /continue and /bg resume buttons, got %#v", btns[0])
	}

	chat, err := svc.Store.Chat(ctx, "telegram", "9")
	if err != nil || chat.SessionID != "sess-long-timeout-1" {
		t.Fatalf("expected timed-out session persisted in Store.Chat, got %#v err=%v", chat, err)
	}

	// User clicks `/continue` button -> resumes the exact preserved session.
	svc.Handle(ctx, platform.Inbound{
		Platform: "telegram", ChatID: "9", UserID: "1", Text: "/continue", TextMessage: true,
	}, out)
	msgs, _ = out.waitCount(t, 2)
	if !strings.Contains(msgs[1], "剩余 2 个模块扫描完毕") {
		t.Fatalf("expected resumed completion reply, got %q", msgs[1])
	}
}

func TestDelayedAutoProgressAndHeartbeat(t *testing.T) {
	svc, engine := testService(t)
	svc.ShowProgress = false
	svc.AutoProgressDelay = 120 * time.Millisecond
	svc.ProgressHeartbeat = 60 * time.Millisecond

	// 1. Fast turn finishes before AutoProgressDelay -> no progress message created.
	engine.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		return engpkg.HeadlessResult{Text: "fast-reply", SessionID: opts.SessionID}, nil
	}
	fastEv := &progressEvents{}
	handleHello(svc, fakeProgressOut{ev: fastEv}, "quick question")
	fastEv.waitFor(t, 2)
	for _, e := range fastEv.snapshot() {
		if strings.HasPrefix(e, "start:") {
			t.Fatalf("fast turn must not trigger delayed progress, got %#v", fastEv.snapshot())
		}
	}

	// 2. Slow turn exceeds AutoProgressDelay -> automatically opens progress with elapsed time and finishes cleanly.
	engine.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		if opts.OnTool != nil {
			opts.OnTool(toolUse("run_command", `{"CommandLine":"make build"}`))
		}
		time.Sleep(240 * time.Millisecond)
		return engpkg.HeadlessResult{Text: "slow-done", SessionID: opts.SessionID}, nil
	}
	slowEv := &progressEvents{}
	handleHello(svc, fakeProgressOut{ev: slowEv}, "long build")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap := slowEv.snapshot()
		if len(snap) > 0 && snap[len(snap)-1] == "finish:slow-done" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	snap := slowEv.snapshot()
	sawAutoStart := false
	for _, e := range snap {
		if strings.Contains(e, "make build") {
			t.Fatalf("progress message leaked raw command detail: %#v", snap)
		}
		if strings.HasPrefix(e, "start:⏳") && strings.Contains(e, "正在执行命令") {
			sawAutoStart = true
		}
	}
	if !sawAutoStart || snap[len(snap)-1] != "finish:slow-done" {
		t.Fatalf("expected delayed auto progress start and finish, got %#v", snap)
	}
}

func TestBgTaskNonBlockingAutoPushQuoteReplyContinueAndStop(t *testing.T) {
	ctx := context.Background()
	svc, engine := testService(t)

	bgGate := make(chan struct{})
	bgStarted := make(chan struct{})
	stopLoopCh := make(chan struct{})
	defer close(stopLoopCh)
	var startOnce sync.Once

	engine.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		if strings.Contains(opts.Prompt, "全量依赖审计") {
			if opts.OnSession != nil {
				opts.OnSession("bg-sess-101")
			}
			if opts.OnTool != nil {
				opts.OnTool(toolUse("run_command", `{"CommandLine":"go list -m all"}`))
			}
			startOnce.Do(func() { close(bgStarted) })
			<-bgGate
			return engpkg.HeadlessResult{
				Text:      "发现 2 处过期依赖，请确认是否生成修复补丁（方案 A）？",
				SessionID: "bg-sess-101",
			}, nil
		}
		if strings.Contains(opts.Prompt, "确认执行方案 A") {
			if opts.NewSession || opts.SessionID != "bg-sess-101" {
				t.Errorf("quote-reply to bg message must resume bg-sess-101, got NewSession=%v SessionID=%q", opts.NewSession, opts.SessionID)
			}
			return engpkg.HeadlessResult{
				Text:      "已按方案 A 生成补丁并验证通过。",
				SessionID: "bg-sess-101",
			}, nil
		}
		if strings.Contains(opts.Prompt, "死循环长任务") {
			<-stopLoopCh
			return engpkg.HeadlessResult{}, context.Canceled
		}
		// Normal foreground chat turn while background task is running!
		return engpkg.HeadlessResult{
			Text:      "前台即时回答：" + opts.Prompt,
			SessionID: "fg-sess-main",
		}, nil
	}

	out := &buttonCaptureReplier{}

	// 1. Submit `/bg` long task -> immediate acknowledgement.
	svc.Handle(ctx, platform.Inbound{
		Platform: "telegram", ChatID: "9", MessageID: "m-bg-1", UserID: "1",
		Text: "/bg 全量依赖审计", TextMessage: true,
	}, out)
	msgs, _ := out.waitCount(t, 1)
	if !strings.Contains(msgs[0], "已转入后台执行（后台任务 #1") {
		t.Fatalf("unexpected /bg submit reply: %q", msgs[0])
	}
	<-bgStarted

	// 2. While bg #1 is blocked running, foreground chat and `/bg list` respond immediately without blocking!
	svc.Handle(ctx, platform.Inbound{
		Platform: "telegram", ChatID: "9", MessageID: "m-fg-1", UserID: "1",
		Text: "顺便问个问题", TextMessage: true,
	}, out)
	msgs, _ = out.waitCount(t, 2)
	if !strings.Contains(msgs[1], "前台即时回答：顺便问个问题") {
		t.Fatalf("foreground chat blocked or misrouted: %q", msgs[1])
	}

	svc.Handle(ctx, platform.Inbound{
		Platform: "telegram", ChatID: "9", MessageID: "m-list", UserID: "1",
		Text: "/bg list", TextMessage: true,
	}, out)
	msgs, _ = out.waitCount(t, 3)
	if !strings.Contains(msgs[2], "#1 [运行中") || !strings.Contains(msgs[2], "正在执行命令") || strings.Contains(msgs[2], "go list -m all") {
		t.Fatalf("expected generic live activity without raw command in /bg list, got %q", msgs[2])
	}

	// 3. Release bg #1 -> automatically pushes result asking user for confirmation!
	close(bgGate)
	msgs, _ = out.waitCount(t, 4)
	pushedQuestion := msgs[3]
	if !strings.Contains(pushedQuestion, "🧵 后台任务 #1 已完成") || !strings.Contains(pushedQuestion, "请确认是否生成修复补丁（方案 A）") {
		t.Fatalf("expected automatic push of bg result, got %q", pushedQuestion)
	}

	// Foreground main session must still be "fg-sess-main", untouched by bg-sess-101.
	fgChat, _ := svc.Store.Chat(ctx, "telegram", "9")
	if fgChat.SessionID != "fg-sess-main" {
		t.Fatalf("foreground session polluted by bg task: %#v", fgChat)
	}

	// 4. User quote-replies directly to the pushed background message -> wakes bg-sess-101 in background and auto-pushes final answer!
	svc.Handle(ctx, platform.Inbound{
		Platform:    "telegram",
		ChatID:      "9",
		MessageID:   "m-reply-bg",
		UserID:      "1",
		Text:        "确认执行方案 A",
		ReplyToText: pushedQuestion,
		TextMessage: true,
	}, out)
	msgs, _ = out.waitCount(t, 6)
	if !strings.Contains(msgs[4], "已在后台继续执行") {
		t.Fatalf("expected immediate bg continuation ack, got %q", msgs[4])
	}
	if !strings.Contains(msgs[5], "🧵 后台任务 #1 已完成") || !strings.Contains(msgs[5], "已按方案 A 生成补丁并验证通过") {
		t.Fatalf("expected auto-pushed second-turn bg result, got %q", msgs[5])
	}

	// 5. Verify `/bg stop <id>` terminates a running background task cleanly without leaking.
	svc.Handle(ctx, platform.Inbound{
		Platform: "telegram", ChatID: "9", UserID: "1", Text: "/bg 死循环长任务", TextMessage: true,
	}, out)
	out.waitCount(t, 7)
	svc.Handle(ctx, platform.Inbound{
		Platform: "telegram", ChatID: "9", UserID: "1", Text: "/bg stop 2", TextMessage: true,
	}, out)
	msgs, _ = out.waitCount(t, 8)
	if !strings.Contains(msgs[7], "已终止后台任务 #2") {
		t.Fatalf("expected stop confirmation, got %q", msgs[7])
	}
	t2, ok, _ := svc.Store.BgTaskByID(ctx, 2)
	if !ok || t2.Status != "stopped" {
		t.Fatalf("expected bg task #2 marked stopped, got %#v", t2)
	}
}

func TestRecoverInterruptedBackgroundTasksOnRestart(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	out := &buttonCaptureReplier{}
	svc.Senders = map[string]platform.Replier{"telegram": out}

	id, err := svc.Store.AddBgTask(ctx, store.BgTask{
		Platform:  "telegram",
		ChatID:    "9",
		UserID:    "1",
		SessionID: "sess-interrupted-77",
		Model:     "gpt-5.4",
		Prompt:    "重构日志模块",
		Summary:   "重构日志模块",
		Status:    "running",
	})
	if err != nil {
		t.Fatal(err)
	}

	svc.RecoverInterruptedBackgroundTasks(ctx)

	msgs, btns := out.waitCount(t, 1)
	if !strings.Contains(msgs[0], "🧵 后台任务 #1") || !strings.Contains(msgs[0], "服务重启已中断") {
		t.Fatalf("unexpected recovery push: %q", msgs[0])
	}
	if len(btns[0]) == 0 || btns[0][0][0].Command != "/bg continue 1" {
		t.Fatalf("expected /bg continue 1 button on recovery notice, got %#v", btns[0])
	}
	recovered, ok, _ := svc.Store.BgTaskByID(ctx, id)
	if !ok || recovered.Status != "interrupted" {
		t.Fatalf("expected bg task status updated to interrupted, got %#v", recovered)
	}
}
