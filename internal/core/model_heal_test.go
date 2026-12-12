package core

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	engpkg "github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/group"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/store"
)

type dynamicModelEngine struct {
	mu           sync.Mutex
	defaultModel string
	calls        []engpkg.ReplyOptions
	modelsCalls  int
	modelsFn     func(ctx context.Context) (engpkg.ModelList, error)
	replyFn      func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error)
}

func (e *dynamicModelEngine) EngineName() string  { return "codex" }
func (e *dynamicModelEngine) DisplayName() string { return "Codex" }

func (e *dynamicModelEngine) DefaultModelName() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.defaultModel
}

func (e *dynamicModelEngine) SetDefaultModel(model string) {
	e.mu.Lock()
	e.defaultModel = strings.TrimSpace(model)
	e.mu.Unlock()
}

func (e *dynamicModelEngine) Reply(_ context.Context, opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
	e.mu.Lock()
	e.calls = append(e.calls, opts)
	fn := e.replyFn
	e.mu.Unlock()
	if fn != nil {
		return fn(opts)
	}
	return engpkg.HeadlessResult{Text: "ok", SessionID: opts.SessionID}, nil
}

func (e *dynamicModelEngine) Models(ctx context.Context) (engpkg.ModelList, error) {
	e.mu.Lock()
	e.modelsCalls++
	fn := e.modelsFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return engpkg.ModelList{Default: "gpt-6.2", Current: "gpt-6.2", Names: []string{"gpt-6.2", "gpt-6.1"}}, nil
}

func (e *dynamicModelEngine) Allowance(context.Context) (engpkg.Allowance, error) {
	return engpkg.Allowance{}, nil
}

func TestResolveStartupDefaultModelPriorityAndFallback(t *testing.T) {
	t.Run("priority Default -> Current -> Names[0] syncs Engine and Store", func(t *testing.T) {
		cases := []struct {
			name string
			list engpkg.ModelList
			want string
		}{
			{
				name: "prefers Default",
				list: engpkg.ModelList{Default: "gpt-6.2-pro", Current: "gpt-6.1", Names: []string{"gpt-6.0", "gpt-6.2-pro"}},
				want: "gpt-6.2-pro",
			},
			{
				name: "falls back to Current",
				list: engpkg.ModelList{Current: "gpt-6.1", Names: []string{"gpt-6.0", "gpt-6.1"}},
				want: "gpt-6.1",
			},
			{
				name: "falls back to Names[0]",
				list: engpkg.ModelList{Names: []string{"gpt-6.0-fast", "gpt-5.9"}},
				want: "gpt-6.0-fast",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				db, err := store.Open(t.TempDir(), "gpt-5.4")
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()

				eng := &dynamicModelEngine{
					defaultModel: "gpt-5.4",
					modelsFn: func(context.Context) (engpkg.ModelList, error) {
						return tc.list, nil
					},
				}
				got := ResolveStartupDefaultModel(context.Background(), eng, db, "gpt-5.4", time.Second)
				if got != tc.want {
					t.Fatalf("got %q, want %q", got, tc.want)
				}
				if eng.DefaultModelName() != tc.want {
					t.Fatalf("engine default = %q, want %q", eng.DefaultModelName(), tc.want)
				}
				if db.DefaultModel() != tc.want {
					t.Fatalf("store default = %q, want %q", db.DefaultModel(), tc.want)
				}
			})
		}
	})

	t.Run("timeout or error smoothly falls back without blocking", func(t *testing.T) {
		db, err := store.Open(t.TempDir(), "gpt-5.4")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		eng := &dynamicModelEngine{
			defaultModel: "gpt-5.4",
			modelsFn: func(ctx context.Context) (engpkg.ModelList, error) {
				<-ctx.Done()
				return engpkg.ModelList{}, ctx.Err()
			},
		}
		start := time.Now()
		got := ResolveStartupDefaultModel(context.Background(), eng, db, "gpt-5.4", 40*time.Millisecond)
		elapsed := time.Since(start)
		if elapsed > time.Second {
			t.Fatalf("startup probe blocked too long: %v", elapsed)
		}
		if got != "gpt-5.4" || eng.DefaultModelName() != "gpt-5.4" || db.DefaultModel() != "gpt-5.4" {
			t.Fatalf("unexpected fallback state: got=%q eng=%q db=%q", got, eng.DefaultModelName(), db.DefaultModel())
		}
	})
}

func TestIsModelUnavailableError(t *testing.T) {
	positives := []string{
		"The model `gpt-4.5-preview` does not exist or you do not have access to it.",
		"Error: model 'gemini-3-pro' not found",
		"models/gemini-3-pro is not supported for generateContent",
		"model 'grok-3' has been deprecated",
		"The model `llama3-70b` has been decommissioned",
		"Error: Couldn't set model 'unsupported-model': Invalid params: unknown model id",
		"Invalid model name.",
		"error code: model_not_found",
		"Session s1: model 'gpt-4' does not exist",
	}
	for _, msg := range positives {
		if !isModelUnavailableError(errors.New(msg)) {
			t.Errorf("expected isModelUnavailableError=true for %q", msg)
		}
	}
	// Ensure a model error mentioning "session" is not misclassified as sessionMissing.
	if sessionMissing(errors.New("Session s1: model 'gpt-4' not found")) {
		t.Fatal("model error mentioning session should not trigger sessionMissing")
	}

	negatives := []string{
		"Rate limit reached for model gpt-5.4, try again in 20s",
		"You have hit the quota for model gemini-4-neon-high",
		"The model is currently overloaded",
		"Model service temporarily unavailable (503)",
		"Session test-session not found",
		"Conversation conv-123 does not exist",
		"Codex CLI timed out.",
		"Request stopped.",
		"Unauthorized: authentication required",
	}
	for _, msg := range negatives {
		if isModelUnavailableError(errors.New(msg)) {
			t.Errorf("expected isModelUnavailableError=false for %q", msg)
		}
	}
}

func TestPrivateChatModelSelfHealAndLoopGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("resumed private session heals deprecated model, preserves session, and shows notice", func(t *testing.T) {
		db, err := store.Open(t.TempDir(), "gpt-4.5-old")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		// Seed an existing session using a deprecated model.
		if err := db.SetModel(ctx, platform.Telegram, "chat-1", "gpt-4.5-old"); err != nil {
			t.Fatal(err)
		}
		if err := db.StartSession(ctx, platform.Telegram, "chat-1", "sess-existing-1", ""); err != nil {
			t.Fatal(err)
		}

		eng := &dynamicModelEngine{
			defaultModel: "gpt-4.5-old",
			modelsFn: func(context.Context) (engpkg.ModelList, error) {
				return engpkg.ModelList{
					Default: "gpt-6.2",
					Current: "gpt-6.2",
					Names:   []string{"gpt-6.2", "gpt-6.1"},
				}, nil
			},
			replyFn: func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
				if opts.Model == "gpt-4.5-old" {
					return engpkg.HeadlessResult{}, &engpkg.RunError{Message: "The model `gpt-4.5-old` has been deprecated and does not exist."}
				}
				return engpkg.HeadlessResult{Text: "这是用新模型的回复", SessionID: opts.SessionID}, nil
			},
		}

		svc := &Service{
			Store:        db,
			Engine:       eng,
			AllowedUsers: map[string]map[string]struct{}{platform.Telegram: {"u1": {}}},
		}
		rec := &recorder{}
		svc.Handle(ctx, platform.Inbound{
			Platform: platform.Telegram, ChatID: "chat-1", UserID: "u1", Text: "继续聊", TextMessage: true,
		}, capture{rec})

		got := rec.wait(t, 1)
		if !strings.Contains(got[0], "gpt-4.5-old") || !strings.Contains(got[0], "gpt-6.2") || !strings.Contains(got[0], "这是用新模型的回复") {
			t.Fatalf("expected private switch notice + reply, got: %q", got[0])
		}

		savedChat, err := db.Chat(ctx, platform.Telegram, "chat-1")
		if err != nil {
			t.Fatal(err)
		}
		if savedChat.Model != "gpt-6.2" || savedChat.SessionID != "sess-existing-1" {
			t.Fatalf("expected healed model gpt-6.2 on preserved session sess-existing-1, got %+v", savedChat)
		}
		eng.mu.Lock()
		defer eng.mu.Unlock()
		if len(eng.calls) != 2 || eng.calls[0].Model != "gpt-4.5-old" || eng.calls[1].Model != "gpt-6.2" || eng.calls[1].NewSession {
			t.Fatalf("unexpected engine calls: %#v", eng.calls)
		}
	})

	t.Run("at most 1 self-heal retry prevents infinite loop", func(t *testing.T) {
		db, err := store.Open(t.TempDir(), "retired-a")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		eng := &dynamicModelEngine{
			defaultModel: "retired-a",
			modelsFn: func(context.Context) (engpkg.ModelList, error) {
				return engpkg.ModelList{Default: "retired-b", Names: []string{"retired-b"}}, nil
			},
			replyFn: func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
				return engpkg.HeadlessResult{}, &engpkg.RunError{Message: "model '" + opts.Model + "' not found"}
			},
		}
		svc := &Service{
			Store:        db,
			Engine:       eng,
			AllowedUsers: map[string]map[string]struct{}{platform.Telegram: {"u1": {}}},
		}
		rec := &recorder{}
		svc.Handle(ctx, platform.Inbound{
			Platform: platform.Telegram, ChatID: "chat-loop", UserID: "u1", Text: "hello", TextMessage: true,
		}, capture{rec})

		got := rec.wait(t, 1)
		if !strings.Contains(got[0], "处理失败") {
			t.Fatalf("expected user-facing error after single retry, got: %q", got[0])
		}
		eng.mu.Lock()
		defer eng.mu.Unlock()
		if len(eng.calls) != 2 || eng.modelsCalls != 1 {
			t.Fatalf("expected exactly 2 Reply calls and 1 Models call, got reply=%d models=%d", len(eng.calls), eng.modelsCalls)
		}
	})
}

func TestGroupChatModelSelfHealSeamless(t *testing.T) {
	t.Run("GroupBus multi-agent group chat heals silently without switch banner", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		busDir := t.TempDir()
		groupID := "-100998877"

		db, err := store.Open(t.TempDir(), "gemini-3-retired")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.SetModel(ctx, platform.Telegram, groupID, "gemini-3-retired"); err != nil {
			t.Fatal(err)
		}
		if err := db.StartSession(ctx, platform.Telegram, groupID, "grp-sess-1", ""); err != nil {
			t.Fatal(err)
		}

		bus, err := group.Open(busDir)
		if err != nil {
			t.Fatal(err)
		}
		defer bus.Close()

		var outMu sync.Mutex
		var groupMsgs []string
		replier := replierFunc(func(_ context.Context, _, text string) error {
			outMu.Lock()
			groupMsgs = append(groupMsgs, text)
			outMu.Unlock()
			return nil
		})

		eng := &dynamicModelEngine{
			defaultModel: "gemini-3-retired",
			modelsFn: func(context.Context) (engpkg.ModelList, error) {
				return engpkg.ModelList{
					Default: "gemini-4-neon-high",
					Names:   []string{"gemini-4-neon-high", "gemini-4-carbon-medium"},
				}, nil
			},
			replyFn: func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
				if opts.Model == "gemini-3-retired" {
					return engpkg.HeadlessResult{}, &engpkg.RunError{Message: "The model gemini-3-retired is decommissioned"}
				}
				return engpkg.HeadlessResult{Text: "群内无感切换后的正常讨论发言", SessionID: opts.SessionID}, nil
			},
		}

		svc := &Service{
			Store:         db,
			Engine:        eng,
			GroupBus:      bus,
			GroupMaxTurns: 4,
			GroupMode:     group.ModeMention,
			AllowedUsers:  map[string]map[string]struct{}{platform.Telegram: {"u1": {}}},
			AllowedGroups: map[string]map[string]struct{}{platform.Telegram: {groupID: {}}},
			BotProfiles:   map[string]group.PeerInfo{platform.Telegram: {BotUsername: "codex_bot"}},
			Senders:       map[string]platform.Replier{platform.Telegram: replier},
		}
		svc.StartGroupCoordinator(ctx)

		svc.Handle(ctx, platform.Inbound{
			Platform:    platform.Telegram,
			ChatID:      groupID,
			MessageID:   "m1",
			UserID:      "u1",
			SenderName:  "Alice",
			IsGroup:     true,
			Text:        "@codex_bot 大家怎么看？",
			TextMessage: true,
		}, replier)

		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			outMu.Lock()
			n := len(groupMsgs)
			outMu.Unlock()
			if n >= 1 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}

		outMu.Lock()
		gotMsgs := append([]string(nil), groupMsgs...)
		outMu.Unlock()
		if len(gotMsgs) != 1 || gotMsgs[0] != "群内无感切换后的正常讨论发言" {
			t.Fatalf("expected seamless group reply without switch notice, got: %#v", gotMsgs)
		}

		healedChat, err := db.Chat(ctx, platform.Telegram, groupID)
		if err != nil {
			t.Fatal(err)
		}
		if healedChat.Model != "gemini-4-neon-high" {
			t.Fatalf("expected group store model healed to gemini-4-neon-high, got %q", healedChat.Model)
		}
	})

	t.Run("single-instance group chat without GroupBus also heals silently", func(t *testing.T) {
		ctx := context.Background()
		groupID := "-100112233"

		db, err := store.Open(t.TempDir(), "grok-3-old")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.SetModel(ctx, platform.Telegram, groupID, "grok-3-old"); err != nil {
			t.Fatal(err)
		}

		eng := &dynamicModelEngine{
			defaultModel: "grok-3-old",
			modelsFn: func(context.Context) (engpkg.ModelList, error) {
				return engpkg.ModelList{Default: "grok-4.7", Names: []string{"grok-4.7"}}, nil
			},
			replyFn: func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
				if opts.Model == "grok-3-old" {
					return engpkg.HeadlessResult{}, &engpkg.RunError{Message: "model grok-3-old is not supported"}
				}
				return engpkg.HeadlessResult{Text: "单实例群聊正常回复", SessionID: opts.SessionID}, nil
			},
		}

		svc := &Service{
			Store:         db,
			Engine:        eng,
			AllowedUsers:  map[string]map[string]struct{}{platform.Telegram: {"u1": {}}},
			AllowedGroups: map[string]map[string]struct{}{platform.Telegram: {groupID: {}}},
		}
		rec := &recorder{}
		svc.Handle(ctx, platform.Inbound{
			Platform:    platform.Telegram,
			ChatID:      groupID,
			MessageID:   "m2",
			UserID:      "u1",
			IsGroup:     true,
			Text:        "测试单实例群聊",
			TextMessage: true,
		}, capture{rec})

		got := rec.wait(t, 1)
		if got[0] != "单实例群聊正常回复" {
			t.Fatalf("expected silent heal in single-bot group chat, got: %q", got[0])
		}
		healedChat, _ := db.Chat(ctx, platform.Telegram, groupID)
		if healedChat.Model != "grok-4.7" {
			t.Fatalf("expected group model healed to grok-4.7, got %q", healedChat.Model)
		}
	})
}
