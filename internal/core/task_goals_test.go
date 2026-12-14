package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	engpkg "github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/group"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/store"
)

type goalRecorder struct {
	mu       sync.Mutex
	sent     []routedMsg
	edited   []routedMsg
	buttons  [][][]platform.Button
	editBtns [][][]platform.Button
	channels []platform.ChannelInfo
	failEdit bool
}

func (r *goalRecorder) Send(_ context.Context, chatID, text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, routedMsg{chatID: chatID, text: text})
	r.buttons = append(r.buttons, nil)
	return nil
}

func (r *goalRecorder) SendWithButtons(_ context.Context, chatID, text string, rows [][]platform.Button) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, routedMsg{chatID: chatID, text: text})
	r.buttons = append(r.buttons, rows)
	return nil
}

func (r *goalRecorder) EditWithButtons(_ context.Context, chatID, text string, rows [][]platform.Button) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failEdit {
		return errors.New("edit failed")
	}
	r.edited = append(r.edited, routedMsg{chatID: chatID, text: text})
	r.editBtns = append(r.editBtns, rows)
	return nil
}

func (r *goalRecorder) ListChannels(_ context.Context, _ []string) ([]platform.ChannelInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]platform.ChannelInfo(nil), r.channels...), nil
}

func (r *goalRecorder) waitSent(t *testing.T, n int) ([]routedMsg, [][][]platform.Button) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		if len(r.sent) >= n {
			msgs := append([]routedMsg(nil), r.sent...)
			btns := append([][][]platform.Button(nil), r.buttons...)
			r.mu.Unlock()
			return msgs, btns
		}
		r.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t.Fatalf("timed out waiting for %d sent messages (got %d)", n, len(r.sent))
	return nil, nil
}

func (r *goalRecorder) waitEdited(t *testing.T, n int) ([]routedMsg, [][][]platform.Button) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		if len(r.edited) >= n {
			msgs := append([]routedMsg(nil), r.edited...)
			btns := append([][][]platform.Button(nil), r.editBtns...)
			r.mu.Unlock()
			return msgs, btns
		}
		r.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t.Fatalf("timed out waiting for %d edited messages (got %d)", n, len(r.edited))
	return nil, nil
}

func (r *goalRecorder) reset() {
	r.mu.Lock()
	r.sent = nil
	r.edited = nil
	r.buttons = nil
	r.editBtns = nil
	r.mu.Unlock()
}

func findButtonByLabelContains(rows [][]platform.Button, sub string) (platform.Button, bool) {
	for _, row := range rows {
		for _, btn := range row {
			if strings.Contains(btn.Label, sub) {
				return btn, true
			}
		}
	}
	return platform.Button{}, false
}

func TestTaskGoalAutoDiscoveryMultiSelectAndSamePlatformDelivery(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	svc.Location = taskZone
	svc.TaskLimit = 20
	svc.TaskMinInterval = time.Hour
	svc.Now = func() time.Time { return taskNow }

	tgRec := &goalRecorder{}
	dcRec := &goalRecorder{
		channels: []platform.ChannelInfo{
			{Platform: platform.Discord, ChatID: "dc_ops", ChatTitle: "TechGuild", TopicName: "ops-alerts"},
			{Platform: platform.Discord, ChatID: "dc_dev", ChatTitle: "TechGuild", TopicName: "dev-chat"},
		},
	}
	svc.AllowedUsers = map[string]map[string]struct{}{
		platform.Telegram: {"1": {}},
		platform.Discord:  {"dc_u1": {}},
	}
	svc.AllowedGroups = map[string]map[string]struct{}{
		platform.Telegram: {"-100778899": {}},
		platform.Discord:  {"dc_ops": {}, "dc_dev": {}},
	}
	svc.Senders = map[string]platform.Replier{
		platform.Telegram: tgRec,
		platform.Discord:  dcRec,
	}

	// 1. Passive discovery in Telegram: one forum topic with TopicName, and one general group message without TopicName.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "-100778899", ThreadID: "42", TopicName: "技术", ChatTitle: "工作群",
		MessageID: "1", UserID: "1", IsGroup: true, Text: "hi", TextMessage: true,
	}, tgRec)
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "-100778899", ChatTitle: "工作群",
		MessageID: "2", UserID: "1", IsGroup: true, Text: "hello group", TextMessage: true,
	}, tgRec)
	waitIdle(t, svc, platform.Telegram, "-100778899#topic:42")
	waitIdle(t, svc, platform.Telegram, "-100778899")

	// Also ensure KnownChannels persisted both entries without requiring /dest bind.
	chs, err := svc.Store.KnownChannels(ctx, platform.Telegram)
	if err != nil || len(chs) != 2 {
		t.Fatalf("expected 2 KnownChannels in Telegram, got (%#v, %v)", chs, err)
	}

	// 2. Create task #1 in Telegram DM without explicit -p/-d.
	dmOut := &goalRecorder{}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1",
		Text: "/task cron 0 9 * * * 每日早报", TextMessage: true,
	}, dmOut)
	dmOut.waitSent(t, 1)
	dmOut.reset()

	// 3. `/task list` shows 🎯 目标 #1 and ⚙️ 设置默认推送目标 buttons.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1",
		Text: "/task list", TextMessage: true,
	}, dmOut)
	_, listBtns := dmOut.waitSent(t, 1)
	if !hasButtonCommand(listBtns[0], "/task goal 1") || !hasButtonCommand(listBtns[0], "/task goal default") {
		t.Fatalf("missing /task goal buttons in /task list: %#v", listBtns)
	}
	dmOut.reset()

	// 4. Open `/task goal 1` -> auto-discovers TG DM, Discord DM, TG group, TG #技术, Discord #ops-alerts, Discord #dev-chat.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1",
		Text: "/task goal 1", TextMessage: true,
	}, dmOut)
	panelMsgs, panelBtns := dmOut.waitSent(t, 1)
	panelText := panelMsgs[0].text
	for _, want := range []string{"Telegram 私聊", "Discord 私聊", "工作群 / #技术", "TechGuild / #ops-alerts"} {
		if !strings.Contains(panelText, want) {
			t.Fatalf("missing %q in /task goal panel:\n%s", want, panelText)
		}
	}
	dmOut.reset()

	// 5. Multi-select via DirectBotCallback buttons (edits in place via ButtonEditor!):
	//    Select TG 私聊, TG 工作群/#技术, and Discord ops-alerts.
	tgDMBtn, ok := findButtonByLabelContains(panelBtns[0], "TG 私聊")
	if !ok {
		t.Fatalf("missing TG 私聊 button in %#v", panelBtns[0])
	}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1", DirectBotCallback: true,
		Text: tgDMBtn.Command, TextMessage: true,
	}, dmOut)
	_, editBtns1 := dmOut.waitEdited(t, 1)

	tgTopicBtn, ok := findButtonByLabelContains(editBtns1[0], "技术")
	if !ok {
		t.Fatalf("missing 技术 button in %#v", editBtns1[0])
	}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1", DirectBotCallback: true,
		Text: tgTopicBtn.Command, TextMessage: true,
	}, dmOut)
	_, editBtns2 := dmOut.waitEdited(t, 2)

	dcOpsBtn, ok := findButtonByLabelContains(editBtns2[1], "ops-alerts")
	if !ok {
		t.Fatalf("missing ops-alerts button in %#v", editBtns2[1])
	}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1", DirectBotCallback: true,
		Text: dcOpsBtn.Command, TextMessage: true,
	}, dmOut)
	editMsgs3, editBtns3 := dmOut.waitEdited(t, 3)
	if !strings.Contains(editMsgs3[2].text, "已勾选") {
		t.Fatalf("expected toggle confirmation in edit: %q", editMsgs3[2].text)
	}

	// Verify done button clears buttons in place.
	doneBtn, ok := findButtonByLabelContains(editBtns3[2], "完成")
	if !ok {
		t.Fatalf("missing done button in %#v", editBtns3[2])
	}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1", DirectBotCallback: true,
		Text: doneBtn.Command, TextMessage: true,
	}, dmOut)
	editMsgs4, editBtns4 := dmOut.waitEdited(t, 4)
	if len(editBtns4[3]) != 0 || !strings.Contains(editMsgs4[3].text, "已保存 #1") {
		t.Fatalf("expected clean done edit, got text=%q btns=%#v", editMsgs4[3].text, editBtns4[3])
	}
	if len(dmOut.sent) != 0 {
		t.Fatalf("expected all button toggles to edit in place without spamming new messages, got %d sent", len(dmOut.sent))
	}

	// 6. Execute RunTaskByID(1): verify SAME-PLATFORM multiple targets (TG DM "1" + TG topic "-100778899#topic:42")
	//    AND Discord channel "dc_ops" each receive exactly 1 message.
	tgRec.reset()
	dcRec.reset()
	svc.Now = func() time.Time { return time.Date(2026, 10, 19, 9, 0, 0, 0, taskZone) }
	if err := svc.RunTaskByID(ctx, 1); err != nil {
		t.Fatalf("RunTaskByID: %v", err)
	}
	tgSent, _ := tgRec.waitSent(t, 2)
	dcSent, _ := dcRec.waitSent(t, 1)
	if len(tgSent) != 2 {
		t.Fatalf("expected 2 TG deliveries (DM + topic), got %#v", tgSent)
	}
	gotTGChats := map[string]bool{tgSent[0].chatID: true, tgSent[1].chatID: true}
	if !gotTGChats["1"] || !gotTGChats["-100778899#topic:42"] {
		t.Fatalf("unexpected TG delivery targets: %#v", tgSent)
	}
	if len(dcSent) != 1 || dcSent[0].chatID != "dc_ops" {
		t.Fatalf("unexpected Discord delivery targets: %#v", dcSent)
	}
}

func TestTaskGoalDefaultInheritanceAndTextModeAndPagination(t *testing.T) {
	ctx := context.Background()
	svc, eng := testService(t)
	svc.Location = taskZone
	svc.TaskLimit = 20
	svc.TaskMinInterval = time.Hour
	svc.Now = func() time.Time { return taskNow }

	var chans []platform.ChannelInfo
	for i := 1; i <= 9; i++ {
		chans = append(chans, platform.ChannelInfo{
			Platform:  platform.Discord,
			ChatID:    fmt.Sprintf("dc_ch_%02d", i),
			ChatTitle: "BigGuild",
			TopicName: fmt.Sprintf("room-%02d", i),
		})
	}
	tgRec := &goalRecorder{}
	dcRec := &goalRecorder{channels: chans}
	svc.AllowedUsers = map[string]map[string]struct{}{
		platform.Telegram: {"1": {}},
		platform.Discord:  {"dc_u1": {}},
	}
	svc.AllowedGroups = map[string]map[string]struct{}{
		platform.Discord: {"*": {}},
	}
	svc.Senders = map[string]platform.Replier{
		platform.Telegram: tgRec,
		platform.Discord:  dcRec,
	}

	// 1. Set global default goals in text mode: TG DM + room-01 + room-02.
	dmOut := &goalRecorder{}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1",
		Text: "/task goal default tg,room-01,room-02", TextMessage: true,
	}, dmOut)
	msgs, btns := dmOut.waitSent(t, 1)
	if !strings.Contains(msgs[0].text, "Telegram 私聊") || !strings.Contains(msgs[0].text, "room-01") || !strings.Contains(msgs[0].text, "room-02") {
		t.Fatalf("unexpected default goal text response: %q", msgs[0].text)
	}
	// Pagination must appear because total options = 2 DMs + 9 Discord channels = 11 > 8.
	if !hasButtonCommand(btns[0], "/task goal default p 2") {
		t.Fatalf("expected pagination button for >8 options, got %#v", btns[0])
	}
	dmOut.reset()

	// Verify page 2 callback renders page 2 and fits <= 5 rows.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1", DirectBotCallback: true,
		Text: "/task goal default p 2", TextMessage: true,
	}, dmOut)
	edMsgs, edBtns := dmOut.waitEdited(t, 1)
	if !strings.Contains(edMsgs[0].text, "第 2/2 页") || len(edBtns[0]) > 5 {
		t.Fatalf("unexpected page 2 render: text=%q rows=%d", edMsgs[0].text, len(edBtns[0]))
	}
	dmOut.reset()

	// 2. Create a natural-language task WITHOUT -p/-d -> inherits the 3 default goals.
	eng.replyFor = func(_ engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
		return engpkg.HeadlessResult{
			SessionID:  "s1",
			Structured: json.RawMessage(`{"action":"create","task_id":0,"kind":"daily","at":"","time":"09:00","times":[],"weekdays":[],"month_days":[],"every_minutes":0,"date_file":"","cron":"","target_platform":"none","target_destination":"","prompt":"巡检日报","summary":"每天 09:00：巡检日报","error":""}`),
		}, nil
	}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1",
		Text: "/task 每天早上9点发巡检日报", TextMessage: true,
	}, dmOut)
	createdMsgs, _ := dmOut.waitSent(t, 1)
	if !strings.Contains(createdMsgs[0].text, "3") && !strings.Contains(createdMsgs[0].text, "room-02") {
		t.Fatalf("expected inherited default goals in confirmation: %q", createdMsgs[0].text)
	}
	t1, ok, err := svc.Store.TaskByID(ctx, 1)
	if err != nil || !ok || len(t1.TargetGoals) != 3 {
		t.Fatalf("expected task #1 to inherit 3 default goals, got %#v (err=%v)", t1.TargetGoals, err)
	}
	dmOut.reset()

	// 3. Create a task WITH explicit `-p dc` -> overrides global default.
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1",
		Text: "/task cron -p dc 0 10 * * * 仅Discord", TextMessage: true,
	}, dmOut)
	dmOut.waitSent(t, 1)
	t2, _, _ := svc.Store.TaskByID(ctx, 2)
	if len(t2.TargetGoals) != 1 || t2.TargetGoals[0].Kind != "dm" || t2.TargetGoals[0].Platform != platform.Discord {
		t.Fatalf("expected explicit -p dc to override default, got %#v", t2.TargetGoals)
	}
	dmOut.reset()

	// 4. Test `/task run 1` from Telegram DM: DM gets direct reply AND Discord channels get mirrored!
	tgRec.reset()
	dcRec.reset()
	dmOut.failEdit = true // ensure fallback path doesn't break normal /task run
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1",
		Text: "/task run 1", TextMessage: true,
	}, dmOut)
	runReply, _ := dmOut.waitSent(t, 1)
	if !strings.Contains(runReply[0].text, "巡检日报") {
		t.Fatalf("expected direct reply for /task run 1, got %q", runReply[0].text)
	}
	dcMirrored, _ := dcRec.waitSent(t, 2)
	if len(dcMirrored) != 2 {
		t.Fatalf("expected 2 Discord channel deliveries from /task run 1, got %#v", dcMirrored)
	}
}

func TestDiscordSnowflakeIDDoesNotOverwriteChannelNameAndSelfHeals(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	svc.Location = taskZone
	svc.TaskLimit = 20
	svc.TaskMinInterval = time.Hour
	svc.Now = func() time.Time { return taskNow }

	const (
		opsSnowflake    = "1482910482910482910"
		threadSnowflake = "1482910482910482999"
		guildSnowflake  = "1482910482910482000"
	)

	dcRec := &goalRecorder{
		channels: []platform.ChannelInfo{
			{Platform: platform.Discord, ChatID: opsSnowflake, ChatTitle: "MyServer", TopicName: "ops"},
			{Platform: platform.Discord, ChatID: threadSnowflake, ChatTitle: "MyServer / #general", TopicName: "release-thread"},
		},
	}
	svc.AllowedUsers = map[string]map[string]struct{}{
		platform.Discord: {"dc_u1": {}},
	}
	// Configure both a 19-digit channel Snowflake ID and a raw 19-digit Guild ID in AllowedGroups.
	svc.AllowedGroups = map[string]map[string]struct{}{
		platform.Discord: {opsSnowflake: {}, guildSnowflake: {}},
	}
	svc.Senders = map[string]platform.Replier{
		platform.Discord: dcRec,
	}

	// Pre-populate a task whose saved goal carries a stale 22-rune fallback label ("群聊 <19-digit-id>").
	taskID, err := svc.Store.AddTask(ctx, store.Task{
		Platform: platform.Discord,
		ChatID:   "dm-u1",
		UserID:   "dc_u1",
		Spec:     `{"kind":"daily","time":"09:00"}`,
		Prompt:   "check discord",
		Summary:  "每天 09:00：check discord",
		NextRun:  taskNow.Add(time.Hour),
		TargetGoals: []store.TaskGoal{{
			Kind:     "channel",
			Platform: platform.Discord,
			ChatID:   opsSnowflake,
			Label:    "群聊 " + opsSnowflake,
		}},
	})
	if err != nil {
		t.Fatalf("AddTask: %v", err)
	}

	// 1. Check nested Discord thread button formatting.
	nestedShort := formatGoalShortButton(store.TaskGoal{
		Kind:     "channel",
		Platform: platform.Discord,
		ChatID:   threadSnowflake,
		Label:    "MyServer / #general / #release-thread",
	})
	if nestedShort != "📢 Discord·#release-thread" {
		t.Fatalf("expected nested thread button label 📢 Discord·#release-thread, got %q", nestedShort)
	}

	// 2. Open `/task goal 1`: real channel names must NOT be overwritten by "群聊 <19-digit-id>",
	//    raw guild ID must NOT appear as a bogus channel, and saved task label must self-heal in SQLite!
	dmOut := &goalRecorder{}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Discord, ChatID: "dm-u1", UserID: "dc_u1",
		Text: fmt.Sprintf("/task goal %d", taskID), TextMessage: true,
	}, dmOut)
	msgs, btns := dmOut.waitSent(t, 1)
	panel := msgs[0].text
	if !strings.Contains(panel, "MyServer / #ops") {
		t.Fatalf("expected real channel name MyServer / #ops in panel:\n%s", panel)
	}
	if strings.Contains(panel, "群聊 "+opsSnowflake) {
		t.Fatalf("stale fallback label 群聊 %s must not overwrite real channel name:\n%s", opsSnowflake, panel)
	}
	if strings.Contains(panel, guildSnowflake) {
		t.Fatalf("raw guild ID %s must not appear as a channel entry:\n%s", guildSnowflake, panel)
	}
	if _, ok := findButtonByLabelContains(btns[0], "#release-thread"); !ok {
		t.Fatalf("expected #release-thread button in %#v", btns[0])
	}

	healed, ok, err := svc.Store.TaskByID(ctx, taskID)
	if err != nil || !ok || len(healed.TargetGoals) != 1 || healed.TargetGoals[0].Label != "MyServer / #ops" {
		t.Fatalf("expected pre-saved task label to self-heal in SQLite, got %#v (err=%v)", healed.TargetGoals, err)
	}
	dmOut.reset()

	// 3. Even if a stale fallback task exists before `/task goal` is opened, `/task list` and `/task goal` overview
	//    enrich from KnownChannels and show real channel names instead of raw IDs.
	task2ID, err := svc.Store.AddTask(ctx, store.Task{
		Platform: platform.Discord,
		ChatID:   "dm-u1",
		UserID:   "dc_u1",
		Spec:     `{"kind":"daily","time":"10:00"}`,
		Prompt:   "second task",
		Summary:  "每天 10:00：second task",
		NextRun:  taskNow.Add(2 * time.Hour),
		TargetGoals: []store.TaskGoal{{
			Kind:     "channel",
			Platform: platform.Discord,
			ChatID:   threadSnowflake,
			Label:    "群聊 " + threadSnowflake,
		}},
	})
	if err != nil {
		t.Fatalf("AddTask #2: %v", err)
	}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Discord, ChatID: "dm-u1", UserID: "dc_u1",
		Text: "/task list", TextMessage: true,
	}, dmOut)
	listMsgs, _ := dmOut.waitSent(t, 1)
	if !strings.Contains(listMsgs[0].text, fmt.Sprintf("#%d [Discord · MyServer / #general / #release-thread]", task2ID)) {
		t.Fatalf("expected /task list to enrich stale label from KnownChannels, got:\n%s", listMsgs[0].text)
	}
	dmOut.reset()

	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Discord, ChatID: "dm-u1", UserID: "dc_u1",
		Text: "/task goal", TextMessage: true,
	}, dmOut)
	ovMsgs, _ := dmOut.waitSent(t, 1)
	if !strings.Contains(ovMsgs[0].text, "MyServer / #general / #release-thread") || strings.Contains(ovMsgs[0].text, "群聊 "+threadSnowflake) {
		t.Fatalf("expected /task goal overview to enrich stale label, got:\n%s", ovMsgs[0].text)
	}
}

func TestTaskGoalDiscordSuppressesNumericIDsAcrossPaginationAndGroupBus(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	svc.Location = taskZone
	svc.TaskLimit = 20
	svc.TaskMinInterval = time.Hour
	svc.Now = func() time.Time { return taskNow }

	const (
		guildSnowflake    = "1578763090244276306"
		categorySnowflake = "1580019220849098912"
		staleKnownID      = "1580019220849098999"
		busRoomID         = "1580019220849098888"
	)

	var dcChans []platform.ChannelInfo
	for i := 1; i <= 7; i++ {
		dcChans = append(dcChans, platform.ChannelInfo{
			Platform:  platform.Discord,
			ChatID:    fmt.Sprintf("15900000000000000%02d", i),
			ChatTitle: "QuantGuild",
			TopicName: fmt.Sprintf("chan-%02d", i),
		})
	}
	dcRec := &goalRecorder{channels: dcChans}
	tgRec := &goalRecorder{}

	bus, err := group.Open(filepath.Join(t.TempDir(), "group-bus"))
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()
	if _, err := bus.SetRoomEnabled(ctx, platform.Discord, busRoomID, true, group.ModeMention, 1); err != nil {
		t.Fatal(err)
	}
	svc.GroupBus = bus

	svc.AllowedUsers = map[string]map[string]struct{}{
		platform.Telegram: {"1": {}},
		platform.Discord:  {"dc_u1": {}},
	}
	svc.AllowedGroups = map[string]map[string]struct{}{
		platform.Discord: {guildSnowflake: {}, categorySnowflake: {}},
	}
	svc.Senders = map[string]platform.Replier{
		platform.Telegram: tgRec,
		platform.Discord:  dcRec,
	}

	// Seed a stale unnamed Discord row in known_channels and an unnamed Telegram forum topic row.
	if err := svc.Store.PutKnownChannel(ctx, store.KnownChannel{
		Platform: platform.Discord,
		ChatID:   staleKnownID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.Store.PutKnownChannel(ctx, store.KnownChannel{
		Platform:  platform.Telegram,
		ChatID:    "-100778899",
		ThreadID:  "42",
		ChatTitle: "运维群",
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Store.AddTask(ctx, store.Task{
		Platform: platform.Telegram,
		ChatID:   "1",
		UserID:   "1",
		Spec:     `{"kind":"daily","time":"09:00"}`,
		Prompt:   "check",
		Summary:  "每天 09:00：check",
		NextRun:  taskNow.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Open `/task goal 1` (live discovery): 2 DMs + 7 named Discord channels + 1 TG unnamed topic = 10 options.
	dmOut := &goalRecorder{}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1",
		Text: "/task goal 1", TextMessage: true,
	}, dmOut)
	msgs1, btns1 := dmOut.waitSent(t, 1)
	for _, forbidden := range []string{guildSnowflake, categorySnowflake, staleKnownID, busRoomID} {
		if strings.Contains(msgs1[0].text, forbidden) {
			t.Fatalf("initial panel leaked numeric Discord ID %s:\n%s", forbidden, msgs1[0].text)
		}
	}
	if !strings.Contains(msgs1[0].text, "共 10 个可选频道") {
		t.Fatalf("expected 10 options total (2 DM + 7 named Discord + 1 TG topic), got:\n%s", msgs1[0].text)
	}

	// 2. Paginate to page 2 (non-live `refreshLive=false`): numeric Discord IDs must STILL be suppressed, count stays 10!
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1", DirectBotCallback: true,
		Text: "/task goal 1 p 2", TextMessage: true,
	}, dmOut)
	edMsgs, _ := dmOut.waitEdited(t, 1)
	for _, forbidden := range []string{guildSnowflake, categorySnowflake, staleKnownID, busRoomID} {
		if strings.Contains(edMsgs[0].text, forbidden) {
			t.Fatalf("page 2 leaked numeric Discord ID %s:\n%s", forbidden, edMsgs[0].text)
		}
	}
	if !strings.Contains(edMsgs[0].text, "共 10 个可选频道") {
		t.Fatalf("page 2 total count changed unexpectedly:\n%s", edMsgs[0].text)
	}
	if !strings.Contains(edMsgs[0].text, "运维群 / #话题42") {
		t.Fatalf("expected unnamed TG topic to render with #话题42 suffix on page 2, got:\n%s", edMsgs[0].text)
	}

	// 3. Toggle an option (non-live `refreshLive=false`): numeric Discord IDs remain suppressed.
	chanBtn, ok := findButtonByLabelContains(btns1[0], "chan-01")
	if !ok {
		t.Fatalf("missing chan-01 button on page 1: %#v", btns1[0])
	}
	svc.Handle(ctx, platform.Inbound{
		Platform: platform.Telegram, ChatID: "1", UserID: "1", DirectBotCallback: true,
		Text: chanBtn.Command, TextMessage: true,
	}, dmOut)
	edMsgs2, _ := dmOut.waitEdited(t, 2)
	for _, forbidden := range []string{guildSnowflake, categorySnowflake, staleKnownID, busRoomID} {
		if strings.Contains(edMsgs2[1].text, forbidden) {
			t.Fatalf("toggle callback leaked numeric Discord ID %s:\n%s", forbidden, edMsgs2[1].text)
		}
	}
	if !strings.Contains(edMsgs2[1].text, "共 10 个可选频道") {
		t.Fatalf("toggle total count changed unexpectedly:\n%s", edMsgs2[1].text)
	}
}
