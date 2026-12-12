package core

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	engpkg "github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/group"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/store"
)

type routedRecorder struct {
	mu   sync.Mutex
	msgs []routedMsg
}

type routedMsg struct {
	chatID string
	text   string
}

func (r *routedRecorder) Send(_ context.Context, chatID, text string) error {
	r.mu.Lock()
	r.msgs = append(r.msgs, routedMsg{chatID: chatID, text: text})
	r.mu.Unlock()
	return nil
}

func (r *routedRecorder) waitCount(t *testing.T, n int) []routedMsg {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		cur := len(r.msgs)
		if cur >= n {
			out := append([]routedMsg(nil), r.msgs...)
			r.mu.Unlock()
			return out
		}
		r.mu.Unlock()
		time.Sleep(15 * time.Millisecond)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t.Fatalf("timed out waiting for %d routed messages; got %d: %#v", n, len(r.msgs), r.msgs)
	return nil
}

func (r *routedRecorder) reset() {
	r.mu.Lock()
	r.msgs = nil
	r.mu.Unlock()
}

func TestTopicLevelSessionAndModelIsolation(t *testing.T) {
	ctx := context.Background()
	svc, eng := testService(t)
	groupID := "-100556677"
	svc.AllowedUsers = map[string]map[string]struct{}{
		platform.Telegram: {"u1": {}},
	}
	svc.AllowedGroups = map[string]map[string]struct{}{
		platform.Telegram: {groupID: {}},
	}

	eng.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		return engpkg.HeadlessResult{
			SessionID: opts.SessionID,
			Text:      "model=" + opts.Model + " prompt=" + opts.Prompt,
		}, nil
	}

	out := &routedRecorder{}

	// 1. Switch model ONLY inside the "技术" topic (ThreadID 42), leaving "Amazon" topic (ThreadID 88) on default.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, ThreadID: "42", TopicName: "技术",
		MessageID: "1", UserID: "u1", IsGroup: true, Text: "/model gpt-5.4-pro", TextMessage: true,
	}, out)
	msgs := out.waitCount(t, 1)
	if !strings.Contains(msgs[0].text, "已切换到 gpt-5.4-pro") || msgs[0].chatID != "-100556677#topic:42" {
		t.Fatalf("unexpected topic /model reply: %#v", msgs[0])
	}

	// 2. Chat in "技术" topic vs "Amazon" topic -> completely separate sessions and models.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, ThreadID: "42", TopicName: "技术",
		MessageID: "2", UserID: "u1", IsGroup: true, Text: "讨论后端架构", TextMessage: true,
	}, out)
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, ThreadID: "88", TopicName: "Amazon",
		MessageID: "3", UserID: "u1", IsGroup: true, Text: "检查订单库存", TextMessage: true,
	}, out)

	msgs = out.waitCount(t, 3)
	chatTech, err := svc.Store.Chat(ctx, platform.Telegram, "-100556677#topic:42")
	if err != nil {
		t.Fatal(err)
	}
	chatAmz, err := svc.Store.Chat(ctx, platform.Telegram, "-100556677#topic:88")
	if err != nil {
		t.Fatal(err)
	}
	if chatTech.SessionID == "" || chatAmz.SessionID == "" || chatTech.SessionID == chatAmz.SessionID {
		t.Fatalf("expected distinct sessions per topic, got tech=%q amazon=%q", chatTech.SessionID, chatAmz.SessionID)
	}
	if chatTech.Model != "gpt-5.4-pro" || chatAmz.Model == "gpt-5.4-pro" {
		t.Fatalf("expected isolated models per topic, got tech=%q amazon=%q", chatTech.Model, chatAmz.Model)
	}

	// 3. Multi-agent GroupBus also inherits parent group enablement and isolates rooms per topic.
	bus, err := group.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	ctxBus, cancelBus := context.WithCancel(ctx)
	defer cancelBus()
	svc.GroupBus = bus
	svc.Senders = map[string]platform.Replier{platform.Telegram: out}
	svc.StartGroupCoordinator(ctxBus)
	out.reset()

	svc.Handle(ctxBus, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, ThreadID: "42", TopicName: "技术",
		MessageID: "10", UserID: "u1", SenderName: "Alice", IsGroup: true, Text: "@agent 话题内多Bot测试", TextMessage: true,
	}, out)
	busOut := out.waitCount(t, 1)
	if busOut[0].chatID != "-100556677#topic:42" {
		t.Fatalf("GroupBus reply routed to wrong topic: %#v", busOut[0])
	}
}

func TestPerTaskTopicDestinationAndTaskListDisplay(t *testing.T) {
	ctx := context.Background()
	svc, eng := testService(t)
	svc.Location = taskZone
	svc.TaskLimit = 20
	svc.TaskMinInterval = time.Hour
	svc.Now = func() time.Time { return taskNow }

	groupID := "-100778899"
	svc.AllowedUsers = map[string]map[string]struct{}{
		platform.Telegram: {"1": {}},
		platform.Feishu:   {"ou_1": {}},
	}
	svc.AllowedGroups = map[string]map[string]struct{}{
		platform.Telegram: {groupID: {}},
		platform.Feishu:   {"oc_ops": {}},
	}
	tgOut := &routedRecorder{}
	fsOut := &routedRecorder{}
	svc.Senders = map[string]platform.Replier{
		platform.Telegram: tgOut,
		platform.Feishu:   fsOut,
	}

	// 1. Auto-discover Telegram Forum Topics "技术" (thread 42) and "Amazon" (thread 88),
	//    plus manually bind Feishu group "oc_ops" as "运维" even without GroupBus enabled.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, ThreadID: "42", TopicName: "技术",
		MessageID: "1", UserID: "1", IsGroup: true, Text: "/dest list", TextMessage: true,
	}, tgOut)
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: groupID, ThreadID: "88", TopicName: "Amazon",
		MessageID: "2", UserID: "1", IsGroup: true, Text: "/dest list", TextMessage: true,
	}, tgOut)
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Feishu, ChatID: "oc_ops",
		MessageID: "om_1", UserID: "ou_1", IsGroup: true, Text: "/dest bind 运维", TextMessage: true,
	}, fsOut)

	tgOut.waitCount(t, 2)
	fsBind := fsOut.waitCount(t, 1)
	if !strings.Contains(fsBind[0].text, "已将当前群聊登记为推送目的地「运维」") {
		t.Fatalf("unexpected /dest bind reply: %q", fsBind[0].text)
	}
	tgOut.reset()
	fsOut.reset()

	// 2. Create Task #1 targeted to Telegram "技术" topic via natural language,
	//    Task #2 targeted to Telegram "Amazon" topic via `-d Amazon`,
	//    and Task #3 as default all-platform private DM.
	eng.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		if opts.JSONSchema != "" {
			if strings.Contains(opts.Prompt, "Request: 每天9点汇总技术早报") {
				return engpkg.HeadlessResult{
					SessionID:  opts.SessionID,
					Structured: json.RawMessage(`{"action":"create","task_id":0,"kind":"daily","at":"","time":"09:00","times":[],"weekdays":[],"month_days":[],"every_minutes":0,"date_file":"","cron":"","target_platform":"telegram","target_destination":"技术","prompt":"汇总技术早报","summary":"每天 09:00：汇总技术早报","error":""}`),
				}, nil
			}
			return engpkg.HeadlessResult{
				SessionID:  opts.SessionID,
				Structured: json.RawMessage(`{"action":"create","task_id":0,"kind":"daily","at":"","time":"10:00","times":[],"weekdays":[],"month_days":[],"every_minutes":0,"date_file":"","cron":"","target_platform":"none","target_destination":"","prompt":"私人日程提醒","summary":"每天 10:00：私人日程提醒","error":""}`),
			}, nil
		}
		return engpkg.HeadlessResult{SessionID: opts.SessionID, Text: "执行产出：" + opts.Prompt}, nil
	}

	dmOut := &routedRecorder{}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1", Text: "/task 每天9点汇总技术早报，发到技术话题", TextMessage: true,
	}, dmOut)
	c1 := dmOut.waitCount(t, 1)
	if !strings.Contains(c1[0].text, "Telegram · #技术") {
		t.Fatalf("expected #技术 destination in task #1 confirmation, got %q", c1[0].text)
	}

	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1", Text: "/task cron -d Amazon 0 11 * * * 检查Amazon订单通知", TextMessage: true,
	}, dmOut)
	c2 := dmOut.waitCount(t, 2)
	if !strings.Contains(c2[1].text, "Telegram · #Amazon") {
		t.Fatalf("expected #Amazon destination in task #2 confirmation, got %q", c2[1].text)
	}

	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1", Text: "/task 每天10点私人日程提醒", TextMessage: true,
	}, dmOut)
	dmOut.waitCount(t, 3)
	dmOut.reset()

	// 3. `/task list` shows each task's exact destination clearly.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1", Text: "/task list", TextMessage: true,
	}, dmOut)
	listReply := dmOut.waitCount(t, 1)[0].text
	for _, want := range []string{
		"#1 [TG · #技术] 每天 09:00：汇总技术早报",
		"#2 [TG · #Amazon] Cron (0 11 * * *)：检查Amazon订单通知",
		"#3 每天 10:00：私人日程提醒（下次 10-19 10:00） [全平台私聊]",
	} {
		if !strings.Contains(listReply, want) {
			t.Fatalf("missing %q in /task list:\n%s", want, listReply)
		}
	}
	dmOut.reset()

	// 4. Execute Task #1 and Task #2 -> delivered strictly to their respective Telegram topics (42 and 88), never cross-posted!
	svc.Now = func() time.Time { return time.Date(2026, 10, 19, 11, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := svc.RunTaskByID(ctx, 2); err != nil {
		t.Fatal(err)
	}
	delivered := tgOut.waitCount(t, 2)
	if delivered[0].chatID != "-100778899#topic:42" || !strings.Contains(delivered[0].text, "汇总技术早报") {
		t.Fatalf("task #1 delivered to wrong destination: %#v", delivered[0])
	}
	if delivered[1].chatID != "-100778899#topic:88" || !strings.Contains(delivered[1].text, "检查Amazon订单通知") {
		t.Fatalf("task #2 delivered to wrong destination: %#v", delivered[1])
	}
	fsOut.mu.Lock()
	fsCount := len(fsOut.msgs)
	fsOut.mu.Unlock()
	if fsCount != 0 {
		t.Fatalf("topic-pinned Telegram tasks must not mirror to Feishu, got %d messages", fsCount)
	}

	// 5. Reassign Task #1 to Feishu "运维" group via `/task dest 1 运维`, and verify `/task dest 1 dm` restores DM.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1", Text: "/task dest 1 运维", TextMessage: true,
	}, dmOut)
	rebound := dmOut.waitCount(t, 1)[0].text
	if !strings.Contains(rebound, "飞书 · 运维") {
		t.Fatalf("expected Feishu 运维 destination confirmation, got %q", rebound)
	}
	dmOut.reset()

	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1", Text: "/task dest 1 all", TextMessage: true,
	}, dmOut)
	restored := dmOut.waitCount(t, 1)[0].text
	if !strings.Contains(restored, "全平台私聊推送") {
		t.Fatalf("expected all-platform DM restore confirmation, got %q", restored)
	}
}

func TestModelAllAndRateLimitFallbackChain(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir(), "gemini-4-carbon-high")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Seed private chat, group chat, and topic chat with older models.
	_ = db.SetModel(ctx, platform.Telegram, "u1", "old-model-a")
	_ = db.SetModel(ctx, platform.Telegram, "-1001", "old-model-b")
	_ = db.SetModel(ctx, platform.Telegram, "-1001#topic:42", "old-model-c")

	now := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	rateLimitPrimary := true
	var rlMu sync.Mutex
	isRateLimited := func() bool {
		rlMu.Lock()
		defer rlMu.Unlock()
		return rateLimitPrimary
	}
	setRateLimited := func(v bool) {
		rlMu.Lock()
		rateLimitPrimary = v
		rlMu.Unlock()
	}

	eng := &dynamicModelEngine{
		defaultModel: "old-model-a",
		modelsFn: func(context.Context) (engpkg.ModelList, error) {
			return engpkg.ModelList{
				Default: "gemini-4-neon-high",
				Names:   []string{"gemini-4-neon-high", "gemini-4-carbon-medium", "gemini-4-hydrogen-medium"},
			}, nil
		},
		replyFn: func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
			if opts.Model == "gemini-4-neon-high" && isRateLimited() {
				return engpkg.HeadlessResult{}, &engpkg.RunError{
					Message: "RESOURCE_EXHAUSTED (code 429): Quota exceeded / rate limit reached for gemini-4-neon-high",
				}
			}
			return engpkg.HeadlessResult{
				SessionID: opts.SessionID,
				Text:      "回答来自 " + opts.Model,
			}, nil
		},
	}

	svc := &Service{
		Store:          db,
		Engine:         eng,
		FallbackModels: []string{"gemini-4-carbon-medium", "gemini-4-hydrogen-medium"},
		ModelCooldown:  5 * time.Minute,
		Now:            getNow,
		AllowedUsers:   map[string]map[string]struct{}{platform.Telegram: {"u1": {}}},
	}

	// 1. `/model all gemini-4-neon-high` updates default + all 3 seeded conversations and persists across restart.
	rec := &recorder{}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "u1", UserID: "u1", Text: "/model all gemini-4-neon-high", TextMessage: true,
	}, capture{rec})
	got := rec.wait(t, 1)
	if !strings.Contains(got[0], "已全局切换默认模型为 gemini-4-neon-high") || !strings.Contains(got[0], "3 个") {
		t.Fatalf("unexpected /model all reply: %q", got[0])
	}
	for _, cid := range []string{"u1", "-1001", "-1001#topic:42"} {
		c, _ := db.Chat(ctx, platform.Telegram, cid)
		if c.Model != "gemini-4-neon-high" {
			t.Fatalf("chat %s model = %q, want gemini-4-neon-high", cid, c.Model)
		}
	}
	freshEng := &dynamicModelEngine{defaultModel: "old"}
	if restored, ok := ApplyPersistedDefaultModel(ctx, freshEng, db); !ok || restored != "gemini-4-neon-high" || freshEng.DefaultModelName() != "gemini-4-neon-high" {
		t.Fatalf("ApplyPersistedDefaultModel failed: ok=%v restored=%q", ok, restored)
	}

	// 2. Turn 1 hits HTTP 429 on gemini-4-neon-high -> automatically falls back to gemini-4-carbon-medium with notice,
	//    while keeping chat.Model == gemini-4-neon-high!
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "u1", UserID: "u1", Text: "帮我分析一下日志", TextMessage: true,
	}, capture{rec})
	got = rec.wait(t, 2)
	if !strings.Contains(got[1], "回答来自 gemini-4-carbon-medium") || !strings.Contains(got[1], "⚡ 主模型 gemini-4-neon-high 触发限流或额度限制") {
		t.Fatalf("expected fallback reply + notice, got:\n%s", got[1])
	}
	cAfter, _ := db.Chat(ctx, platform.Telegram, "u1")
	if cAfter.Model != "gemini-4-neon-high" {
		t.Fatalf("temporary 429 fallback must NOT overwrite primary chat.Model, got %q", cAfter.Model)
	}

	// 3. Turn 2 within 5m cooldown skips gemini-4-neon-high directly (only 1 engine call instead of 2!).
	eng.mu.Lock()
	callsBeforeTurn2 := len(eng.calls)
	eng.mu.Unlock()
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "u1", UserID: "u1", Text: "继续分析", TextMessage: true,
	}, capture{rec})
	got = rec.wait(t, 3)
	eng.mu.Lock()
	callsInTurn2 := len(eng.calls) - callsBeforeTurn2
	eng.mu.Unlock()
	if callsInTurn2 != 1 || !strings.Contains(got[2], "回答来自 gemini-4-carbon-medium") {
		t.Fatalf("expected cooldown to skip primary directly in 1 call, got calls=%d reply=%q", callsInTurn2, got[2])
	}

	// 4. Advance clock past cooldown and clear rate limit -> automatically resumes primary gemini-4-neon-high without notice!
	advanceClock(6 * time.Minute)
	setRateLimited(false)
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "u1", UserID: "u1", Text: "现在恢复了吗", TextMessage: true,
	}, capture{rec})
	got = rec.wait(t, 4)
	if got[3] != "回答来自 gemini-4-neon-high" {
		t.Fatalf("expected primary model resumed cleanly after cooldown, got %q", got[3])
	}
}

func TestMultiBotGroupDestBindSyncsAllPeersAndTasksAlias(t *testing.T) {
	ctx := context.Background()
	bus, err := group.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	groupID := "-100881122"
	grokSvc, _ := testService(t)
	grokSvc.Engine = &namedFakeEngine{fakeEngine: &fakeEngine{}, name: "grok", displayName: "Grok"}
	grokSvc.GroupBus = bus
	grokSvc.AllowedUsers = map[string]map[string]struct{}{platform.Telegram: {"u1": {}}}
	grokSvc.AllowedGroups = map[string]map[string]struct{}{platform.Telegram: {groupID: {}}}

	codexSvc, _ := testService(t)
	codexSvc.Engine = &namedFakeEngine{fakeEngine: &fakeEngine{}, name: "codex", displayName: "Codex"}
	codexSvc.GroupBus = bus
	codexSvc.AllowedUsers = map[string]map[string]struct{}{platform.Telegram: {"u1": {}}}
	codexSvc.AllowedGroups = map[string]map[string]struct{}{platform.Telegram: {groupID: {}}}
	codexOut := &routedRecorder{}
	codexSvc.Senders = map[string]platform.Replier{platform.Telegram: codexOut}

	// Seed task #1 inside codexSvc's isolated SQLite database.
	_, err = codexSvc.Store.AddTask(ctx, store.Task{
		Platform: platform.Telegram,
		ChatID:   "u1",
		UserID:   "u1",
		Spec:     `{"kind":"daily","time":"09:00"}`,
		Prompt:   "每日汇总",
		Summary:  "每天 09:00：每日汇总",
		NextRun:  time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}

	groupOut := &routedRecorder{}
	bindMsg := platform.Inbound{
		Platform:    platform.Telegram,
		ChatID:      groupID,
		ThreadID:    "77",
		MessageID:   "901",
		UserID:      "u1",
		IsGroup:     true,
		Text:        "/dest bind gpt",
		TextMessage: true,
	}
	// Grok polls first and wins ClaimCommandOnce; Codex polls second!
	grokSvc.Handle(ctx, bindMsg, groupOut)
	codexSvc.Handle(ctx, bindMsg, groupOut)

	msgs := groupOut.waitCount(t, 1)
	time.Sleep(40 * time.Millisecond)
	groupOut.mu.Lock()
	replyCount := len(groupOut.msgs)
	groupOut.mu.Unlock()
	if replyCount != 1 || !strings.Contains(msgs[0].text, "#gpt") {
		t.Fatalf("expected exactly 1 group confirmation reply, got %d: %#v", replyCount, msgs)
	}

	// Verify BOTH grokSvc and codexSvc stored `gpt` in their separate SQLite databases!
	if d, err := grokSvc.Store.FindDestinations(ctx, platform.Telegram, "gpt"); err != nil || len(d) != 1 {
		t.Fatalf("expected grokSvc to have `gpt`, got %#v (err=%v)", d, err)
	}
	if d, err := codexSvc.Store.FindDestinations(ctx, platform.Telegram, "gpt"); err != nil || len(d) != 1 {
		t.Fatalf("expected codexSvc (non-winner peer) to ALSO sync `gpt`, got %#v (err=%v)", d, err)
	}

	// Now in Codex's private chat, `/tasks dest 1 gpt` (using plural `/tasks` alias!) succeeds immediately!
	codexSvc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "u1", UserID: "u1",
		Text: "/tasks dest 1 gpt", TextMessage: true,
	}, codexOut)
	dmMsgs := codexOut.waitCount(t, 1)
	if !strings.Contains(dmMsgs[0].text, "已设置 #1") || !strings.Contains(dmMsgs[0].text, "#gpt") {
		t.Fatalf("expected /tasks dest 1 gpt to succeed on codexSvc, got: %s", dmMsgs[0].text)
	}
}

func TestNaturalTaskDoesNotHijackFeatureInquiryQuestions(t *testing.T) {
	svc, eng := testService(t)

	// Simulate an engine without hard JSONSchema enforcement returning plain prose if JSONSchema were called,
	// and returning normal chat reply on regular chat turns.
	eng.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		if opts.JSONSchema != "" {
			return engpkg.HeadlessResult{
				SessionID: opts.SessionID,
				Text:      "是的，这个功能已经实现了。",
			}, nil
		}
		return engpkg.HeadlessResult{
			SessionID: opts.SessionID,
			Text:      "已经实现，可以用 /dest bind 和 /task dest 按任务单独设置推送话题。",
		}, nil
	}

	rec := &recorder{}
	// Exact user question from screenshot containing "定时任务", "任务 1 只发到", and "话题":
	question := "每条定时任务单独选推送位置。例如任务 1 只发到 Telegram 的「技术」话题，Amazon 通知发到「Amazon」话题。任务列表直接显示目的地，方便核对。这个功能是否已经实现"
	say(svc, rec, question)
	got := rec.wait(t, 1)
	if strings.Contains(got[0], "没看懂时间") || !strings.Contains(got[0], "已经实现") {
		t.Fatalf("feature inquiry must NOT be hijacked by task parser error; got: %s", got[0])
	}

	// Also verify a non-question discussion about "定时任务" whose JSON decode fails falls back to normal chat cleanly.
	say(svc, rec, "刚才群里的定时任务推送效果挺不错的")
	got = rec.wait(t, 2)
	if strings.Contains(got[1], "没看懂时间") || !strings.Contains(got[1], "已经实现") {
		t.Fatalf("casual discussion mentioning 定时任务 must fall back to chat cleanly; got: %s", got[1])
	}
}
