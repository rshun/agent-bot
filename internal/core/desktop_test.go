package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/group"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/sandbox"
	"github.com/rshun/agent-bot/internal/store"
)

type realtimeProgressReplier struct {
	mu       sync.Mutex
	updates  []string
	finishes []string
	sent     []string
}

func (r *realtimeProgressReplier) ProgressPolicy() (bool, time.Duration) {
	return true, 0
}

func (r *realtimeProgressReplier) Send(_ context.Context, _, text string) error {
	r.mu.Lock()
	r.sent = append(r.sent, text)
	r.mu.Unlock()
	return nil
}

func (r *realtimeProgressReplier) StartProgress(_ context.Context, _ platform.Inbound, text string) (platform.ProgressHandle, error) {
	r.mu.Lock()
	r.updates = append(r.updates, text)
	r.mu.Unlock()
	return &realtimeProgressHandle{parent: r}, nil
}

type realtimeProgressHandle struct {
	parent *realtimeProgressReplier
}

func (h *realtimeProgressHandle) Update(_ context.Context, text string) error {
	h.parent.mu.Lock()
	h.parent.updates = append(h.parent.updates, text)
	h.parent.mu.Unlock()
	return nil
}

func (h *realtimeProgressHandle) Finish(_ context.Context, text string) error {
	h.parent.mu.Lock()
	h.parent.finishes = append(h.parent.finishes, text)
	h.parent.mu.Unlock()
	return nil
}

func (h *realtimeProgressHandle) Delete(_ context.Context) error { return nil }

func TestDesktopProgressZeroThrottleVsTelegram(t *testing.T) {
	svc := &Service{}
	rep := &realtimeProgressReplier{}
	in := platform.Inbound{Platform: platform.Desktop, ChatID: "dm:codex", Text: "hello", TextMessage: true}
	view := svc.startProgress(context.Background(), item{in: in, out: rep})
	if view == nil {
		t.Fatalf("expected desktop progress view to start eagerly")
	}
	view.Show(context.Background(), "正在读取")
	view.Show(context.Background(), "正在写入")
	view.Show(context.Background(), "正在执行命令")
	_ = view.Finish(context.Background(), "完成")

	rep.mu.Lock()
	defer rep.mu.Unlock()
	if len(rep.updates) != 4 {
		t.Fatalf("expected all 4 unthrottled progress updates (start + 3 tool updates), got %d: %v", len(rep.updates), rep.updates)
	}
}

func TestDesktopMemoryAndDirIsolation(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir, "gpt-5.4")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	projADir := filepath.Join(dir, "proj-a")
	projBDir := filepath.Join(dir, "proj-b")
	if err := os.MkdirAll(projADir, 0o750); err != nil {
		t.Fatalf("mkdir projA: %v", err)
	}
	if err := os.MkdirAll(projBDir, 0o750); err != nil {
		t.Fatalf("mkdir projB: %v", err)
	}

	svc := &Service{
		Store: st,
		Sandbox: &sandbox.Manager{
			Path:    filepath.Join(dir, "sandbox.toml"),
			Enabled: false,
			Policy:  sandbox.Policy{Home: dir, DataDir: filepath.Join(dir, "data")},
		},
	}

	ctx := context.Background()
	reqA := "grp:default:proj:projA:req:req1"
	reqB := "grp:default:proj:projB:req:req2"

	// Memory isolation between Requirement A, Requirement B, and Telegram
	if _, err := svc.memoryAdd(ctx, platform.Inbound{Platform: platform.Desktop, ChatID: reqA}, "Req A secret rule"); err != nil {
		t.Fatalf("add mem A: %v", err)
	}
	if _, err := svc.memoryAdd(ctx, platform.Inbound{Platform: platform.Desktop, ChatID: reqB}, "Req B secret rule"); err != nil {
		t.Fatalf("add mem B: %v", err)
	}
	if _, err := svc.memoryAdd(ctx, platform.Inbound{Platform: platform.Telegram, ChatID: "12345"}, "Telegram global rule"); err != nil {
		t.Fatalf("add mem TG: %v", err)
	}

	memA := svc.chatMemories(ctx, platform.Desktop, reqA)
	memB := svc.chatMemories(ctx, platform.Desktop, reqB)
	memTG := svc.chatMemories(ctx, platform.Telegram, "12345")

	if len(memA) != 1 || memA[0] != "Req A secret rule" {
		t.Fatalf("Req A memories leaked: %v", memA)
	}
	if len(memB) != 1 || memB[0] != "Req B secret rule" {
		t.Fatalf("Req B memories leaked: %v", memB)
	}
	if len(memTG) != 1 || memTG[0] != "Telegram global rule" {
		t.Fatalf("Telegram memories contaminated by desktop: %v", memTG)
	}

	// Project-scoped directory write isolation
	if _, rwA, err := svc.SyncDesktopChatContext(ctx, reqA, "projA", "Project A", projADir, "Use Go 1.26", []string{projADir}); err != nil {
		t.Fatalf("sync context A: %v", err)
	} else if len(rwA) != 1 || rwA[0] != projADir {
		t.Fatalf("unexpected rwA: %v", rwA)
	}
	if _, rwB, err := svc.SyncDesktopChatContext(ctx, reqB, "projB", "Project B", projBDir, "Use Vue 3", []string{projBDir}); err != nil {
		t.Fatalf("sync context B: %v", err)
	} else if len(rwB) != 1 || rwB[0] != projBDir {
		t.Fatalf("unexpected rwB: %v", rwB)
	}

	_, _, gotA, _ := svc.fileAccessForChat(ctx, platform.Desktop, reqA)
	_, _, gotB, _ := svc.fileAccessForChat(ctx, platform.Desktop, reqB)
	if len(gotA) != 1 || gotA[0] != projADir {
		t.Fatalf("expected isolated projADir for reqA, got %v", gotA)
	}
	if len(gotB) != 1 || gotB[0] != projBDir {
		t.Fatalf("expected isolated projBDir for reqB, got %v", gotB)
	}

	promptA := svc.withProjectContext(ctx, platform.Desktop, reqA, "Implement feature")
	if !strings.Contains(promptA, "Project A") || !strings.Contains(promptA, "Use Go 1.26") || strings.Contains(promptA, "Project B") {
		t.Fatalf("unexpected project context injection: %s", promptA)
	}
}

type stubDirectEngine struct{}

func (stubDirectEngine) Reply(_ context.Context, opts engine.ReplyOptions) (engine.HeadlessResult, error) {
	return engine.HeadlessResult{Text: "handled:" + opts.Prompt, SessionID: "sess-1"}, nil
}
func (stubDirectEngine) Models(context.Context) (engine.ModelList, error) {
	return engine.ModelList{Default: "gpt-5.4", Names: []string{"gpt-5.4"}}, nil
}
func (stubDirectEngine) Allowance(context.Context) (engine.Allowance, error) {
	return engine.Allowance{}, nil
}
func (stubDirectEngine) EngineName() string  { return "codex" }
func (stubDirectEngine) DisplayName() string { return "Codex" }

func TestDirectBotCallbackDoesNotBroadcastToGroupBus(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir, "gpt-5.4")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	bus, err := group.Open(filepath.Join(dir, "bus"))
	if err != nil {
		t.Fatalf("open group bus: %v", err)
	}
	defer bus.Close()

	svc := &Service{
		Store:        st,
		Engine:       stubDirectEngine{},
		GroupBus:     bus,
		AllowedUsers: map[string]map[string]struct{}{platform.Desktop: {"local-user": {}}},
		AdminUsers:   map[string]map[string]struct{}{platform.Desktop: {"local-user": {}}},
	}
	rep := &realtimeProgressReplier{}
	in := platform.Inbound{
		Platform:          platform.Desktop,
		ChatID:            "grp:default:proj:p1:req:r1",
		MessageID:         "cb-1",
		UserID:            "local-user",
		Text:              "confirm deploy",
		TextMessage:       true,
		IsGroup:           true,
		DirectBotCallback: true,
	}
	svc.Handle(context.Background(), in, rep)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rep.mu.Lock()
		done := len(rep.finishes) > 0 || len(rep.sent) > 0
		rep.mu.Unlock()
		if done {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rep.mu.Lock()
	defer rep.mu.Unlock()
	if len(rep.finishes) == 0 && len(rep.sent) == 0 {
		t.Fatalf("expected direct callback to be handled locally")
	}
	// Verify no message was broadcast into the shared group bus for peer bots to pick up.
	claimed, err := bus.TryAcquireTurn(context.Background(), platform.Desktop, in.ChatID, "antigravity", map[string]struct{}{"local-user": {}}, time.Minute)
	if err != nil {
		t.Fatalf("TryAcquireTurn: %v", err)
	}
	if claimed != nil {
		t.Fatalf("expected peer bot NOT to be triggered by DirectBotCallback, got claimed turn: %+v", claimed)
	}
}
