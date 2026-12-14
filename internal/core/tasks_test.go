package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	engpkg "github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/engine/antigravity"
	"github.com/rshun/agent-bot/internal/group"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/schedule"
	"github.com/rshun/agent-bot/internal/store"
)

func TestMain(m *testing.M) {
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe")
	if base == "agy" && os.Getenv("AGY_FAKE_CLI") == "1" {
		runFakeAgyCLI(os.Args[1:])
		return
	}
	os.Exit(m.Run())
}

func runFakeAgyCLI(args []string) {
	var schemaPath string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--json-schema" {
			schemaPath = args[i+1]
			break
		}
	}
	if schemaPath != "" {
		rawSchema, err := os.ReadFile(schemaPath)
		if err != nil {
			emitFakeAgyError("read schema: " + err.Error())
			os.Exit(1)
		}
		var doc any
		if err := json.Unmarshal(rawSchema, &doc); err != nil {
			emitFakeAgyError("invalid schema json: " + err.Error())
			os.Exit(1)
		}
		if badPath := findEmptyEnumPath("$", doc); badPath != "" {
			emitFakeAgyError("INVALID_ARGUMENT (code 400): " + badPath + ": cannot be empty")
			os.Exit(1)
		}
	}

	stdinBytes, _ := io.ReadAll(os.Stdin)
	var envelope struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	_ = json.Unmarshal(bytes.TrimSpace(stdinBytes), &envelope)
	prompt := envelope.Message.Content
	reqText := prompt
	if idx := strings.LastIndex(prompt, "\nRequest: "); idx >= 0 {
		reqText = strings.TrimSpace(prompt[idx+len("\nRequest: "):])
	}

	var respJSON string
	switch {
	case strings.Contains(reqText, "只发飞书"):
		respJSON = `{"action":"create","task_id":0,"kind":"daily","at":"","time":"09:00","times":[],"weekdays":[],"month_days":[],"every_minutes":0,"date_file":"","cron":"","target_platform":"feishu","prompt":"总结科技早报","summary":"每天 09:00：总结科技早报","error":""}`
	case strings.Contains(reqText, "改成只推钉钉"):
		respJSON = `{"action":"update","task_id":1,"kind":"none","at":"","time":"","times":[],"weekdays":[],"month_days":[],"every_minutes":0,"date_file":"","cron":"","target_platform":"dingtalk","prompt":"","summary":"","error":""}`
	case strings.Contains(reqText, "每天晚上六点汇总日报"):
		respJSON = `{"action":"create","task_id":0,"kind":"daily","at":"","time":"18:00","times":[],"weekdays":[],"month_days":[],"every_minutes":0,"date_file":"","cron":"","target_platform":"none","prompt":"汇总日报","summary":"每天 18:00：汇总日报","error":""}`
	default:
		respJSON = `{"action":"none","task_id":0,"kind":"none","at":"","time":"","times":[],"weekdays":[],"month_days":[],"every_minutes":0,"date_file":"","cron":"","target_platform":"none","prompt":"","summary":"","error":""}`
	}

	resLine, _ := json.Marshal(map[string]any{
		"event": "result",
		"result": map[string]any{
			"conversation_id": "conv-agy-schedule",
			"status":          "SUCCESS",
			"response":        respJSON,
		},
	})
	fmt.Println(`{"event":"init","conversation_id":"conv-agy-schedule"}`)
	fmt.Println(string(resLine))
	os.Exit(0)
}

func findEmptyEnumPath(path string, node any) string {
	switch v := node.(type) {
	case map[string]any:
		if rawEnum, ok := v["enum"].([]any); ok {
			if len(rawEnum) == 0 {
				return path + ".enum"
			}
			for i, item := range rawEnum {
				if s, isStr := item.(string); isStr && s == "" {
					return fmt.Sprintf("%s.enum[%d]", path, i)
				}
			}
		}
		for k, child := range v {
			if hit := findEmptyEnumPath(path+"."+k, child); hit != "" {
				return hit
			}
		}
	case []any:
		for i, child := range v {
			if hit := findEmptyEnumPath(fmt.Sprintf("%s[%d]", path, i), child); hit != "" {
				return hit
			}
		}
	}
	return ""
}

func emitFakeAgyError(msg string) {
	line, _ := json.Marshal(map[string]any{
		"event": "result",
		"result": map[string]any{
			"conversation_id": "conv-err",
			"status":          "ERROR",
			"error":           msg,
		},
	})
	fmt.Println(string(line))
}

func stageFakeAgyBinary(t *testing.T) string {
	t.Helper()
	name := "agy"
	if runtime.GOOS == "windows" {
		name = "agy.exe"
	}
	dst := filepath.Join(t.TempDir(), name)
	src, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, src); err != nil {
		_ = out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return dst
}

var taskZone = time.FixedZone("CST", 8*3600)

// taskNow is Monday 2026-10-19 08:00 in taskZone.
var taskNow = time.Date(2026, 10, 19, 8, 0, 0, 0, taskZone)

func taskService(t *testing.T, structured string) (*Service, *fakeEngine, *recorder) {
	t.Helper()
	svc, engine := testService(t)
	svc.Location = taskZone
	svc.TaskLimit = 20
	svc.TaskMinInterval = time.Hour
	svc.Now = func() time.Time { return taskNow }
	sent := &recorder{}
	svc.Senders = map[string]platform.Replier{"telegram": capture{sent}}
	engine.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		if opts.JSONSchema != "" {
			return engpkg.HeadlessResult{SessionID: opts.SessionID, Structured: json.RawMessage(structured)}, nil
		}
		return engpkg.HeadlessResult{Text: "今天的新闻", SessionID: opts.SessionID}, nil
	}
	return svc, engine, sent
}

const dailyNews = `{"kind":"daily","time":"09:00","prompt":"看新闻","summary":"每天 09:00：看新闻"}`

func addTask(t *testing.T, svc *Service, chat string, spec, summary string, next time.Time) int64 {
	t.Helper()
	id, err := svc.Store.AddTask(context.Background(), store.Task{
		Platform: "telegram", ChatID: chat, UserID: "1", Spec: spec, Prompt: "看新闻", Summary: summary, NextRun: next,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestTaskCreateListDelete(t *testing.T) {
	svc, engine, _ := taskService(t, dailyNews)
	rec := &recorder{}
	say(svc, rec, "/task 每天九点看新闻")
	got := rec.wait(t, 1)
	if got[0] != "已创建 #1：每天 09:00：看新闻。下次执行：10-19 09:00。" {
		t.Fatalf("%#v", got)
	}
	engine.mu.Lock()
	call := engine.calls[0]
	engine.mu.Unlock()
	if call.JSONSchema == "" || !call.NewSession || !strings.Contains(call.Prompt, "每天九点看新闻") {
		t.Fatalf("%#v", call)
	}
	chat, _ := svc.Store.Chat(context.Background(), "telegram", "9")
	if chat.SessionID != "" {
		t.Fatalf("parse call saved a chat session: %#v", chat)
	}
	say(svc, rec, "/task list")
	got = rec.wait(t, 2)
	if !strings.Contains(got[1], "#1") || !strings.Contains(got[1], "每天 09:00：看新闻") {
		t.Fatalf("%#v", got)
	}
	say(svc, rec, "/task del 1")
	rec.wait(t, 3)
	say(svc, rec, "/task list")
	got = rec.wait(t, 4)
	if !strings.Contains(got[2], "已删除") || !strings.Contains(got[3], "没有定时任务") {
		t.Fatalf("%#v", got)
	}
}

func TestTaskParseFailure(t *testing.T) {
	svc, _, _ := taskService(t, `{"error":"没有说时间"}`)
	rec := &recorder{}
	say(svc, rec, "/task 提醒我喝水")
	got := rec.wait(t, 1)
	if !strings.HasPrefix(got[0], "没看懂时间，请换个说法。") || !strings.Contains(got[0], "没有说时间") {
		t.Fatalf("%#v", got)
	}
	tasks, _ := svc.Store.Tasks(context.Background(), "telegram", "9")
	if len(tasks) != 0 {
		t.Fatalf("%#v", tasks)
	}
}

func TestTaskRejectsShortInterval(t *testing.T) {
	svc, _, _ := taskService(t, `{"kind":"interval","every_minutes":5,"prompt":"p","summary":"每 5 分钟：p"}`)
	rec := &recorder{}
	say(svc, rec, "/task 每五分钟看一下")
	got := rec.wait(t, 1)
	if !strings.HasPrefix(got[0], "没看懂时间，请换个说法。") || !strings.Contains(got[0], "60 分钟") {
		t.Fatalf("%#v", got)
	}
}

func TestTaskLimit(t *testing.T) {
	svc, engine, _ := taskService(t, dailyNews)
	svc.TaskLimit = 1
	addTask(t, svc, "9", dailyNews, "每天 09:00：看新闻", taskNow.Add(time.Hour))
	rec := &recorder{}
	say(svc, rec, "/task 每天十点看天气")
	got := rec.wait(t, 1)
	if !strings.Contains(got[0], "最多 1 个") {
		t.Fatalf("%#v", got)
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if len(engine.calls) != 0 {
		t.Fatalf("called Codex over the limit: %#v", engine.calls)
	}
}

type fakeDiscordSender struct {
	mu         sync.Mutex
	rec        *recorder
	dmOpened   string
	nonDMIDs   map[string]bool
	verifyErrs map[string]error
	openDMErrs map[string]error
}

func (f *fakeDiscordSender) Send(_ context.Context, chatID, text string) error {
	f.rec.mu.Lock()
	f.rec.msgs = append(f.rec.msgs, chatID+":"+text)
	f.rec.mu.Unlock()
	return nil
}

func (f *fakeDiscordSender) OpenDM(_ context.Context, userID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.openDMErrs != nil {
		if err := f.openDMErrs[userID]; err != nil {
			return "", err
		}
	}
	f.dmOpened = "dm-" + userID
	return f.dmOpened, nil
}

func (f *fakeDiscordSender) IsDMChannel(_ context.Context, chatID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.verifyErrs != nil {
		if err := f.verifyErrs[chatID]; err != nil {
			return false, err
		}
	}
	if f.nonDMIDs != nil && f.nonDMIDs[chatID] {
		return false, nil
	}
	return true, nil
}

func TestCrossPlatformTaskSyncAndDualDelivery(t *testing.T) {
	svc, engine, tgSent := taskService(t, dailyNews)
	dcRec := &recorder{}
	dcSender := &fakeDiscordSender{rec: dcRec}
	svc.AllowedUsers[platform.Discord] = map[string]struct{}{"dc_u1": {}}
	svc.Senders[platform.Discord] = dcSender

	// 1. Create a task on Telegram.
	tgReply := &recorder{}
	say(svc, tgReply, "/task 每天九点看新闻")
	tgReply.wait(t, 1)

	// 2. Discord sees the exact same task via `/task list`.
	dcCmdReply := &recorder{}
	svc.Handle(context.Background(), platform.Inbound{
		Platform: platform.Discord, ChatID: "dc_chan_1", UserID: "dc_u1", Text: "/task list", TextMessage: true,
	}, capture{dcCmdReply})
	gotDCList := dcCmdReply.wait(t, 1)
	if !strings.Contains(gotDCList[0], "#1 每天 09:00：看新闻") {
		t.Fatalf("discord /task list missing TG task: %#v", gotDCList)
	}

	// Clear cached dc_chan_1 so we also verify cold-start OpenDM fallback when crontab runs in a fresh process.
	svc.mu.Lock()
	svc.dmChannels = nil
	svc.mu.Unlock()

	// 3. RunTaskByID (crontab mode) delivers the system reminder directly WITHOUT invoking the AI engine at trigger time, and pushes simultaneously to Telegram AND Discord!
	svc.Now = func() time.Time { return time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	gotTG := tgSent.wait(t, 1)
	gotDC := dcRec.wait(t, 1)
	if !strings.Contains(gotTG[0], "⏰ 定时任务 #1") || !strings.Contains(gotTG[0], "看新闻") {
		t.Fatalf("TG did not receive scheduled task: %#v", gotTG)
	}
	if !strings.HasPrefix(gotDC[0], "dm-dc_u1:⏰ 定时任务 #1") || !strings.Contains(gotDC[0], "看新闻") {
		t.Fatalf("Discord did not receive scheduled task via OpenDM: %#v", gotDC)
	}
	engine.mu.Lock()
	// Only 1 structured parse call at task creation time; 0 AI calls at scheduled execution time!
	callCount := len(engine.calls)
	engine.mu.Unlock()
	if callCount != 1 {
		t.Fatalf("expected 1 creation parse call and 0 AI calls during RunTaskByID, got %d", callCount)
	}

	// 4. Delete the task from Discord -> removed globally on both platforms.
	svc.Handle(context.Background(), platform.Inbound{
		Platform: platform.Discord, ChatID: "dc_chan_1", UserID: "dc_u1", Text: "/task del 1", TextMessage: true,
	}, capture{dcCmdReply})
	gotDCDel := dcCmdReply.wait(t, 2)
	if !strings.Contains(gotDCDel[1], "已删除 #1") {
		t.Fatalf("discord /task del failed: %#v", gotDCDel)
	}
	if all, _ := svc.Store.AllTasks(context.Background()); len(all) != 0 {
		t.Fatalf("expected 0 tasks after cross-platform delete, got %#v", all)
	}
}

func TestRunDueSendsWithFreshSession(t *testing.T) {
	svc, engine, sent := taskService(t, dailyNews)
	ctx := context.Background()
	if err := svc.Store.SetSession(ctx, "telegram", "9", "chat-session"); err != nil {
		t.Fatal(err)
	}
	id := addTask(t, svc, "9", dailyNews, "每天 09:00：看新闻", taskNow.Add(-10*time.Second))
	svc.runDue(ctx)
	got := sent.wait(t, 1)
	if !strings.HasPrefix(got[0], "⏰ 定时任务 #1：每天 09:00：看新闻") || !strings.Contains(got[0], "看新闻") {
		t.Fatalf("%#v", got)
	}
	engine.mu.Lock()
	calls := len(engine.calls)
	engine.mu.Unlock()
	if calls != 0 {
		t.Fatalf("expected OS-driven task execution to invoke AI 0 times, got %d calls", calls)
	}
	chat, _ := svc.Store.Chat(ctx, "telegram", "9")
	if chat.SessionID != "chat-session" {
		t.Fatalf("task run replaced the chat session: %#v", chat)
	}
	tasks, _ := svc.Store.Tasks(ctx, "telegram", "9")
	if len(tasks) != 1 || tasks[0].ID != id || !tasks[0].NextRun.Equal(time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone)) {
		t.Fatalf("%#v", tasks)
	}
}

func TestRunDueOnceDeletes(t *testing.T) {
	once := `{"kind":"once","at":"2026-10-19 07:59"}`
	svc, _, sent := taskService(t, once)
	addTask(t, svc, "9", once, "10-19 07:59：看新闻", taskNow.Add(-time.Minute+30*time.Second))
	svc.runDue(context.Background())
	sent.wait(t, 1)
	tasks, _ := svc.Store.Tasks(context.Background(), "telegram", "9")
	if len(tasks) != 0 {
		t.Fatalf("%#v", tasks)
	}
}

func TestCatchUpSkipsMissed(t *testing.T) {
	once := `{"kind":"once","at":"2026-10-19 06:00"}`
	svc, engine, sent := taskService(t, dailyNews)
	ctx := context.Background()
	daily := addTask(t, svc, "9", dailyNews, "每天 09:00：看新闻", taskNow.Add(-2*time.Hour))
	addTask(t, svc, "9", once, "10-19 06:00：看新闻", taskNow.Add(-2*time.Hour))
	svc.catchUp(ctx)
	got := sent.wait(t, 1)
	if !strings.Contains(got[0], "已错过") {
		t.Fatalf("%#v", got)
	}
	tasks, _ := svc.Store.Tasks(ctx, "telegram", "9")
	if len(tasks) != 1 || tasks[0].ID != daily || !tasks[0].NextRun.After(taskNow) {
		t.Fatalf("%#v", tasks)
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if len(engine.calls) != 0 {
		t.Fatalf("catch-up ran a missed task: %#v", engine.calls)
	}
}

func TestTaskRunIgnoresGrants(t *testing.T) {
	svc, _, sent := taskService(t, dailyNews)
	_, _, manager := sandboxService(t)
	svc.Sandbox = manager
	ctx := context.Background()
	dir := t.TempDir()
	if _, err := svc.Store.AddTask(ctx, store.Task{
		Platform: "telegram", ChatID: "9", UserID: "1", Spec: dailyNews,
		Prompt: "允许写入 " + dir, Summary: "每天 09:00：写入", NextRun: taskNow.Add(-10 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	svc.runDue(ctx)
	sent.wait(t, 1)
	if dirs, _ := svc.Store.Dirs(ctx); len(dirs) != 0 {
		t.Fatalf("task prompt granted write access: %#v", dirs)
	}
}

func TestTaskEmptyAnswerSuppressesAndErrorReportsFailure(t *testing.T) {
	ctx := context.Background()
	svc, engine, sent := taskService(t, dailyNews)

	// 1. Empty/whitespace reminder prompt -> silently suppressed, NextRun advances, 0 AI calls.
	id, err := svc.Store.AddTask(ctx, store.Task{
		Platform: "telegram", ChatID: "9", UserID: "1", Spec: dailyNews,
		Prompt: "  \n", Summary: "每天 09:00：静默任务", NextRun: time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone),
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.Now = func() time.Time { return time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	sent.mu.Lock()
	if len(sent.msgs) != 0 {
		t.Fatalf("expected 0 messages for empty reminder task run, got %#v", sent.msgs)
	}
	sent.mu.Unlock()
	task, ok, _ := svc.Store.TaskByID(ctx, id)
	if !ok || !task.NextRun.Equal(time.Date(2026, 10, 20, 9, 0, 0, 0, taskZone)) {
		t.Fatalf("expected NextRun to advance to 10-20 09:00, got %#v", task)
	}

	// 2. Non-empty reminder text pushes directly without calling AI engine.
	if err := svc.Store.UpdateTask(ctx, id, dailyNews, "请查看监控面板", "每天 09:00：看新闻", time.Date(2026, 10, 20, 9, 0, 0, 0, taskZone)); err != nil {
		t.Fatal(err)
	}
	svc.Now = func() time.Time { return time.Date(2026, 10, 20, 9, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	got := sent.wait(t, 1)
	want := "⏰ 定时任务 #1：每天 09:00：看新闻\n\n请查看监控面板"
	if got[0] != want {
		t.Fatalf("got %q, want %q", got[0], want)
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if len(engine.calls) != 0 {
		t.Fatalf("expected 0 AI calls during RunTaskByID, got %d", len(engine.calls))
	}
}

func TestTaskNaturalLanguageSkipPauseResumeDelete(t *testing.T) {
	ctx := context.Background()
	svc, engine, sent := taskService(t, dailyNews)
	id := addTask(t, svc, "9", dailyNews, "每天 09:00：看新闻", time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone))

	setStructured := func(raw string) {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		engine.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
			if opts.JSONSchema != "" {
				return engpkg.HeadlessResult{SessionID: opts.SessionID, Structured: json.RawMessage(raw)}, nil
			}
			return engpkg.HeadlessResult{Text: "今天的新闻", SessionID: opts.SessionID}, nil
		}
	}

	// 1. Skip next run ("取消明天的定时任务" without specifying task_id when only 1 task exists)
	setStructured(`{"action":"skip"}`)
	rec := &recorder{}
	say(svc, rec, "/task 取消下次的定时任务")
	got := rec.wait(t, 1)
	if !strings.Contains(got[0], "已跳过 #1") || !strings.Contains(got[0], "10-20 09:00") {
		t.Fatalf("skip got %#v", got)
	}
	tasks, _ := svc.Store.Tasks(ctx, "telegram", "9")
	if len(tasks) != 1 || !tasks[0].NextRun.Equal(time.Date(2026, 10, 20, 9, 0, 0, 0, taskZone)) {
		t.Fatalf("after skip: %#v", tasks)
	}

	// 2. Pause task in natural language
	setStructured(`{"action":"pause","task_id":` + strconv.FormatInt(id, 10) + `}`)
	say(svc, rec, "/task 暂停看新闻的定时任务")
	got = rec.wait(t, 2)
	if !strings.Contains(got[1], "已暂停 #1") {
		t.Fatalf("pause got %#v", got)
	}
	say(svc, rec, "/task list")
	got = rec.wait(t, 3)
	if !strings.Contains(got[2], "已暂停") {
		t.Fatalf("list paused got %#v", got)
	}

	// Paused task must not fire even if next_run is in the past
	_ = svc.Store.SetTaskPaused(ctx, id, true, taskNow.Add(-time.Minute))
	svc.runDue(ctx)
	sent.mu.Lock()
	fired := len(sent.msgs)
	sent.mu.Unlock()
	if fired != 0 {
		t.Fatalf("paused task fired: %d", fired)
	}

	// 3. Resume task in natural language
	setStructured(`{"action":"resume","task_id":` + strconv.FormatInt(id, 10) + `}`)
	say(svc, rec, "/task 恢复看新闻的定时任务")
	got = rec.wait(t, 4)
	if !strings.Contains(got[3], "已恢复 #1") || !strings.Contains(got[3], "10-19 09:00") {
		t.Fatalf("resume got %#v", got)
	}

	// 4. Delete task in natural language
	setStructured(`{"action":"delete","task_id":` + strconv.FormatInt(id, 10) + `}`)
	say(svc, rec, "/task 删除看新闻的定时任务")
	got = rec.wait(t, 5)
	if !strings.Contains(got[4], "已删除 #1") {
		t.Fatalf("delete got %#v", got)
	}
	tasks, _ = svc.Store.Tasks(ctx, "telegram", "9")
	if len(tasks) != 0 {
		t.Fatalf("expected 0 tasks after delete, got %#v", tasks)
	}
}

func TestNaturalChatWithoutTaskCommand(t *testing.T) {
	ctx := context.Background()
	svc, engine, _ := taskService(t, dailyNews)

	setStructured := func(raw string) {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		engine.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
			if opts.JSONSchema != "" {
				return engpkg.HeadlessResult{SessionID: opts.SessionID, Structured: json.RawMessage(raw)}, nil
			}
			return engpkg.HeadlessResult{Text: "普通聊天回复", SessionID: opts.SessionID}, nil
		}
	}

	rec := &recorder{}
	// 1. Create task without /task
	say(svc, rec, "每天早上九点看新闻")
	got := rec.wait(t, 1)
	if !strings.Contains(got[0], "已创建 #1") {
		t.Fatalf("natural create got %#v", got)
	}

	// 2. View task list without /task
	say(svc, rec, "查看一下现在的定时任务")
	got = rec.wait(t, 2)
	if !strings.Contains(got[1], "#1 每天 09:00：看新闻") {
		t.Fatalf("natural list got %#v", got)
	}

	// 3. Skip tomorrow without /task
	setStructured(`{"action":"skip"}`)
	say(svc, rec, "取消明天的定时任务")
	got = rec.wait(t, 3)
	if !strings.Contains(got[2], "已跳过 #1") || !strings.Contains(got[2], "10-20 09:00") {
		t.Fatalf("natural skip got %#v", got)
	}

	// 4. Pause & resume without /task
	setStructured(`{"action":"pause"}`)
	say(svc, rec, "暂停定时任务")
	got = rec.wait(t, 4)
	if !strings.Contains(got[3], "已暂停 #1") {
		t.Fatalf("natural pause got %#v", got)
	}
	setStructured(`{"action":"resume"}`)
	say(svc, rec, "恢复定时任务")
	got = rec.wait(t, 5)
	if !strings.Contains(got[4], "已恢复 #1") {
		t.Fatalf("natural resume got %#v", got)
	}

	// 5. Casual sentence containing "每天" that is not a schedule falls back to normal chat
	setStructured(`{"error":"不是定时任务"}`)
	say(svc, rec, "我每天都喝咖啡")
	got = rec.wait(t, 6)
	if got[5] != "普通聊天回复" {
		t.Fatalf("fallback got %#v", got)
	}

	// 6. Delete without /task
	setStructured(`{"action":"delete"}`)
	say(svc, rec, "删除定时任务")
	got = rec.wait(t, 7)
	if !strings.Contains(got[6], "已删除 #1") {
		t.Fatalf("natural delete got %#v", got)
	}
	tasks, _ := svc.Store.Tasks(ctx, "telegram", "9")
	if len(tasks) != 0 {
		t.Fatalf("expected 0 tasks, got %#v", tasks)
	}
}

func TestCrontabSyncAndRunTaskByID(t *testing.T) {
	ctx := context.Background()
	svc, _, sent := taskService(t, dailyNews)
	var cronContent string
	svc.Crontab = &schedule.Crontab{
		CommandPrefix: "'/usr/local/bin/codex-bot'",
		Read:          func() (string, error) { return cronContent, nil },
		Write:         func(s string) error { cronContent = s; return nil },
	}

	rec := &recorder{}
	say(svc, rec, "每天早上九点看新闻")
	rec.wait(t, 1)
	if !strings.Contains(cronContent, "0 9 * * * '/usr/local/bin/codex-bot' run-task 1") {
		t.Fatalf("crontab not synced on create:\n%s", cronContent)
	}

	// Advance clock to 09:00 and run via RunTaskByID (simulating crond invocation)
	svc.Now = func() time.Time { return time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, 1); err != nil {
		t.Fatal(err)
	}
	got := sent.wait(t, 1)
	if !strings.Contains(got[0], "看新闻") {
		t.Fatalf("RunTaskByID output: %#v", got)
	}

	// NextRun is now 2026-10-20 09:00; a duplicate RunTaskByID on 10-19 must be a no-op
	if err := svc.RunTaskByID(ctx, 1); err != nil {
		t.Fatal(err)
	}
	sent.mu.Lock()
	count := len(sent.msgs)
	sent.mu.Unlock()
	if count != 1 {
		t.Fatalf("expected duplicate cron fire to be skipped, got %d messages", count)
	}
}

func TestTaskRunNowAndUpdateSchedule(t *testing.T) {
	ctx := context.Background()
	svc, engine, _ := taskService(t, dailyNews)
	origNext := time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone)
	id := addTask(t, svc, "9", dailyNews, "每天 09:00：看新闻", origNext)

	setStructured := func(raw string) {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		engine.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
			if opts.JSONSchema != "" {
				return engpkg.HeadlessResult{SessionID: opts.SessionID, Structured: json.RawMessage(raw)}, nil
			}
			return engpkg.HeadlessResult{Text: "立即试跑结果", SessionID: opts.SessionID}, nil
		}
	}

	// 1. Test-run immediately in natural language without changing NextRun (delivers static reminder directly)
	setStructured(`{"action":"run","task_id":` + strconv.FormatInt(id, 10) + `}`)
	rec := &recorder{}
	say(svc, rec, "现在试跑一下定时任务")
	got := rec.wait(t, 1)
	if !strings.Contains(got[0], "⏰ 定时任务 #1") || !strings.Contains(got[0], "看新闻") {
		t.Fatalf("run got %#v", got)
	}
	tasks, _ := svc.Store.Tasks(ctx, "telegram", "9")
	if len(tasks) != 1 || !tasks[0].NextRun.Equal(origNext) {
		t.Fatalf("test-run altered NextRun: %#v", tasks)
	}

	// 2. Update schedule time in natural language
	setStructured(`{"action":"update","task_id":` + strconv.FormatInt(id, 10) + `,"kind":"daily","time":"10:30","summary":"每天 10:30：看新闻"}`)
	say(svc, rec, "把定时任务改到每天 10:30")
	got = rec.wait(t, 2)
	if !strings.Contains(got[1], "已更新 #1：每天 10:30：看新闻") || !strings.Contains(got[1], "10-19 10:30") {
		t.Fatalf("update got %#v", got)
	}
	tasks, _ = svc.Store.Tasks(ctx, "telegram", "9")
	if !tasks[0].NextRun.Equal(time.Date(2026, 10, 19, 10, 30, 0, 0, taskZone)) || tasks[0].Prompt != "看新闻" {
		t.Fatalf("updated task: %#v", tasks[0])
	}

	// 3. Natural phrasing "请试运行一下任务2" (without "定时") triggers task #2 directly
	id2 := addTask(t, svc, "9", dailyNews, "每周一至周五 07:30：随机抽取10个单词", origNext)
	setStructured(`{"action":"run","task_id":` + strconv.FormatInt(id2, 10) + `}`)
	say(svc, rec, "请试运行一下任务2")
	got = rec.wait(t, 3)
	if !strings.Contains(got[2], "⏰ 定时任务 #2") || !strings.Contains(got[2], "随机抽取10个单词") {
		t.Fatalf("natural run task2 got %#v", got)
	}

	// 4. Conversational question about tasks falls back via action="none" and injects task list context into chat
	var chatPrompt string
	engine.mu.Lock()
	engine.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		if opts.JSONSchema != "" {
			return engpkg.HeadlessResult{SessionID: opts.SessionID, Structured: json.RawMessage(`{"action":"none"}`)}, nil
		}
		chatPrompt = opts.Prompt
		return engpkg.HeadlessResult{Text: "普通对话回复", SessionID: opts.SessionID}, nil
	}
	engine.mu.Unlock()
	say(svc, rec, "帮我看看任务2每次具体执行什么提示词？")
	got = rec.wait(t, 4)
	if got[3] != "普通对话回复" || !strings.Contains(chatPrompt, "[当前聊天的定时任务列表]") || !strings.Contains(chatPrompt, "#2 每周一至周五 07:30：随机抽取10个单词") {
		t.Fatalf("chat fallback got %q, prompt=%q", got[3], chatPrompt)
	}
}

type fakeSchedulerBackend struct {
	name    string
	syncErr error
	synced  [][]schedule.CronEntry
}

func (f *fakeSchedulerBackend) Name() string { return f.name }
func (f *fakeSchedulerBackend) Sync(entries []schedule.CronEntry, _ *time.Location) error {
	cp := append([]schedule.CronEntry(nil), entries...)
	f.synced = append(f.synced, cp)
	return f.syncErr
}

func TestInitSchedulerAndNativeSyncStatus(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := taskService(t, dailyNews)
	fb := &fakeSchedulerBackend{name: "macOS launchd (LaunchAgents)"}
	svc.Scheduler = fb

	// Pre-populate one active task and verify InitScheduler syncs it immediately without polling.
	_ = addTask(t, svc, "9", dailyNews, "每天 09:00：看新闻", time.Date(2026, 10, 20, 9, 0, 0, 0, taskZone))
	svc.InitScheduler(ctx)
	if len(fb.synced) != 1 || len(fb.synced[0]) != 1 || fb.synced[0][0].ID != 1 {
		t.Fatalf("InitScheduler did not sync task into backend: %#v", fb.synced)
	}

	// /status displays the OS native scheduler name.
	rec := &recorder{}
	say(svc, rec, "/status")
	statusMsg := rec.wait(t, 1)[0]
	if !strings.Contains(statusMsg, "macOS launchd (LaunchAgents)（系统原生触发）") {
		t.Fatalf("/status missing native scheduler line:\n%s", statusMsg)
	}

	// When OS scheduler sync fails, /task and /status surface the warning instead of hiding it.
	fb.syncErr = errors.New("permission denied")
	say(svc, rec, "/task pause 1")
	pauseReply := rec.wait(t, 2)[1]
	if !strings.Contains(pauseReply, "已暂停 #1") || !strings.Contains(pauseReply, "⚠️ 同步到 macOS launchd (LaunchAgents) 失败") {
		t.Fatalf("expected sync failure warning on /task pause, got:\n%s", pauseReply)
	}
	say(svc, rec, "/status")
	statusWarn := rec.wait(t, 3)[2]
	if !strings.Contains(statusWarn, "⚠️ permission denied") {
		t.Fatalf("expected sync failure in /status, got:\n%s", statusWarn)
	}
}

func TestSinglePlatformAndDefaultAllPlatformDelivery(t *testing.T) {
	ctx := context.Background()
	tgOnlyJSON := `{"action":"create","task_id":0,"kind":"daily","at":"","time":"09:00","times":[],"weekdays":[],"month_days":[],"every_minutes":0,"date_file":"","cron":"","target_platform":"telegram","prompt":"看新闻","summary":"每天 09:00：看新闻","error":""}`
	svc, engine, tgSent := taskService(t, tgOnlyJSON)
	dcRec := &recorder{}
	dcSender := &fakeDiscordSender{rec: dcRec}
	svc.AllowedUsers[platform.Discord] = map[string]struct{}{"dc_u1": {}}
	svc.Senders[platform.Discord] = dcSender

	// 1. Create TG-only task in natural language.
	cmdReply := &recorder{}
	say(svc, cmdReply, "/task 每天九点看新闻，只推TG")
	gotCreate := cmdReply.wait(t, 1)[0]
	if !strings.Contains(gotCreate, "已创建 #1") || !strings.Contains(gotCreate, "（仅推送 Telegram）") {
		t.Fatalf("unexpected TG-only create reply: %q", gotCreate)
	}

	// 2. Create Discord-only cron task via `-p dc` flag (0 LLM calls).
	engine.mu.Lock()
	callsBeforeCron := len(engine.calls)
	engine.mu.Unlock()
	say(svc, cmdReply, "/task cron -p dc 0 10 * * * 汇总日报")
	gotCron := cmdReply.wait(t, 2)[1]
	if !strings.Contains(gotCron, "已创建 #2") || !strings.Contains(gotCron, "（仅推送 Discord）") {
		t.Fatalf("unexpected DC-only cron reply: %q", gotCron)
	}
	engine.mu.Lock()
	if len(engine.calls) != callsBeforeCron {
		t.Fatalf("cron create should not call engine")
	}
	engine.mu.Unlock()

	// 3. `/task list` shows `[仅 TG]` and `[仅 Discord]` badges.
	say(svc, cmdReply, "/task list")
	gotList := cmdReply.wait(t, 3)[2]
	if !strings.Contains(gotList, "#1 [仅 TG]") || !strings.Contains(gotList, "#2 [仅 Discord]") {
		t.Fatalf("expected platform badges in /task list, got:\n%s", gotList)
	}

	// 4. Fire #1 at 09:00 -> ONLY Telegram receives it; Discord stays empty.
	svc.Now = func() time.Time { return time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, 1); err != nil {
		t.Fatal(err)
	}
	gotTG := tgSent.wait(t, 1)
	if !strings.Contains(gotTG[0], "⏰ 定时任务 #1") {
		t.Fatalf("TG missing #1 output: %#v", gotTG)
	}
	dcRec.mu.Lock()
	dcCount := len(dcRec.msgs)
	dcRec.mu.Unlock()
	if dcCount != 0 {
		t.Fatalf("expected 0 Discord messages for TG-only task, got %d: %#v", dcCount, dcRec.msgs)
	}

	// 5. Fire #2 at 10:00 -> ONLY Discord receives it; Telegram count stays 1.
	svc.Now = func() time.Time { return time.Date(2026, 10, 19, 10, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, 2); err != nil {
		t.Fatal(err)
	}
	gotDC := dcRec.wait(t, 1)
	if !strings.Contains(gotDC[0], "⏰ 定时任务 #2") {
		t.Fatalf("Discord missing #2 output: %#v", gotDC)
	}
	tgSent.mu.Lock()
	tgCount := len(tgSent.msgs)
	tgSent.mu.Unlock()
	if tgCount != 1 {
		t.Fatalf("expected Telegram message count to remain 1 for DC-only task, got %d", tgCount)
	}

	// 6. Manual `/task run 2` invoked from Telegram pushes output ONLY to Discord and confirms on Telegram.
	say(svc, cmdReply, "/task run 2")
	gotRunConfirm := cmdReply.wait(t, 4)[3]
	if !strings.Contains(gotRunConfirm, "结果已仅推送至 Discord") {
		t.Fatalf("unexpected cross-platform trial reply on TG: %q", gotRunConfirm)
	}
	dcRec.wait(t, 2)

	// 7. `/task platform 1 all` switches #1 back to all-platform push without calling Codex.
	engine.mu.Lock()
	callsBeforePlat := len(engine.calls)
	engine.mu.Unlock()
	say(svc, cmdReply, "/task platform 1 all")
	gotPlat := cmdReply.wait(t, 5)[4]
	if !strings.Contains(gotPlat, "已设置 #1") || !strings.Contains(gotPlat, "全平台推送") {
		t.Fatalf("unexpected /task platform reply: %q", gotPlat)
	}
	engine.mu.Lock()
	if len(engine.calls) != callsBeforePlat {
		t.Fatalf("/task platform must not call Codex")
	}
	engine.mu.Unlock()

	// Next day 09:00 -> #1 now pushes to BOTH Telegram and Discord!
	svc.Now = func() time.Time { return time.Date(2026, 10, 20, 9, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, 1); err != nil {
		t.Fatal(err)
	}
	tgSent.wait(t, 2)
	dcRec.wait(t, 3)

	// 8. Natural-language platform-only update (without changing schedule) works cleanly.
	engine.mu.Lock()
	engine.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		if opts.JSONSchema != "" {
			return engpkg.HeadlessResult{
				SessionID:  opts.SessionID,
				Structured: json.RawMessage(`{"action":"update","task_id":2,"kind":"","at":"","time":"","times":[],"weekdays":[],"month_days":[],"every_minutes":0,"date_file":"","cron":"","target_platform":"all","prompt":"","summary":"","error":""}`),
			}, nil
		}
		return engpkg.HeadlessResult{Text: "新闻", SessionID: opts.SessionID}, nil
	}
	engine.mu.Unlock()
	say(svc, cmdReply, "把任务2改成全平台推送")
	gotNLUpdate := cmdReply.wait(t, 6)[5]
	if !strings.Contains(gotNLUpdate, "已设置 #2") || !strings.Contains(gotNLUpdate, "全平台推送") {
		t.Fatalf("unexpected natural-language platform update reply: %q", gotNLUpdate)
	}
	t2, ok, _ := svc.Store.TaskByID(ctx, 2)
	if !ok || t2.TargetPlatform != "" {
		t.Fatalf("expected #2 TargetPlatform cleared, got %#v", t2)
	}

	// 9. Reject targeting an unconfigured platform.
	delete(svc.Senders, platform.Discord)
	say(svc, cmdReply, "/task platform 1 dc")
	gotUnconf := cmdReply.wait(t, 7)[6]
	if !strings.Contains(gotUnconf, "未配置 Discord") {
		t.Fatalf("expected unconfigured Discord warning, got: %q", gotUnconf)
	}
}

func TestTaskNoReplySuppressesScheduledPush(t *testing.T) {
	ctx := context.Background()
	svc, engine, tgSent := taskService(t, dailyNews)
	dcRec := &recorder{}
	svc.AllowedUsers[platform.Discord] = map[string]struct{}{"dc_u1": {}}
	svc.Senders[platform.Discord] = &fakeDiscordSender{rec: dcRec}

	id, err := svc.Store.AddTask(ctx, store.Task{
		Platform: "telegram", ChatID: "9", UserID: "1", Spec: dailyNews,
		Prompt: "[[NO_REPLY]]", Summary: "每天 09:00：条件巡检", NextRun: time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Scheduled run with [[NO_REPLY]] suppresses push on both TG & Discord, advances NextRun, and calls AI 0 times.
	svc.Now = func() time.Time { return time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	engine.mu.Lock()
	if len(engine.calls) != 0 {
		t.Fatalf("expected 0 AI calls on scheduled RunTaskByID, got %d", len(engine.calls))
	}
	engine.mu.Unlock()
	tgSent.mu.Lock()
	tgCount := len(tgSent.msgs)
	tgSent.mu.Unlock()
	dcRec.mu.Lock()
	dcCount := len(dcRec.msgs)
	dcRec.mu.Unlock()
	if tgCount != 0 || dcCount != 0 {
		t.Fatalf("expected 0 pushes on [[NO_REPLY]], got tg=%d dc=%d", tgCount, dcCount)
	}
	task, ok, _ := svc.Store.TaskByID(ctx, id)
	if !ok || !task.NextRun.Equal(time.Date(2026, 10, 20, 9, 0, 0, 0, taskZone)) {
		t.Fatalf("expected NextRun to advance to 10-20 09:00, got %#v", task)
	}

	// 2. Manual `/task run 1` with [[NO_REPLY]] returns friendly local status without raw [[NO_REPLY]] or Discord mirroring.
	cmdReply := &recorder{}
	say(svc, cmdReply, "/task run 1")
	gotTrial := cmdReply.wait(t, 1)[0]
	if strings.Contains(gotTrial, "[[NO_REPLY]]") || !strings.Contains(gotTrial, "无结果产出") {
		t.Fatalf("unexpected /task run silent reply: %q", gotTrial)
	}
	dcRec.mu.Lock()
	if len(dcRec.msgs) != 0 {
		t.Fatalf("expected 0 Discord mirror messages on silent /task run, got %#v", dcRec.msgs)
	}
	dcRec.mu.Unlock()

	// 3. Normal static reminder output on next scheduled run pushes to both TG & Discord without calling AI.
	if err := svc.Store.UpdateTask(ctx, id, dailyNews, "发现异常：队列积压", "每天 09:00：条件巡检", time.Date(2026, 10, 20, 9, 0, 0, 0, taskZone)); err != nil {
		t.Fatal(err)
	}
	svc.Now = func() time.Time { return time.Date(2026, 10, 20, 9, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	gotTG := tgSent.wait(t, 1)[0]
	gotDC := dcRec.wait(t, 1)[0]
	if !strings.Contains(gotTG, "发现异常：队列积压") || !strings.Contains(gotDC, "发现异常：队列积压") {
		t.Fatalf("expected alert on both platforms, got tg=%q dc=%q", gotTG, gotDC)
	}
}

type targetCaptureReplier struct {
	mu   sync.Mutex
	sent []string
}

func (r *targetCaptureReplier) Send(_ context.Context, chatID, text string) error {
	r.mu.Lock()
	r.sent = append(r.sent, chatID+":"+text)
	r.mu.Unlock()
	return nil
}

func TestScheduledTaskIgnoresGroupChatsInColdStartAndGroupCreation(t *testing.T) {
	ctx := context.Background()
	bus, err := group.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	svc, engine, _ := taskService(t, dailyNews)
	tgOut := &targetCaptureReplier{}
	dcRec := &recorder{}
	dcOut := &fakeDiscordSender{
		rec:      dcRec,
		nonDMIDs: map[string]bool{"1500000000000000002": true, "dc-guild-2": true},
	}
	svc.GroupBus = bus
	svc.AllowedUsers[platform.Telegram] = map[string]struct{}{"100000001": {}}
	svc.AllowedUsers[platform.Discord] = map[string]struct{}{"dc_u1": {}}
	svc.AllowedGroups = map[string]map[string]struct{}{
		platform.Telegram: {"-100999888777": {}},
		platform.Discord:  {"1500000000000000002": {}},
	}
	svc.Senders[platform.Telegram] = tgOut
	svc.Senders[platform.Discord] = dcOut

	// Seed older private DM sessions on both platforms, then newer group chat activity (including legacy unflagged row).
	if err := svc.Store.SetSession(ctx, platform.Telegram, "100000001", "tg-dm-sess"); err != nil {
		t.Fatal(err)
	}
	if err := svc.Store.SetSession(ctx, platform.Discord, "1500000000000000001", "dc-dm-sess"); err != nil {
		t.Fatal(err)
	}
	// Simulate a legacy Discord guild row written before the fix (before RegisterGroupChats ran).
	if err := svc.Store.SetSession(ctx, platform.Discord, "dc-guild-2", "dc-legacy-grp"); err != nil {
		t.Fatal(err)
	}
	// Simulate active group conversations on both Telegram and Discord.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "-100999888777", MessageID: "g1", UserID: "100000001",
		IsGroup: true, Text: "群聊消息", TextMessage: true,
	}, tgOut)
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Discord, ChatID: "1500000000000000002", MessageID: "g2", UserID: "dc_u1",
		IsGroup: true, Text: "Discord群聊消息", TextMessage: true,
	}, dcOut)
	if err := svc.Store.SetSession(ctx, platform.Discord, "1500000000000000002", "dc-grp-sess"); err != nil {
		t.Fatal(err)
	}
	if err := svc.Store.SetSession(ctx, platform.Telegram, "-100999888777", "tg-grp-sess"); err != nil {
		t.Fatal(err)
	}

	// Create task #1 originally in Telegram private chat, and task #2 via `/task` invoked inside a Discord group channel.
	id1, err := svc.Store.AddTask(ctx, store.Task{
		Platform: platform.Telegram, ChatID: "100000001", UserID: "100000001",
		Spec: dailyNews, Prompt: "看新闻", Summary: "每天 09:00：看新闻",
		NextRun: time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone),
	})
	if err != nil {
		t.Fatal(err)
	}

	grpCmdReply := &recorder{}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Discord, ChatID: "1500000000000000002", MessageID: "g3", UserID: "dc_u1",
		IsGroup: true, DirectBotCallback: true, Text: "/task cron 0 10 * * * 盘前汇总", TextMessage: true,
	}, capture{grpCmdReply})
	_ = engine

	// Wait briefly for the queued group command to create task #2, and verify its stored ChatID is the user's DM, not the group!
	deadline := time.Now().Add(2 * time.Second)
	var t2 store.Task
	var ok2 bool
	for time.Now().Before(deadline) {
		t2, ok2, _ = svc.Store.TaskByID(ctx, 2)
		if ok2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !ok2 || t2.ChatID != "dm-dc_u1" {
		t.Fatalf("expected task created from Discord group to bind to private DM dm-dc_u1, got ok=%v task=%#v", ok2, t2)
	}

	// Clear in-memory dmChannels to simulate a fresh `agent-bot run-task` OS cron subprocess!
	svc.mu.Lock()
	svc.dmChannels = nil
	svc.mu.Unlock()
	dcRec.mu.Lock()
	dcRec.msgs = nil
	dcRec.mu.Unlock()
	tgOut.mu.Lock()
	tgOut.sent = nil
	tgOut.mu.Unlock()

	svc.Now = func() time.Time { return time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, id1); err != nil {
		t.Fatal(err)
	}

	tgOut.mu.Lock()
	gotTGSent := append([]string(nil), tgOut.sent...)
	tgOut.mu.Unlock()
	if len(gotTGSent) != 1 || !strings.HasPrefix(gotTGSent[0], "100000001:⏰ 定时任务 #1") {
		t.Fatalf("expected Telegram delivery strictly to private chat 100000001, got %#v", gotTGSent)
	}
	gotDCSent := dcRec.wait(t, 1)
	if len(gotDCSent) != 1 || !strings.HasPrefix(gotDCSent[0], "1500000000000000001:⏰ 定时任务 #1") {
		t.Fatalf("expected Discord delivery strictly to private DM 1500000000000000001 (skipping guild channels), got %#v", gotDCSent)
	}
}

func TestDiscordPrivateVerificationFailClosedAndNoCachePollution(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := taskService(t, dailyNews)
	dcRec := &recorder{}
	dcOut := &fakeDiscordSender{
		rec:        dcRec,
		nonDMIDs:   map[string]bool{"dc-legacy-guild": true},
		verifyErrs: map[string]error{"dc-legacy-guild": context.DeadlineExceeded},
		openDMErrs: map[string]error{"dc_u1": context.DeadlineExceeded},
	}
	svc.AllowedUsers = map[string]map[string]struct{}{
		platform.Discord: {"dc_u1": {}},
	}
	svc.Senders = map[string]platform.Replier{platform.Discord: dcOut}

	// Legacy unflagged Discord guild channel exists in bot.db.
	if err := svc.Store.SetSession(ctx, platform.Discord, "dc-legacy-guild", "legacy-sess"); err != nil {
		t.Fatal(err)
	}
	taskID, err := svc.Store.AddTask(ctx, store.Task{
		Platform:       platform.Discord,
		ChatID:         "dc-legacy-guild",
		UserID:         "dc_u1",
		Spec:           dailyNews,
		Prompt:         "看新闻",
		Summary:        "每天 09:00：看新闻",
		NextRun:        time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone),
		TargetPlatform: platform.Discord,
	})
	if err != nil {
		t.Fatal(err)
	}

	// When Discord API times out on both IsDMChannel and OpenDM, delivery must fail closed (0 messages to legacy guild, no dmChannels cache pollution).
	svc.Now = func() time.Time { return time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, taskID); err == nil {
		t.Fatal("expected error when no verified private channel can be resolved during Discord outage")
	}
	dcRec.mu.Lock()
	sentDuringOutage := len(dcRec.msgs)
	dcRec.mu.Unlock()
	if sentDuringOutage != 0 {
		t.Fatalf("must never deliver to unverified channel on verification failure, got %#v", dcRec.msgs)
	}
	if cached := svc.cachedChat(platform.Discord); cached != "" {
		t.Fatalf("unverified channel must not be cached in dmChannels, got %q", cached)
	}

	// Once Discord API recovers, IsDMChannel identifies dc-legacy-guild as non-DM and OpenDM delivers strictly to dm-dc_u1.
	dcOut.mu.Lock()
	dcOut.verifyErrs = nil
	dcOut.openDMErrs = nil
	dcOut.mu.Unlock()
	svc.Now = func() time.Time { return time.Date(2026, 10, 20, 9, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, taskID); err != nil {
		t.Fatalf("RunTaskByID after recovery: %v", err)
	}
	got := dcRec.wait(t, 1)
	if !strings.HasPrefix(got[0], "dm-dc_u1:") {
		t.Fatalf("expected delivery to dm-dc_u1 after recovery, got %#v", got)
	}
	if !svc.Store.IsGroupChat(ctx, platform.Discord, "dc-legacy-guild") {
		t.Fatal("expected dc-legacy-guild to be flagged as group chat once IsDMChannel succeeded")
	}
}

func TestGroupTaskCreationPreservesCreatorAndErrorsWhenDMUnavailable(t *testing.T) {
	ctx := context.Background()
	bus, err := group.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	svc, _, _ := taskService(t, dailyNews)
	dcRec := &recorder{}
	dcOut := &fakeDiscordSender{
		rec:        dcRec,
		openDMErrs: map[string]error{"user_b": errors.New("cannot send messages to this user")},
	}
	svc.GroupBus = bus
	svc.AllowedUsers[platform.Discord] = map[string]struct{}{"user_a": {}, "user_b": {}}
	svc.AllowedGroups = map[string]map[string]struct{}{
		platform.Discord: {"dc_group_1": {}},
	}
	svc.Senders[platform.Discord] = dcOut

	// user_a already has an active private DM cached and persisted in KnownChats.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Discord, ChatID: "dm-user_a", UserID: "user_a", Text: "/task list", TextMessage: true,
	}, capture{&recorder{}})
	if err := svc.Store.SetSession(ctx, platform.Discord, "dm-user_a", "sess-a"); err != nil {
		t.Fatal(err)
	}

	// user_b invokes `/task` inside the Discord group, but user_b's DM cannot be opened.
	grpReply := &recorder{}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Discord, ChatID: "dc_group_1", MessageID: "m1", UserID: "user_b",
		IsGroup: true, DirectBotCallback: true, Text: "/task cron 0 9 * * * 个人提醒", TextMessage: true,
	}, capture{grpReply})

	got := grpReply.wait(t, 1)
	if !strings.Contains(got[0], "无法打开你的私聊通道") {
		t.Fatalf("expected explicit creator DM error, got %q", got[0])
	}
	all, err := svc.Store.AllTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 0 {
		t.Fatalf("task must not be misattributed to user_a's DM or group, found %#v", all)
	}
}

func TestRunTaskByIDConcurrentAtomicClaim(t *testing.T) {
	ctx := context.Background()
	svc, engine, sent := taskService(t, dailyNews)

	runAt := time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone)
	onceSpec := `{"kind":"once","at":"2026-10-19 09:00"}`
	onceID := addTask(t, svc, "9", onceSpec, "09:00：只跑一次", runAt)
	svc.Now = func() time.Time { return runAt }

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			errs[idx] = svc.RunTaskByID(ctx, onceID)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, e := range errs {
		if e != nil {
			t.Fatalf("runner %d returned error: %v", i, e)
		}
	}
	engine.mu.Lock()
	gotAICalls := len(engine.calls)
	engine.mu.Unlock()
	if gotAICalls != 0 {
		t.Fatalf("expected 0 AI calls during concurrent RunTaskByID, got %d", gotAICalls)
	}
	gotMsgs := sent.wait(t, 1)
	time.Sleep(30 * time.Millisecond)
	sent.mu.Lock()
	totalSent := len(sent.msgs)
	sent.mu.Unlock()
	if len(gotMsgs) != 1 || totalSent != 1 {
		t.Fatalf("expected strictly 1 delivered message across 4 concurrent runners, got %d: %#v", totalSent, gotMsgs)
	}
}

func TestNaturalTaskCreateAndModifyWithAntigravityEngine(t *testing.T) {
	t.Setenv("AGY_FAKE_CLI", "1")
	agyBin := stageFakeAgyBinary(t)

	svc, _ := testService(t)
	svc.Location = taskZone
	svc.TaskLimit = 20
	svc.TaskMinInterval = time.Hour
	svc.Now = func() time.Time { return taskNow }
	svc.Engine = &antigravity.Client{
		Bin:          agyBin,
		DefaultModel: antigravity.DefaultModels[0],
		InboxDir:     t.TempDir(),
		Workspace:    t.TempDir(),
	}
	svc.Senders = map[string]platform.Replier{
		platform.Telegram: capture{&recorder{}},
		platform.Feishu:   capture{&recorder{}},
		platform.DingTalk: capture{&recorder{}},
	}

	// 1. Natural-language task creation targeting Feishu (no /task prefix).
	rec := &recorder{}
	say(svc, rec, "每天早上9点总结科技早报，只发飞书")
	got := rec.wait(t, 1)
	if !strings.Contains(got[0], "已创建 #1：每天 09:00：总结科技早报") || !strings.Contains(got[0], "仅推送 飞书") {
		t.Fatalf("expected Feishu task created without 400 error, got %q", got[0])
	}

	// 2. Natural-language task modification switching target platform to DingTalk (kind="none").
	say(svc, rec, "把任务1改成只推钉钉")
	got = rec.wait(t, 2)
	if !strings.Contains(got[1], "已设置 #1（每天 09:00：总结科技早报）仅推送 钉钉") {
		t.Fatalf("expected DingTalk platform update with kind=none, got %q", got[1])
	}

	// 3. Natural-language task creation with default all-platform delivery (target_platform="none").
	say(svc, rec, "每天晚上六点汇总日报")
	got = rec.wait(t, 3)
	if !strings.Contains(got[2], "已创建 #2：每天 18:00：汇总日报") || strings.Contains(got[2], "仅推送") {
		t.Fatalf("expected all-platform task created with target_platform=none, got %q", got[2])
	}
}

func TestTaskAIModeOptInAndExecution(t *testing.T) {
	ctx := context.Background()

	t.Run("disabled by default rejects create and execution while allowing unbind", func(t *testing.T) {
		svc, engine, sent := taskService(t, dailyNews)
		svc.AllowTaskAI = false

		rec := &recorder{}
		say(svc, rec, "/task ai 0 7,12,17 * * *")
		got := rec.wait(t, 1)
		if !strings.Contains(got[0], "ALLOW_TASK_AI=false") {
			t.Fatalf("expected disabled warning, got %q", got[0])
		}
		if tasks, _ := svc.Store.AllTasks(ctx); len(tasks) != 0 {
			t.Fatalf("expected no task created when AllowTaskAI=false, got %#v", tasks)
		}

		// Even if an AI task already exists in DB, RunTaskByID and /task run must not call the model.
		runAt := time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone)
		id, err := svc.Store.AddTask(ctx, store.Task{
			Platform: "telegram",
			ChatID:   "9",
			UserID:   "1",
			Spec:     `{"kind":"cron","cron":"0 9 * * *"}`,
			Prompt:   "hi",
			Summary:  "Cron (0 9 * * *)：hi",
			NextRun:  runAt,
			Mode:     store.TaskModeAI,
		})
		if err != nil {
			t.Fatal(err)
		}
		svc.Now = func() time.Time { return runAt }
		if err := svc.RunTaskByID(ctx, id); err != nil {
			t.Fatalf("RunTaskByID: %v", err)
		}
		pushed := sent.wait(t, 1)
		if !strings.Contains(pushed[0], "未开启 ALLOW_TASK_AI=true") {
			t.Fatalf("expected skipped notice, got %q", pushed[0])
		}
		say(svc, rec, fmt.Sprintf("/task run %d", id))
		got = rec.wait(t, 2)
		if !strings.Contains(got[1], "未开启 ALLOW_TASK_AI=true") {
			t.Fatalf("expected /task run skipped notice, got %q", got[1])
		}
		engine.mu.Lock()
		callCount := len(engine.calls)
		engine.mu.Unlock()
		if callCount != 0 {
			t.Fatalf("expected 0 Engine.Reply calls when AllowTaskAI=false, got %d", callCount)
		}

		// Unbind remains available even when AllowTaskAI=false.
		say(svc, rec, fmt.Sprintf("/task ai unbind %d", id))
		got = rec.wait(t, 3)
		if !strings.Contains(got[2], "恢复为静态定时提醒") {
			t.Fatalf("expected unbind success, got %q", got[2])
		}
		updated, _, _ := svc.Store.TaskByID(ctx, id)
		if updated.Mode != store.TaskModeRemind {
			t.Fatalf("expected mode cleared after unbind, got %#v", updated)
		}
	})

	t.Run("enabled supports cron, natural language, bind/unbind, list marker, and minimal ephemeral run", func(t *testing.T) {
		svc, engine, sent := taskService(t, `{"action":"create","kind":"daily","time":"07:00","times":["07:00","12:00","17:00"],"prompt":"","summary":"每天 07:00/12:00/17:00：触发一次"}`)
		svc.AllowTaskAI = true
		if err := svc.Store.SetSession(ctx, "telegram", "9", "main-chat-session"); err != nil {
			t.Fatal(err)
		}
		if err := svc.Store.SetModel(ctx, "telegram", "9", "gpt-5.4"); err != nil {
			t.Fatal(err)
		}
		inTok, outTok := int64(15), int64(3)
		engine.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
			if opts.JSONSchema != "" {
				return engpkg.HeadlessResult{
					SessionID:  opts.SessionID,
					Structured: json.RawMessage(`{"action":"create","kind":"daily","time":"07:00","times":["07:00","12:00","17:00"],"prompt":"","summary":"每天 07:00/12:00/17:00：触发一次"}`),
				}, nil
			}
			return engpkg.HeadlessResult{
				Text:      "OK",
				SessionID: opts.SessionID,
				Usage:     &store.UsageTokens{InputTokens: &inTok, OutputTokens: &outTok},
			}, nil
		}

		rec := &recorder{}
		// 1. Cron with omitted prompt defaults to "hi".
		say(svc, rec, "/task ai -p tg 0 7,12,17 * * *")
		got := rec.wait(t, 1)
		if !strings.Contains(got[0], "已创建 #1") || !strings.Contains(got[0], "内容：hi") || !strings.Contains(got[0], "仅推送 Telegram") {
			t.Fatalf("unexpected cron ai create reply: %q", got[0])
		}
		t1, ok, _ := svc.Store.TaskByID(ctx, 1)
		if !ok || t1.Mode != store.TaskModeAI || t1.Prompt != "hi" || t1.TargetPlatform != platform.Telegram {
			t.Fatalf("unexpected task #1: %#v", t1)
		}

		// 2. Reject over-long prompt (> 200 runes).
		tooLong := strings.Repeat("a", 201)
		say(svc, rec, "/task ai 0 8 * * * "+tooLong)
		got = rec.wait(t, 2)
		if !strings.Contains(got[1], "最多 200 字") {
			t.Fatalf("expected length rejection, got %q", got[1])
		}

		// 3. Natural language /task ai with empty parsed prompt falls back to "hi".
		say(svc, rec, "/task ai 每天7点、12点、17点触发一次")
		got = rec.wait(t, 3)
		if !strings.Contains(got[2], "已创建 #2") || !strings.Contains(got[2], "内容：hi") {
			t.Fatalf("unexpected natural ai create reply: %q", got[2])
		}

		// 4. /task list displays 🤖 marker.
		say(svc, rec, "/task list")
		got = rec.wait(t, 4)
		if !strings.Contains(got[3], "#1 🤖") || !strings.Contains(got[3], "#2 🤖") {
			t.Fatalf("expected 🤖 markers in /task list, got %q", got[3])
		}

		// 5. RunTaskByID executes minimal ephemeral read-only single-turn call and records usage without touching main session.
		svc.Now = func() time.Time { return t1.NextRun }
		if err := svc.RunTaskByID(ctx, 1); err != nil {
			t.Fatalf("RunTaskByID(1): %v", err)
		}
		pushed := sent.wait(t, 1)
		if !strings.Contains(pushed[0], "⏰ 定时任务 #1") || !strings.Contains(pushed[0], "🤖 模型：gpt-5.4") || !strings.Contains(pushed[0], "OK") || !strings.Contains(pushed[0], "输入 15 / 输出 3") {
			t.Fatalf("unexpected pushed AI task output: %q", pushed[0])
		}

		// 6. /task run 1 also runs AI mode.
		say(svc, rec, "/task run 1")
		got = rec.wait(t, 5)
		if !strings.Contains(got[4], "🤖 模型：gpt-5.4") || !strings.Contains(got[4], "OK") {
			t.Fatalf("unexpected /task run AI output: %q", got[4])
		}

		engine.mu.Lock()
		calls := append([]engpkg.ReplyOptions(nil), engine.calls...)
		engine.mu.Unlock()
		// calls[0] was natural language parse; calls[1] (RunTaskByID) and calls[2] (/task run) are AI runs.
		if len(calls) != 3 {
			t.Fatalf("expected 3 engine calls total, got %d", len(calls))
		}
		for _, idx := range []int{1, 2} {
			c := calls[idx]
			if !c.NewSession || !c.Ephemeral || c.MaxTurns != 1 || c.Prompt != "hi" || c.Model != "gpt-5.4" {
				t.Fatalf("call[%d] unexpected core opts: %#v", idx, c)
			}
			if c.WebSearch || c.FileTools || c.ShellTools || c.Actions || c.ScheduledTask {
				t.Fatalf("call[%d] expected all tools/actions/ScheduledTask disabled: %#v", idx, c)
			}
		}

		chat, _ := svc.Store.Chat(ctx, "telegram", "9")
		if chat.SessionID != "main-chat-session" || chat.LastUsage != nil {
			t.Fatalf("AI task execution mutated main chat session or last_usage: %#v", chat)
		}
		ledger, err := svc.Store.SummarizeUsageLedger(ctx, t1.NextRun, taskZone)
		if err != nil {
			t.Fatal(err)
		}
		if ledger.Today.Turns != 2 || ledger.Today.InputTokens != 30 || ledger.Today.OutputTokens != 6 {
			t.Fatalf("expected 2 AI task runs recorded in usage ledger, got %+v", ledger)
		}

		// 7. Bind a static reminder task to AI mode and back.
		say(svc, rec, "/task cron 30 8 * * * 喝水提醒")
		got = rec.wait(t, 6)
		if !strings.Contains(got[5], "已创建 #3") {
			t.Fatalf("expected #3 created, got %q", got[5])
		}
		say(svc, rec, "/task ai bind 3 hello")
		got = rec.wait(t, 7)
		if !strings.Contains(got[6], "切换为 AI 极简任务") || !strings.Contains(got[6], "内容：hello") {
			t.Fatalf("expected bind confirmation, got %q", got[6])
		}
		t3, _, _ := svc.Store.TaskByID(ctx, 3)
		if t3.Mode != store.TaskModeAI || t3.Prompt != "hello" {
			t.Fatalf("unexpected bound task #3: %#v", t3)
		}
		say(svc, rec, "/task ai unbind 3")
		got = rec.wait(t, 8)
		if !strings.Contains(got[7], "恢复为静态定时提醒") {
			t.Fatalf("expected unbind confirmation, got %q", got[7])
		}
	})

	t.Run("429 rate limit error never retries or falls back", func(t *testing.T) {
		svc, engine, sent := taskService(t, dailyNews)
		svc.AllowTaskAI = true
		engine.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
			return engpkg.HeadlessResult{}, errors.New("429 too many requests")
		}
		runAt := time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone)
		id, err := svc.Store.AddTask(ctx, store.Task{
			Platform: "telegram",
			ChatID:   "9",
			UserID:   "1",
			Spec:     `{"kind":"cron","cron":"0 9 * * *"}`,
			Prompt:   "hi",
			Summary:  "Cron (0 9 * * *)：hi",
			NextRun:  runAt,
			Mode:     store.TaskModeAI,
		})
		if err != nil {
			t.Fatal(err)
		}
		svc.Now = func() time.Time { return runAt }
		if err := svc.RunTaskByID(ctx, id); err != nil {
			t.Fatalf("RunTaskByID: %v", err)
		}
		engine.mu.Lock()
		callCount := len(engine.calls)
		engine.mu.Unlock()
		if callCount != 1 {
			t.Fatalf("expected strictly 1 attempt on 429 error (no fallback retry), got %d", callCount)
		}
		pushed := sent.wait(t, 1)
		if !strings.Contains(pushed[0], "模型调用失败") {
			t.Fatalf("expected failure alert pushed, got %q", pushed[0])
		}
	})
}

func TestLegacyAIPromptWithNoReplySuppressedOnScheduledRun(t *testing.T) {
	ctx := context.Background()
	svc, _, sent := taskService(t, dailyNews)
	runAt := time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone)
	id, err := svc.Store.AddTask(ctx, store.Task{
		Platform: platform.Telegram,
		ChatID:   "9",
		UserID:   "1",
		Spec:     `{"kind":"daily","time":"09:00"}`,
		Prompt:   "先读 /srv/tradecal/trade_cal.txt，没有 fills_ 文件只回 [[NO_REPLY]]",
		Summary:  "每天 03:00：交易日检查T-1 fills",
		NextRun:  runAt,
	})
	if err != nil {
		t.Fatal(err)
	}

	svc.Now = func() time.Time { return runAt }
	if err := svc.RunTaskByID(ctx, id); err != nil {
		t.Fatalf("RunTaskByID: %v", err)
	}
	sent.mu.Lock()
	pushedCount := len(sent.msgs)
	sent.mu.Unlock()
	if pushedCount != 0 {
		t.Fatalf("expected legacy AI prompt containing [[NO_REPLY]] to be suppressed, got %d messages", pushedCount)
	}

	cmdReply := &recorder{}
	say(svc, cmdReply, "/task run 1")
	gotTrial := cmdReply.wait(t, 1)[0]
	if !strings.Contains(gotTrial, "/task bind 1") || !strings.Contains(gotTrial, "静态定时提醒模式") {
		t.Fatalf("expected migration guidance on /task run 1, got %q", gotTrial)
	}
}

func TestTaskDestAndNaturalUpdateResolveKnownChannels(t *testing.T) {
	ctx := context.Background()
	svc, engine := testService(t)
	svc.Location = taskZone
	svc.TaskLimit = 20
	svc.TaskMinInterval = time.Hour
	svc.Now = func() time.Time { return taskNow }

	tgRec := &goalRecorder{}
	dcRec := &goalRecorder{}
	svc.AllowedUsers = map[string]map[string]struct{}{
		platform.Telegram: {"1": {}},
		platform.Discord:  {"dc_u1": {}},
	}
	svc.Senders = map[string]platform.Replier{
		platform.Telegram: tgRec,
		platform.Discord:  dcRec,
	}

	if err := svc.Store.PutKnownChannel(ctx, store.KnownChannel{
		Platform:  platform.Discord,
		ChatID:    "158111222333444555",
		ChatTitle: "TradingServer",
		TopicName: "fills-alerts",
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.Store.PutKnownChannel(ctx, store.KnownChannel{
		Platform:  platform.Telegram,
		ChatID:    "-100778899",
		ThreadID:  "42",
		ChatTitle: "运维群",
		TopicName: "报警",
	}); err != nil {
		t.Fatal(err)
	}

	// Verify natural-language prompt creation passes KnownChannels into knownDestLabels.
	var capturedParsePrompt string
	engine.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		capturedParsePrompt = opts.Prompt
		return engpkg.HeadlessResult{
			SessionID:  opts.SessionID,
			Structured: json.RawMessage(`{"action":"create","task_id":0,"kind":"daily","at":"","time":"09:00","times":[],"weekdays":[],"month_days":[],"every_minutes":0,"date_file":"","cron":"","target_platform":"discord","target_destination":"fills-alerts","prompt":"巡检告警","summary":"每天 09:00：巡检告警","error":""}`),
		}, nil
	}
	dmRec := &recorder{}
	say(svc, dmRec, "/task 每天九点把巡检告警发到 fills-alerts 频道")
	createdMsg := dmRec.wait(t, 1)[0]
	if !strings.Contains(capturedParsePrompt, "TradingServer / #fills-alerts (discord)") {
		t.Fatalf("expected KnownChannels label in schedule prompt, got:\n%s", capturedParsePrompt)
	}
	if !strings.Contains(createdMsg, "fills-alerts") {
		t.Fatalf("expected created reply to show fills-alerts destination, got %q", createdMsg)
	}

	// Verify `/task dest` resolves a Telegram forum topic stored only in known_channels (no /dest bind).
	say(svc, dmRec, "/task dest 1 报警")
	destReply := dmRec.wait(t, 2)[1]
	if !strings.Contains(destReply, "报警") {
		t.Fatalf("expected /task dest 1 报警 to resolve known topic, got %q", destReply)
	}

	// Verify RunTaskByID delivers to the Telegram topic "-100778899#topic:42", NOT private DM "9".
	svc.Now = func() time.Time { return time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, 1); err != nil {
		t.Fatalf("RunTaskByID: %v", err)
	}
	msgs, _ := tgRec.waitSent(t, 1)
	if len(msgs) != 1 || msgs[0].chatID != "-100778899#topic:42" {
		t.Fatalf("expected delivery to topic -100778899#topic:42, got %#v", msgs)
	}
}

func TestTaskSkipDatesNaturalCommandRunAndAutoPrune(t *testing.T) {
	ctx := context.Background()
	svc, engine, sent := taskService(t, dailyNews)
	// Monday 2026-12-14 21:00 CST.
	monNight := time.Date(2026, 12, 14, 21, 0, 0, 0, taskZone)
	svc.Now = func() time.Time { return monNight }

	id, err := svc.Store.AddTask(ctx, store.Task{
		Platform: platform.Telegram,
		ChatID:   "9",
		UserID:   "1",
		Spec:     `{"kind":"daily","time":"03:00"}`,
		Prompt:   "巡检通知",
		Summary:  "每天 03:00：巡检通知",
		NextRun:  time.Date(2026, 12, 15, 3, 0, 0, 0, taskZone),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Natural language: skip Tuesday (2026-12-15) and Thursday (2026-12-17).
	engine.replyFor = func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		return engpkg.HeadlessResult{
			SessionID:  opts.SessionID,
			Structured: json.RawMessage(`{"action":"skip","task_id":1,"kind":"none","at":"","time":"","times":[],"weekdays":[],"month_days":[],"every_minutes":0,"date_file":"","cron":"","skip_dates":["2026-12-15","2026-12-17"],"target_platform":"none","target_destination":"","prompt":"","summary":"","error":""}`),
		}, nil
	}
	rec := &recorder{}
	say(svc, rec, "任务1 本周二和周四暂停执行")
	got1 := rec.wait(t, 1)[0]
	if !strings.Contains(got1, "12-15、12-17") || !strings.Contains(got1, "12-16 03:00") {
		t.Fatalf("unexpected natural skip_dates reply: %q", got1)
	}

	// `/task list` shows both skip dates and next run on Wednesday.
	say(svc, rec, "/task list")
	listMsg := rec.wait(t, 2)[1]
	if !strings.Contains(listMsg, "下次 12-16 03:00；跳过 12-15、12-17") {
		t.Fatalf("unexpected /task list skip display: %q", listMsg)
	}

	// 2. Tuesday 03:00 -> skipped (0 pushes).
	svc.Now = func() time.Time { return time.Date(2026, 12, 15, 3, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	sent.mu.Lock()
	if len(sent.msgs) != 0 {
		t.Fatalf("expected 0 messages on skipped Tuesday, got %#v", sent.msgs)
	}
	sent.mu.Unlock()

	// 3. Wednesday 03:00 -> executes, NextRun jumps over Thursday to Friday 12-18, and 2026-12-15 is auto-pruned.
	svc.Now = func() time.Time { return time.Date(2026, 12, 16, 3, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	pushedWed := sent.wait(t, 1)
	if len(pushedWed) != 1 || !strings.Contains(pushedWed[0], "巡检通知") {
		t.Fatalf("expected Wednesday execution, got %#v", pushedWed)
	}
	tAfterWed, _, _ := svc.Store.TaskByID(ctx, id)
	if !tAfterWed.NextRun.Equal(time.Date(2026, 12, 18, 3, 0, 0, 0, taskZone)) {
		t.Fatalf("expected NextRun on Friday 12-18 03:00, got %v", tAfterWed.NextRun.In(taskZone))
	}
	var specAfterWed schedule.Spec
	if err := json.Unmarshal([]byte(tAfterWed.Spec), &specAfterWed); err != nil {
		t.Fatal(err)
	}
	if strings.Join(specAfterWed.SkipDates, ",") != "2026-12-17" {
		t.Fatalf("expected 2026-12-15 pruned leaving only 2026-12-17, got %#v", specAfterWed.SkipDates)
	}

	// 4. Thursday 03:00 -> skipped (still 1 message total).
	svc.Now = func() time.Time { return time.Date(2026, 12, 17, 3, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	sent.mu.Lock()
	if len(sent.msgs) != 1 {
		t.Fatalf("expected Thursday skipped, got %#v", sent.msgs)
	}
	sent.mu.Unlock()

	// 5. Friday 03:00 -> executes, 2026-12-17 pruned, SkipDates becomes empty.
	svc.Now = func() time.Time { return time.Date(2026, 12, 18, 3, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	pushedFri := sent.wait(t, 2)
	if len(pushedFri) != 2 {
		t.Fatalf("expected Friday execution, got %#v", pushedFri)
	}
	tAfterFri, _, _ := svc.Store.TaskByID(ctx, id)
	var specAfterFri schedule.Spec
	_ = json.Unmarshal([]byte(tAfterFri.Spec), &specAfterFri)
	if len(specAfterFri.SkipDates) != 0 {
		t.Fatalf("expected all expired skip dates pruned on Friday, got %#v", specAfterFri.SkipDates)
	}

	// 6. Explicit `/task skip 1 <dates>` and `/task unskip 1 [date]`.
	say(svc, rec, "/task skip 1 2026-12-22,2026-12-24")
	gotCmdSkip := rec.wait(t, 3)[2]
	if !strings.Contains(gotCmdSkip, "12-22、12-24") {
		t.Fatalf("unexpected /task skip dates reply: %q", gotCmdSkip)
	}
	say(svc, rec, "/task unskip 1 2026-12-22")
	gotUnskipOne := rec.wait(t, 4)[3]
	if !strings.Contains(gotUnskipOne, "剩余跳过：12-24") {
		t.Fatalf("unexpected /task unskip single date reply: %q", gotUnskipOne)
	}
	say(svc, rec, "/task unskip 1")
	gotUnskipAll := rec.wait(t, 5)[4]
	if !strings.Contains(gotUnskipAll, "已清空 #1") {
		t.Fatalf("unexpected /task unskip all reply: %q", gotUnskipAll)
	}
}
