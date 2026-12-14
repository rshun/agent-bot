package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rshun/agent-bot/internal/config"
	"github.com/rshun/agent-bot/internal/group"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/sandbox"
	"github.com/rshun/agent-bot/internal/store"
)

func TestParsePushArgs(t *testing.T) {
	req, err := parsePushArgs([]string{"-p", "tg", "--chat", "123", "-f", "/srv/a.csv", "盘前检查", "无异常"}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if req.Platform != "telegram" || req.ChatID != "123" || len(req.Files) != 1 || req.Files[0] != "/srv/a.csv" || req.Text != "盘前检查 无异常" {
		t.Fatalf("unexpected req: %#v", req)
	}

	pipedReq, err := parsePushArgs(nil, strings.NewReader("来自管道的通知\n"), true)
	if err != nil || pipedReq.Text != "来自管道的通知" {
		t.Fatalf("piped got %#v, err %v", pipedReq, err)
	}

	if _, err := parsePushArgs(nil, nil, false); err == nil {
		t.Fatal("expected error when both text and file are empty")
	}

	taskReq, err := parsePushArgs([]string{"-t", "7", "按任务发送"}, nil, false)
	if err != nil || taskReq.TaskID != 7 || taskReq.Text != "按任务发送" {
		t.Fatalf("unexpected -t req: %#v, err=%v", taskReq, err)
	}
	taskEqReq, err := parsePushArgs([]string{"--task=12", "按等号任务发送"}, nil, false)
	if err != nil || taskEqReq.TaskID != 12 || taskEqReq.Text != "按等号任务发送" {
		t.Fatalf("unexpected --task= req: %#v, err=%v", taskEqReq, err)
	}
	if _, err := parsePushArgs([]string{"--task", "0", "bad"}, nil, false); err == nil {
		t.Fatal("expected error for non-positive --task id")
	}
}

func TestParseCLI(t *testing.T) {
	inv, err := parseCLI(nil)
	if err != nil || inv.Mode != modeDaemon {
		t.Fatalf("empty args: %#v, err=%v", inv, err)
	}

	for _, flag := range []string{"-v", "--version", "version"} {
		if inv, err := parseCLI([]string{flag}); err != nil || inv.Mode != modeVersion {
			t.Fatalf("%s: %#v, err=%v", flag, inv, err)
		}
	}
	for _, flag := range []string{"-h", "--help", "help"} {
		if inv, err := parseCLI([]string{flag}); err != nil || inv.Mode != modeHelp {
			t.Fatalf("%s: %#v, err=%v", flag, inv, err)
		}
	}

	inv, err = parseCLI([]string{"send", "-p", "dc", "升级成功"})
	if err != nil || inv.Mode != modePush || !reflect.DeepEqual(inv.PushArgs, []string{"-p", "dc", "升级成功"}) {
		t.Fatalf("send after: %#v, err=%v", inv, err)
	}
	inv, err = parseCLI([]string{"-p", "dc", "send", "升级成功"})
	if err != nil || inv.Mode != modePush || !reflect.DeepEqual(inv.PushArgs, []string{"-p", "dc", "升级成功"}) {
		t.Fatalf("flags before send: %#v, err=%v", inv, err)
	}
	inv, err = parseCLI([]string{"--platform=tg", "-f", "/srv/a.csv", "notify", "日报"})
	if err != nil || inv.Mode != modePush || !reflect.DeepEqual(inv.PushArgs, []string{"--platform=tg", "-f", "/srv/a.csv", "日报"}) {
		t.Fatalf("flags before notify: %#v, err=%v", inv, err)
	}
	inv, err = parseCLI([]string{"push", "部署完成"})
	if err != nil || inv.Mode != modePush || !reflect.DeepEqual(inv.PushArgs, []string{"部署完成"}) {
		t.Fatalf("push alias: %#v, err=%v", inv, err)
	}
	inv, err = parseCLI([]string{"-t", "3", "send", "任务推送"})
	if err != nil || inv.Mode != modePush || !reflect.DeepEqual(inv.PushArgs, []string{"-t", "3", "任务推送"}) {
		t.Fatalf("-t before send: %#v, err=%v", inv, err)
	}
	inv, err = parseCLI([]string{"--task=5", "notify", "任务推送"})
	if err != nil || inv.Mode != modePush || !reflect.DeepEqual(inv.PushArgs, []string{"--task=5", "任务推送"}) {
		t.Fatalf("--task= before notify: %#v, err=%v", inv, err)
	}

	inv, err = parseCLI([]string{"run-task", "42"})
	if err != nil || inv.Mode != modeRunTask || inv.TaskID != 42 {
		t.Fatalf("run-task: %#v, err=%v", inv, err)
	}
	inv, err = parseCLI([]string{"risk-shim", "git", "push", "origin", "feat/demo"})
	if err != nil || inv.Mode != modeRiskShim || !reflect.DeepEqual(inv.ShimArgs, []string{"git", "push", "origin", "feat/demo"}) {
		t.Fatalf("risk-shim: %#v, err=%v", inv, err)
	}
	for _, flag := range []string{"setup", "--setup", "install"} {
		if inv, err := parseCLI([]string{flag}); err != nil || inv.Mode != modeSetup {
			t.Fatalf("%s: %#v, err=%v", flag, inv, err)
		}
	}
	if inv, err := parseCLI([]string{"serve"}); err != nil || inv.Mode != modeDaemon || !inv.ExplicitDaemon {
		t.Fatalf("serve: %#v, err=%v", inv, err)
	}
	if inv, err := parseCLI([]string{"autostart", "on"}); err != nil || inv.Mode != modeAutoStart || inv.AutoStartAction != "on" {
		t.Fatalf("autostart on: %#v, err=%v", inv, err)
	}
	if inv, err := parseCLI([]string{"autostart", "off"}); err != nil || inv.Mode != modeAutoStart || inv.AutoStartAction != "off" {
		t.Fatalf("autostart off: %#v, err=%v", inv, err)
	}
	if inv, err := parseCLI([]string{"autostart"}); err != nil || inv.Mode != modeAutoStart || inv.AutoStartAction != "status" {
		t.Fatalf("autostart default: %#v, err=%v", inv, err)
	}
	inv, err = parseCLI([]string{"run-task", "42", "--data-dir", "/srv/data", "--env-file", "/srv/.env"})
	if err != nil || inv.Mode != modeRunTask || inv.TaskID != 42 || inv.DataDir != "/srv/data" || inv.EnvFile != "/srv/.env" {
		t.Fatalf("run-task flags after: %#v, err=%v", inv, err)
	}
	inv, err = parseCLI([]string{"--data-dir", "/srv/data", "--env-file", "/srv/.env", "run-task", "7"})
	if err != nil || inv.Mode != modeRunTask || inv.TaskID != 7 || inv.DataDir != "/srv/data" || inv.EnvFile != "/srv/.env" {
		t.Fatalf("run-task flags before: %#v, err=%v", inv, err)
	}
	if _, err := parseCLI([]string{"run-task"}); err == nil {
		t.Fatal("expected error for bare run-task")
	}
	if _, err := parseCLI([]string{"run-task", "abc"}); err == nil {
		t.Fatal("expected error for non-numeric task id")
	}
	if _, err := parseCLI([]string{"run-task", "42", "--data-dir"}); err == nil {
		t.Fatal("expected error for missing --data-dir value")
	}

	inv, err = parseCLI([]string{"agy-hook"})
	if err != nil || inv.Mode != modeAGYHook {
		t.Fatalf("agy-hook: %#v, err=%v", inv, err)
	}
	inv, err = parseCLI([]string{"mcp-bridge", "--url", "http://127.0.0.1:41234/mcp"})
	if err != nil || inv.Mode != modeMCPBridge || inv.BridgeURL != "http://127.0.0.1:41234/mcp" {
		t.Fatalf("mcp-bridge: %#v, err=%v", inv, err)
	}
	inv, err = parseCLI([]string{"mcp-bridge", "--url=http://127.0.0.1:51234/mcp"})
	if err != nil || inv.Mode != modeMCPBridge || inv.BridgeURL != "http://127.0.0.1:51234/mcp" {
		t.Fatalf("mcp-bridge=: %#v, err=%v", inv, err)
	}
	if _, err := parseCLI([]string{"mcp-bridge"}); err == nil {
		t.Fatal("expected error for bare mcp-bridge")
	}

	for _, bad := range [][]string{
		{"--unknown-flag"},
		{"pushtest", "hello"},
		{"-p", "dc", "unknown", "hello"},
	} {
		if _, err := parseCLI(bad); err == nil {
			t.Fatalf("expected error for %v, got nil", bad)
		}
	}
}

func TestTargetPlatformsDefaultDualPush(t *testing.T) {
	ctx := context.Background()
	dualCfg := config.Config{
		TelegramToken: "placeholder-tg-val",
		DiscordToken:  "placeholder-dc-val",
		TelegramUsers: map[string]struct{}{"10001": {}},
		DiscordUsers:  map[string]struct{}{"20002": {}},
	}

	plats, err := targetPlatforms(ctx, dualCfg, nil, pushRequest{Text: "hello"})
	if err != nil || !reflect.DeepEqual(plats, []string{platform.Telegram, platform.Discord}) {
		t.Fatalf("dual default got %v, err=%v", plats, err)
	}

	plats, err = targetPlatforms(ctx, dualCfg, nil, pushRequest{Platform: platform.Discord, Text: "hello"})
	if err != nil || !reflect.DeepEqual(plats, []string{platform.Discord}) {
		t.Fatalf("explicit dc got %v, err=%v", plats, err)
	}
	plats, err = targetPlatforms(ctx, dualCfg, nil, pushRequest{Platform: platform.Telegram, Text: "hello"})
	if err != nil || !reflect.DeepEqual(plats, []string{platform.Telegram}) {
		t.Fatalf("explicit tg got %v, err=%v", plats, err)
	}

	plats, err = targetPlatforms(ctx, dualCfg, nil, pushRequest{ChatID: "20002", Text: "hello"})
	if err != nil || !reflect.DeepEqual(plats, []string{platform.Discord}) {
		t.Fatalf("chat infer dc got %v, err=%v", plats, err)
	}

	if _, err := targetPlatforms(ctx, dualCfg, nil, pushRequest{ChatID: "99999", Text: "hello"}); err == nil {
		t.Fatal("expected error for unknown --chat without -p on dual platform")
	}

	t.Setenv("AGENT_BOT_TASK_PLATFORM", "telegram")
	plats, err = targetPlatforms(ctx, dualCfg, nil, pushRequest{Text: "hello"})
	if err != nil || !reflect.DeepEqual(plats, []string{platform.Telegram}) {
		t.Fatalf("env task platform tg got %v, err=%v", plats, err)
	}
	plats, err = targetPlatforms(ctx, dualCfg, nil, pushRequest{Platform: platform.Discord, Text: "hello"})
	if err != nil || !reflect.DeepEqual(plats, []string{platform.Discord}) {
		t.Fatalf("explicit -p dc override got %v, err=%v", plats, err)
	}
}

func TestEnvCandidateAndResolveDataDir(t *testing.T) {
	exeDir := t.TempDir()
	paths := envCandidatePaths("", []string{exeDir})
	wantEnv := filepath.Join(exeDir, ".env")
	if paths[len(paths)-1] != wantEnv {
		t.Fatalf("expected exe .env %q in %v", wantEnv, paths)
	}

	dataDir := filepath.Join(exeDir, "data")
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "bot.db"), []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	nonExistentDefault := filepath.Join(t.TempDir(), "missing-data")
	if got := resolveDataDir(nonExistentDefault, wantEnv, []string{exeDir}); got != dataDir {
		t.Fatalf("resolveDataDir got %q, want %q", got, dataDir)
	}
}

func TestIsNoReplyPushTextAndRunPushSilentSkip(t *testing.T) {
	for _, s := range []string{"[[NO_REPLY]]", "  [[NO_REPLY]]\n", "`[[NO_REPLY]]`"} {
		if !isNoReplyPushText(s) {
			t.Fatalf("expected isNoReplyPushText(%q) == true", s)
		}
	}
	for _, s := range []string{"", "正常通知", "[[NO_REPLY]] 附带内容"} {
		if isNoReplyPushText(s) {
			t.Fatalf("expected isNoReplyPushText(%q) == false", s)
		}
	}
	if err := runPushCommand(context.Background(), config.Config{}, nil, sandbox.Policy{}, []string{"[[NO_REPLY]]"}); err != nil {
		t.Fatalf("expected silent nil return for [[NO_REPLY]], got %v", err)
	}
}

type fakeDiscordDMClient struct {
	dmChannels map[string]bool
	verifyErrs map[string]error
	openErr    error
	openedFor  string
}

func (f *fakeDiscordDMClient) OpenDM(_ context.Context, userID string) (string, error) {
	if f.openErr != nil {
		return "", f.openErr
	}
	f.openedFor = userID
	return "dm-" + userID, nil
}

func (f *fakeDiscordDMClient) IsDMChannel(_ context.Context, channelID string) (bool, error) {
	if err := f.verifyErrs[channelID]; err != nil {
		return false, err
	}
	return f.dmChannels[channelID], nil
}

func TestPickDiscordRecipientChatFailsClosedOnVerificationError(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "data"), "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Seed an older confirmed DM and a newer legacy unflagged channel whose type check times out.
	if err := db.SetSession(ctx, platform.Discord, "1500000000000000001", "dc-confirmed-dm"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSession(ctx, platform.Discord, "1588888888888888888", "dc-unverified-legacy"); err != nil {
		t.Fatal(err)
	}

	// Case 1: unverified candidate times out, next candidate is confirmed DM -> picks confirmed DM and does NOT mislabel unverified channel as group.
	bot1 := &fakeDiscordDMClient{
		dmChannels: map[string]bool{"1500000000000000001": true},
		verifyErrs: map[string]error{"1588888888888888888": context.DeadlineExceeded},
	}
	got, err := pickDiscordRecipientChat(ctx, config.Config{}, db, bot1)
	if err != nil || got != "1500000000000000001" {
		t.Fatalf("expected fallback to confirmed DM 1500000000000000001, got %q err=%v", got, err)
	}
	if db.IsGroupChat(ctx, platform.Discord, "1588888888888888888") {
		t.Fatal("transient verification timeout must not permanently flag candidate as group chat")
	}

	// Case 2: all known candidates fail verification and no allowed user OpenDM succeeds -> returns retryable error rather than delivering to unconfirmed channel.
	bot2 := &fakeDiscordDMClient{
		verifyErrs: map[string]error{
			"1588888888888888888": context.DeadlineExceeded,
			"1500000000000000001": context.DeadlineExceeded,
		},
	}
	got2, err2 := pickDiscordRecipientChat(ctx, config.Config{}, db, bot2)
	if err2 == nil || got2 != "" {
		t.Fatalf("expected retryable verification error instead of unconfirmed channel, got chat=%q err=%v", got2, err2)
	}
}

func TestPushRecipientsIgnorePollutedGroupChatsAndHealStore(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	busDir := filepath.Join(t.TempDir(), "group-bus")

	db, err := store.Open(dataDir, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Seed private DMs first (older updated_at), then simulate pre-fix group chat rows with newer updated_at.
	if err := db.SetSession(ctx, platform.Telegram, "100000001", "tg-dm"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSession(ctx, platform.Discord, "1500000000000000001", "dc-dm"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSession(ctx, platform.Telegram, "-100999888777", "tg-grp"); err != nil {
		t.Fatal(err)
	}
	// Two Discord guild channels: one recorded in shared group.db, one discovered live via IsDMChannel=false.
	if err := db.SetSession(ctx, platform.Discord, "1500000000000000002", "dc-grp-bus"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSession(ctx, platform.Discord, "1588888888888888888", "dc-grp-api"); err != nil {
		t.Fatal(err)
	}

	bus, err := group.Open(busDir)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = bus.SetRoomEnabled(ctx, platform.Discord, "1500000000000000002", true, group.ModeRoundtable, 4)
	bus.Close()

	cfg := config.Config{
		TelegramUsers: map[string]struct{}{"100000001": {}},
		DiscordUsers:  map[string]struct{}{"dc_user_1": {}},
		GroupBusDir:   busDir,
	}
	syncConfiguredGroupChats(ctx, cfg, db)

	tgChat := pickRecipientChat(ctx, db, platform.Telegram, cfg.TelegramUsers)
	if tgChat != "100000001" {
		t.Fatalf("Telegram recipient = %q, want private chat 100000001", tgChat)
	}

	dcBot := &fakeDiscordDMClient{dmChannels: map[string]bool{"1500000000000000001": true}}
	dcChat, err := pickDiscordRecipientChat(ctx, cfg, db, dcBot)
	if err != nil || dcChat != "1500000000000000001" {
		t.Fatalf("Discord recipient = %q (err=%v), want private DM 1500000000000000001", dcChat, err)
	}
	// Both guild channels are now permanently marked as is_group = 1 in bot.db.
	if !db.IsGroupChat(ctx, platform.Discord, "1500000000000000002") || !db.IsGroupChat(ctx, platform.Discord, "1588888888888888888") {
		t.Fatal("expected polluted Discord guild channels to be healed as group chats in bot.db")
	}
}

func TestFivePlatformNormalizationAndTargetRouting(t *testing.T) {
	cases := map[string]string{
		"tg":       platform.Telegram,
		"dc":       platform.Discord,
		"slack":    platform.Slack,
		"feishu":   platform.Feishu,
		"lark":     platform.Feishu,
		"fs":       platform.Feishu,
		"飞书":       platform.Feishu,
		"dingtalk": platform.DingTalk,
		"dt":       platform.DingTalk,
		"钉钉":       platform.DingTalk,
	}
	for raw, want := range cases {
		if got := normalizePlatform(raw); got != want {
			t.Fatalf("normalizePlatform(%q) = %q, want %q", raw, got, want)
		}
	}

	ctx := context.Background()
	cfg := config.Config{
		TelegramToken:        "tg-placeholder",
		DiscordToken:         "dc-placeholder",
		SlackBotToken:        "xoxb-placeholder",
		SlackAppToken:        "xapp-placeholder",
		FeishuAppID:          "cli-placeholder",
		FeishuAppSecret:      "fs-placeholder",
		DingTalkClientID:     "dt-id-placeholder",
		DingTalkClientSecret: "dt-sec-placeholder",
		TelegramUsers:        map[string]struct{}{"10001": {}},
		DiscordUsers:         map[string]struct{}{"20002": {}},
		SlackUsers:           map[string]struct{}{"U01SLACK": {}},
		FeishuUsers:          map[string]struct{}{"ou_feishu1": {}},
		DingTalkUsers:        map[string]struct{}{"staff_ding1": {}},
	}

	allPlats, err := targetPlatforms(ctx, cfg, nil, pushRequest{Text: "broadcast"})
	wantAll := []string{platform.Telegram, platform.Discord, platform.Slack, platform.Feishu, platform.DingTalk}
	if err != nil || !reflect.DeepEqual(allPlats, wantAll) {
		t.Fatalf("all platforms got %v, want %v (err=%v)", allPlats, wantAll, err)
	}

	// Auto-infer platform from --chat matching a configured Slack/Feishu/DingTalk user ID.
	for chatID, wantPlat := range map[string]string{
		"U01SLACK":    platform.Slack,
		"ou_feishu1":  platform.Feishu,
		"staff_ding1": platform.DingTalk,
	} {
		got, err := targetPlatforms(ctx, cfg, nil, pushRequest{ChatID: chatID, Text: "hi"})
		if err != nil || !reflect.DeepEqual(got, []string{wantPlat}) {
			t.Fatalf("--chat %s inferred %v err=%v, want [%s]", chatID, got, err, wantPlat)
		}
	}
}

func TestResolveTaskPushTargetsFromEnvAndFlag(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "data"), "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cfg := config.Config{
		TelegramToken: "tg-placeholder",
		DiscordToken:  "dc-placeholder",
		TelegramUsers: map[string]struct{}{"10001": {}},
		DiscordUsers:  map[string]struct{}{"20002": {}},
	}

	taskWithGoalsID, err := db.AddTask(ctx, store.Task{
		Platform: platform.Telegram,
		ChatID:   "10001",
		UserID:   "10001",
		Spec:     `{"kind":"daily","time":"03:00"}`,
		Prompt:   "巡检",
		Summary:  "每日巡检",
		NextRun:  time.Now().Add(time.Hour),
		TargetGoals: []store.TaskGoal{
			{Kind: "channel", Platform: platform.Telegram, ChatID: "-100778899", ThreadID: "42", Label: "工作群 / #fills"},
			{Kind: "channel", Platform: platform.Discord, ChatID: "987654321", Label: "TechGuild / #alerts"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	taskDefaultID, err := db.AddTask(ctx, store.Task{
		Platform: platform.Telegram,
		ChatID:   "10001",
		UserID:   "10001",
		Spec:     `{"kind":"daily","time":"04:00"}`,
		Prompt:   "默认私聊",
		Summary:  "默认私聊",
		NextRun:  time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Env var AGENT_BOT_TASK_ID resolves multi-select group/topic targets automatically.
	t.Setenv("AGENT_BOT_TASK_ID", "1")
	targets, usedTask, err := resolveTaskPushTargets(ctx, cfg, db, pushRequest{Text: "fills ok"})
	wantTargets := []pushTarget{
		{Platform: platform.Telegram, ChatID: "-100778899#topic:42"},
		{Platform: platform.Discord, ChatID: "987654321"},
	}
	if err != nil || !usedTask || !reflect.DeepEqual(targets, wantTargets) {
		t.Fatalf("env resolve got (%#v, %v, %v), want (%#v, true, nil)", targets, usedTask, err, wantTargets)
	}
	if taskWithGoalsID != 1 {
		t.Fatalf("unexpected taskWithGoalsID %d", taskWithGoalsID)
	}

	// 2. Explicit -p or --chat without --task does NOT get silently overridden by env var.
	targets, usedTask, err = resolveTaskPushTargets(ctx, cfg, db, pushRequest{Platform: platform.Discord, Text: "manual"})
	if err != nil || usedTask || len(targets) != 0 {
		t.Fatalf("explicit -p without --task should bypass task targets, got (%#v, %v, %v)", targets, usedTask, err)
	}
	targets, usedTask, err = resolveTaskPushTargets(ctx, cfg, db, pushRequest{ChatID: "10001", Text: "manual"})
	if err != nil || usedTask || len(targets) != 0 {
		t.Fatalf("explicit --chat without --task should bypass task targets, got (%#v, %v, %v)", targets, usedTask, err)
	}

	// 3. Explicit --task works even without env var, and -p filters among the task's targets.
	t.Setenv("AGENT_BOT_TASK_ID", "")
	targets, usedTask, err = resolveTaskPushTargets(ctx, cfg, db, pushRequest{TaskID: taskWithGoalsID, Platform: platform.Telegram, Text: "only tg"})
	wantTG := []pushTarget{{Platform: platform.Telegram, ChatID: "-100778899#topic:42"}}
	if err != nil || !usedTask || !reflect.DeepEqual(targets, wantTG) {
		t.Fatalf("explicit --task + -p tg got (%#v, %v, %v), want %#v", targets, usedTask, err, wantTG)
	}

	// 4. Task with no TargetGoals falls back to standard all-platform DM push (usedTask=false).
	targets, usedTask, err = resolveTaskPushTargets(ctx, cfg, db, pushRequest{TaskID: taskDefaultID, Text: "dm"})
	if err != nil || usedTask || len(targets) != 0 {
		t.Fatalf("default-goal task should fall back (usedTask=false), got (%#v, %v, %v)", targets, usedTask, err)
	}

	// 5. Explicit --task with nonexistent ID fails clearly.
	if _, _, err := resolveTaskPushTargets(ctx, cfg, db, pushRequest{TaskID: 999, Text: "missing"}); err == nil {
		t.Fatal("expected error for missing --task id")
	}
}
