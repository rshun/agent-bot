package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestChatRoundTripAndUsage(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "data"), "gpt-5.4")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	chat, err := s.Chat(ctx, "telegram", "1")
	if err != nil {
		t.Fatal(err)
	}
	if chat.Model != "gpt-5.4" || chat.SessionID != "" || chat.LastUsage != nil {
		t.Fatalf("%#v", chat)
	}
	if err := s.SetSession(ctx, "telegram", "1", "sess"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetModel(ctx, "telegram", "1", "o3"); err != nil {
		t.Fatal(err)
	}
	inTok := int64(100)
	outTok := int64(50)
	rep := &UsageReport{
		At:     time.Date(2026, 10, 19, 10, 0, 0, 0, time.UTC),
		Status: "completed",
		Tokens: &UsageTokens{InputTokens: &inTok, OutputTokens: &outTok},
	}
	if err := s.SetLastUsage(ctx, "telegram", "1", rep); err != nil {
		t.Fatal(err)
	}
	chat, err = s.Chat(ctx, "telegram", "1")
	if err != nil {
		t.Fatal(err)
	}
	if chat.SessionID != "sess" || chat.Model != "o3" || chat.LastUsage == nil || *chat.LastUsage.Tokens.InputTokens != 100 {
		t.Fatalf("%#v", chat)
	}
	if err := s.ClearSession(ctx, "telegram", "1"); err != nil {
		t.Fatal(err)
	}
	chat, err = s.Chat(ctx, "telegram", "1")
	if err != nil {
		t.Fatal(err)
	}
	if chat.SessionID != "" || chat.Model != "o3" || chat.LastUsage != nil {
		t.Fatalf("%#v", chat)
	}
}

func TestMigrateAddsSandboxAndUsageToExistingChats(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	old, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`
		CREATE TABLE chats (
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			session_id TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (platform, chat_id)
		);
		INSERT INTO chats VALUES ('telegram', '1', 'old-session', 'o3', '2026-01-01T00:00:00Z');
	`)
	old.Close()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		s, err := Open(dir, "gpt-5.4")
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		chat, err := s.Chat(context.Background(), "telegram", "1")
		s.Close()
		if err != nil {
			t.Fatal(err)
		}
		if chat.SessionID != "old-session" || chat.Model != "o3" || chat.Sandbox != "" || chat.LastUsage != nil {
			t.Fatalf("open %d: %#v", i, chat)
		}
	}
}

func TestStartSessionKeepsSandboxUntilReset(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.StartSession(ctx, "telegram", "1", "s1", "AgentBot"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSession(ctx, "telegram", "1", "s2"); err != nil {
		t.Fatal(err)
	}
	chat, err := s.Chat(ctx, "telegram", "1")
	if err != nil {
		t.Fatal(err)
	}
	if chat.SessionID != "s2" || chat.Sandbox != "AgentBot" {
		t.Fatalf("%#v", chat)
	}
	if err := s.ClearSession(ctx, "telegram", "1"); err != nil {
		t.Fatal(err)
	}
	if chat, _ = s.Chat(ctx, "telegram", "1"); chat.Sandbox != "" || chat.SessionID != "" {
		t.Fatalf("%#v", chat)
	}
}

func TestDirsRoundTrip(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.PutDir(ctx, "/b", "ro"); err != nil {
		t.Fatal(err)
	}
	if err := s.PutDir(ctx, "/a", "ro"); err != nil {
		t.Fatal(err)
	}
	if err := s.PutDir(ctx, "/a", "rw"); err != nil {
		t.Fatal(err)
	}
	dirs, err := s.Dirs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []Dir{{Path: "/a", Mode: "rw"}, {Path: "/b", Mode: "ro"}}
	if !reflect.DeepEqual(dirs, want) {
		t.Fatalf("%#v", dirs)
	}
	if ok, err := s.DeleteDir(ctx, "/missing"); err != nil || ok {
		t.Fatalf("delete missing: %v %v", ok, err)
	}
	if ok, err := s.DeleteDir(ctx, "/a"); err != nil || !ok {
		t.Fatalf("delete /a: %v %v", ok, err)
	}
}

func TestTasksScopedAndDue(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	add := func(chat string, next time.Time) int64 {
		t.Helper()
		id, err := s.AddTask(ctx, Task{Platform: "telegram", ChatID: chat, UserID: "1", Spec: `{"kind":"daily"}`, Prompt: "p", Summary: "s", NextRun: next})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a1 := add("A", now.Add(-time.Minute))
	add("A", now.Add(time.Hour))
	b1 := add("B", now)
	tasks, err := s.Tasks(ctx, "telegram", "A")
	if err != nil || len(tasks) != 2 || tasks[0].ID != a1 || !tasks[0].NextRun.Equal(now.Add(-time.Minute)) {
		t.Fatalf("%#v %v", tasks, err)
	}
	if ok, err := s.DeleteTask(ctx, "telegram", "A", b1); err != nil || ok {
		t.Fatalf("deleted another chat's task: %v %v", ok, err)
	}
	due, err := s.DueTasks(ctx, now)
	if err != nil || len(due) != 2 || due[0].ID != a1 || due[1].ID != b1 {
		t.Fatalf("%#v %v", due, err)
	}
	if err := s.SetNextRun(ctx, a1, now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	due, _ = s.DueTasks(ctx, now)
	if len(due) != 1 || due[0].ID != b1 {
		t.Fatalf("%#v", due)
	}
}

func TestMemoriesSurviveClearSessionAndStayScoped(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.SetSession(ctx, "telegram", "1", "sess-1"); err != nil {
		t.Fatal(err)
	}
	id1, added, err := s.AddMemory(ctx, "telegram", "1", "每次应答前面都要加上xxx")
	if err != nil || !added || id1 != 1 {
		t.Fatalf("add 1: id=%d added=%v err=%v", id1, added, err)
	}
	dupID, dupAdded, err := s.AddMemory(ctx, "telegram", "1", "每次应答前面都要加上xxx")
	if err != nil || dupAdded || dupID != id1 {
		t.Fatalf("dup: id=%d added=%v err=%v", dupID, dupAdded, err)
	}
	if _, _, err := s.AddMemory(ctx, "discord", "1", "discord专属"); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearSession(ctx, "telegram", "1"); err != nil {
		t.Fatal(err)
	}
	list, err := s.Memories(ctx, "telegram", "1")
	if err != nil || len(list) != 1 || list[0].Content != "每次应答前面都要加上xxx" {
		t.Fatalf("after ClearSession: %#v %v", list, err)
	}
	if _, ok, err := s.DeleteMemory(ctx, "discord", "1", id1); err != nil || ok {
		t.Fatalf("cross-chat delete: %v %v", ok, err)
	}
	content, ok, err := s.DeleteMemory(ctx, "telegram", "1", id1)
	if err != nil || !ok || content != "每次应答前面都要加上xxx" {
		t.Fatalf("delete: %q %v %v", content, ok, err)
	}
	if _, _, err := s.AddMemory(ctx, "telegram", "1", "a"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddMemory(ctx, "telegram", "1", "b"); err != nil {
		t.Fatal(err)
	}
	n, err := s.ClearMemories(ctx, "telegram", "1")
	if err != nil || n != 2 {
		t.Fatalf("clear: %d %v", n, err)
	}
	if rem, _ := s.Memories(ctx, "discord", "1"); len(rem) != 1 {
		t.Fatalf("discord memory touched: %#v", rem)
	}
}

func TestSavedSessionsRoundTripAndSwitch(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	id1, err := s.SaveSessionHistory(ctx, "telegram", "1", "sess-a", "排查MCP问题", "gpt-5.4", "AgentBot", false)
	if err != nil || id1 == 0 {
		t.Fatalf("save 1: %d %v", id1, err)
	}
	id1Again, err := s.SaveSessionHistory(ctx, "telegram", "1", "sess-a", "后续提问", "gpt-5.4", "AgentBot", false)
	if err != nil || id1Again != id1 {
		t.Fatalf("save 1 again: %d %v", id1Again, err)
	}
	id2, err := s.SaveSessionHistory(ctx, "telegram", "1", "sess-b", "量化报表检查", "o3", "", false)
	if err != nil || id2 == 0 {
		t.Fatalf("save 2: %d %v", id2, err)
	}
	list, err := s.Sessions(ctx, "telegram", "1")
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %#v %v", list, err)
	}
	got1, ok, err := s.SessionByID(ctx, "telegram", "1", id1)
	if err != nil || !ok || got1.Title != "排查MCP问题" {
		t.Fatalf("by id: %#v %v %v", got1, ok, err)
	}
	if err := s.ActivateSession(ctx, "telegram", "1", got1); err != nil {
		t.Fatal(err)
	}
	chat, err := s.Chat(ctx, "telegram", "1")
	if err != nil || chat.SessionID != "sess-a" || chat.Sandbox != "AgentBot" {
		t.Fatalf("activated chat: %#v %v", chat, err)
	}
	known, err := s.KnownChats(ctx, "telegram")
	if err != nil || len(known) != 1 || known[0] != "1" {
		t.Fatalf("known chats: %#v %v", known, err)
	}
	delSess, ok, err := s.DeleteSavedSession(ctx, "telegram", "1", id2)
	if err != nil || !ok || delSess != "sess-b" {
		t.Fatalf("delete saved: %q %v %v", delSess, ok, err)
	}
}

func TestGlobalMemoriesAndDeleteTaskByID(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	id1, added, err := s.AddGlobalMemory(ctx, "telegram", "1", "跨平台共享记忆")
	if err != nil || !added || id1 != 1 {
		t.Fatalf("AddGlobalMemory: id=%d added=%v err=%v", id1, added, err)
	}
	dupID, dupAdded, err := s.AddGlobalMemory(ctx, "discord", "99", "跨平台共享记忆")
	if err != nil || dupAdded || dupID != id1 {
		t.Fatalf("dup global memory: id=%d added=%v err=%v", dupID, dupAdded, err)
	}
	all, err := s.AllMemories(ctx)
	if err != nil || len(all) != 1 || all[0].Content != "跨平台共享记忆" {
		t.Fatalf("AllMemories: %#v %v", all, err)
	}
	if content, ok, err := s.DeleteMemoryByID(ctx, id1); err != nil || !ok || content != "跨平台共享记忆" {
		t.Fatalf("DeleteMemoryByID: %q %v %v", content, ok, err)
	}

	tid, err := s.AddTask(ctx, Task{
		Platform: "telegram", ChatID: "1", UserID: "1", Spec: `{"kind":"daily"}`, Prompt: "p", Summary: "s", NextRun: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	gotTask, ok, err := s.TaskByID(ctx, tid)
	if err != nil || !ok || gotTask.TargetPlatform != "" {
		t.Fatalf("default TargetPlatform: %#v ok=%v err=%v", gotTask, ok, err)
	}
	if ok, err := s.SetTaskTargetPlatform(ctx, tid, "discord"); err != nil || !ok {
		t.Fatalf("SetTaskTargetPlatform: ok=%v err=%v", ok, err)
	}
	gotTask, ok, err = s.TaskByID(ctx, tid)
	if err != nil || !ok || gotTask.TargetPlatform != "discord" {
		t.Fatalf("updated TargetPlatform: %#v ok=%v err=%v", gotTask, ok, err)
	}
	if ok, err := s.DeleteTaskByID(ctx, tid); err != nil || !ok {
		t.Fatalf("DeleteTaskByID: %v %v", ok, err)
	}
}

func TestBackupBeforeUpgrade(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	if err := s.PutSetting(ctx, "sample_key", "sample_val"); err != nil {
		t.Fatal(err)
	}
	bakPath, err := s.BackupBeforeUpgrade(ctx, "v2.1.1")
	if err != nil {
		t.Fatalf("BackupBeforeUpgrade failed: %v", err)
	}
	info, err := os.Stat(bakPath)
	if err != nil || info.Size() == 0 {
		t.Fatalf("backup file invalid: info=%v err=%v", info, err)
	}
	// Second call for the same version reuses the existing snapshot idempotently.
	bakPath2, err := s.BackupBeforeUpgrade(ctx, "v2.1.1")
	if err != nil || bakPath2 != bakPath {
		t.Fatalf("expected idempotent backup path %q, got %q (err=%v)", bakPath, bakPath2, err)
	}
}

func TestDeleteSettingAndOnlineBackup(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	if err := s.PutSetting(ctx, "pending_upgrade_notice", `{"to_version":"v0.9.2"}`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddGlobalMemory(ctx, "telegram", "1", "备份验证记忆"); err != nil {
		t.Fatal(err)
	}

	backupDir := filepath.Join(t.TempDir(), "backups")
	bakPath, err := s.Backup(ctx, backupDir, "v0.9.1")
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if !strings.Contains(filepath.Base(bakPath), "v0.9.1") {
		t.Fatalf("unexpected backup name: %q", bakPath)
	}

	if err := s.DeleteSetting(ctx, "pending_upgrade_notice"); err != nil {
		t.Fatalf("DeleteSetting: %v", err)
	}
	if _, ok, err := s.Setting(ctx, "pending_upgrade_notice"); err != nil || ok {
		t.Fatalf("expected setting deleted, ok=%v err=%v", ok, err)
	}
}

func TestSetDefaultModelUpdatesNewChatsOnly(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	if err := s.SetModel(ctx, "telegram", "existing", "gpt-5.3-codex"); err != nil {
		t.Fatal(err)
	}
	s.SetDefaultModel("gpt-6.2")
	if got := s.DefaultModel(); got != "gpt-6.2" {
		t.Fatalf("DefaultModel() = %q, want gpt-6.2", got)
	}
	fresh, err := s.Chat(ctx, "telegram", "brand-new")
	if err != nil || fresh.Model != "gpt-6.2" {
		t.Fatalf("fresh chat = %#v, err=%v", fresh, err)
	}
	existing, err := s.Chat(ctx, "telegram", "existing")
	if err != nil || existing.Model != "gpt-5.3-codex" {
		t.Fatalf("existing chat overwritten: %#v, err=%v", existing, err)
	}
}

func TestKnownChatsExcludesGroupsAndBackfillsLegacyDB(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-fix bot.db polluted by both Telegram supergroup and Discord guild channel rows.
	legacy, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`
		CREATE TABLE chats (
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			session_id TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL,
			sandbox TEXT NOT NULL DEFAULT '',
			last_usage TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL,
			PRIMARY KEY (platform, chat_id)
		);
		CREATE TABLE settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);
		INSERT INTO chats VALUES ('telegram', '100000001', 's-tg-dm', 'grok-4.7', '', '', '2026-12-05T11:34:37Z');
		INSERT INTO chats VALUES ('telegram', '-100999888777', 's-tg-grp', 'grok-4.7', '', '', '2026-12-08T02:00:44Z');
		INSERT INTO chats VALUES ('discord', '1500000000000000001', 's-dc-dm', 'grok-4.7', '', '', '2026-11-30T00:46:10Z');
		INSERT INTO chats VALUES ('discord', '1500000000000000002', 's-dc-grp1', 'grok-4.7', '', '', '2026-12-05T09:20:26Z');
		INSERT INTO chats VALUES ('discord', '1599999999999999999', 's-dc-grp2', 'grok-4.7', '', '', '2026-12-06T09:20:26Z');
		INSERT INTO settings VALUES ('group_enabled:discord:1599999999999999999', 'on');
	`)
	legacy.Close()
	if err != nil {
		t.Fatal(err)
	}

	s, err := Open(dir, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Telegram negative group ID and settings-recorded Discord group ID are backfilled immediately on Open.
	tgKnown, err := s.KnownChats(ctx, "telegram")
	if err != nil || !reflect.DeepEqual(tgKnown, []string{"100000001"}) {
		t.Fatalf("telegram KnownChats = %#v, err=%v; want [100000001]", tgKnown, err)
	}
	if !s.IsGroupChat(ctx, "telegram", "-100999888777") || !s.IsGroupChat(ctx, "discord", "1599999999999999999") {
		t.Fatal("expected legacy group chats to be flagged as group chats")
	}

	// Registering Discord group rooms from GroupBus / AllowedGroups backfills existing positive Snowflake rows too.
	if err := s.RegisterGroupChats(ctx, "discord", "1500000000000000002"); err != nil {
		t.Fatal(err)
	}
	// Subsequent group activity (SetSession / SetModel / ClearSession) keeps is_group = 1 even with newer updated_at.
	if err := s.SetSession(ctx, "discord", "1500000000000000002", "s-dc-grp1-new"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetModel(ctx, "telegram", "-100999888777", "grok-4.7-build-fast"); err != nil {
		t.Fatal(err)
	}
	dcKnown, err := s.KnownChats(ctx, "discord")
	if err != nil || !reflect.DeepEqual(dcKnown, []string{"1500000000000000001"}) {
		t.Fatalf("discord KnownChats = %#v, err=%v; want [1500000000000000001]", dcKnown, err)
	}
	// Group chat session and model remain intact for multi-agent group conversations.
	grpChat, err := s.Chat(ctx, "discord", "1500000000000000002")
	if err != nil || !grpChat.IsGroup || grpChat.SessionID != "s-dc-grp1-new" {
		t.Fatalf("expected group chat state preserved with IsGroup=true, got %#v err=%v", grpChat, err)
	}
}

func TestClaimTaskRunAtomicOnceAndRecurring(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	t0 := time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)

	recID, err := s.AddTask(ctx, Task{
		Platform: "telegram", ChatID: "1", UserID: "1",
		Spec: `{"kind":"interval","every_minutes":60}`, Prompt: "p", Summary: "s", NextRun: t0,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed1, err := s.ClaimTaskRun(ctx, recID, t0, t1, true)
	if err != nil || !claimed1 {
		t.Fatalf("first recurring claim got claimed=%v, err=%v", claimed1, err)
	}
	claimed2, err := s.ClaimTaskRun(ctx, recID, t0, t1, true)
	if err != nil || claimed2 {
		t.Fatalf("duplicate recurring claim with stale next_run must fail, got claimed=%v, err=%v", claimed2, err)
	}
	if err := s.SetTaskPaused(ctx, recID, true, t1); err != nil {
		t.Fatal(err)
	}
	claimedPaused, err := s.ClaimTaskRun(ctx, recID, t1, t1.Add(time.Hour), true)
	if err != nil || claimedPaused {
		t.Fatalf("paused task must not be claimable, got claimed=%v, err=%v", claimedPaused, err)
	}

	onceID, err := s.AddTask(ctx, Task{
		Platform: "telegram", ChatID: "1", UserID: "1",
		Spec: `{"kind":"once","at":"2026-10-19 09:00"}`, Prompt: "once", Summary: "once", NextRun: t0,
	})
	if err != nil {
		t.Fatal(err)
	}
	onceClaim1, err := s.ClaimTaskRun(ctx, onceID, t0, time.Time{}, false)
	if err != nil || !onceClaim1 {
		t.Fatalf("first one-shot claim got claimed=%v, err=%v", onceClaim1, err)
	}
	onceClaim2, err := s.ClaimTaskRun(ctx, onceID, t0, time.Time{}, false)
	if err != nil || onceClaim2 {
		t.Fatalf("second one-shot claim on deleted row must return false, got claimed=%v, err=%v", onceClaim2, err)
	}
}

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "data"), "gpt-5.4")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestUsageLedgerRollingWindows(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 12, 18, 0, 0, 0, loc)

	i64 := func(v int64) *int64 { return &v }
	record := func(at time.Time, status string, inTok, outTok, cacheTok int64) {
		t.Helper()
		if err := s.SetLastUsage(ctx, "telegram", "1", &UsageReport{
			At:     at,
			Status: status,
			Tokens: &UsageTokens{
				InputTokens:       i64(inTok),
				OutputTokens:      i64(outTok),
				CachedInputTokens: i64(cacheTok),
			},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Older than 30 days (40d ago) -> excluded from 30d/7d/today
	record(now.Add(-40*24*time.Hour), "completed", 999, 999, 0)
	// 2. 15 days ago -> included only in Last30Days
	record(now.Add(-15*24*time.Hour), "completed", 1000, 200, 100)
	// 3. 3 days ago -> included in Last7Days and Last30Days
	record(now.Add(-3*24*time.Hour), "completed", 500, 150, 50)
	// 4. Today (2 hours ago) -> included in Today, Last7Days, and Last30Days
	record(now.Add(-2*time.Hour), "completed", 300, 80, 20)
	// 5. Failed turn -> ignored by usage ledger
	record(now.Add(-1*time.Hour), "failed", 777, 777, 0)

	sum, err := s.SummarizeUsageLedger(ctx, now, loc)
	if err != nil {
		t.Fatalf("SummarizeUsageLedger: %v", err)
	}
	if sum.Today.Turns != 1 || sum.Today.InputTokens != 300 || sum.Today.OutputTokens != 80 {
		t.Fatalf("unexpected Today summary: %+v", sum.Today)
	}
	if sum.Last7Days.Turns != 2 || sum.Last7Days.InputTokens != 800 || sum.Last7Days.OutputTokens != 230 {
		t.Fatalf("unexpected Last7Days summary: %+v", sum.Last7Days)
	}
	if sum.Last30Days.Turns != 3 || sum.Last30Days.InputTokens != 1800 || sum.Last30Days.OutputTokens != 430 || sum.Last30Days.CachedInputTokens != 170 {
		t.Fatalf("unexpected Last30Days summary: %+v", sum.Last30Days)
	}
}

func TestTaskGoalsDefaultGoalsAndKnownChannels(t *testing.T) {
	s, err := Open(t.TempDir(), "gpt-5.4")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	// Normalization deduplicates and cleans entries.
	goals := NormalizeTaskGoals([]TaskGoal{
		{Kind: "dm", Platform: " TELEGRAM "},
		{Kind: "dm", Platform: "telegram"},
		{Kind: "channel", Platform: "Discord", ChatID: " 123 ", Label: " dev "},
		{Kind: "channel", Platform: "discord", ChatID: ""},
	})
	if len(goals) != 2 || goals[0].Platform != "telegram" || goals[1].ChatID != "123" {
		t.Fatalf("unexpected normalized goals: %#v", goals)
	}

	if err := s.SetDefaultTaskGoals(ctx, goals); err != nil {
		t.Fatalf("SetDefaultTaskGoals: %v", err)
	}
	loadedDefaults, err := s.DefaultTaskGoals(ctx)
	if err != nil || len(loadedDefaults) != 2 {
		t.Fatalf("DefaultTaskGoals got (%#v, %v)", loadedDefaults, err)
	}

	taskID, err := s.AddTask(ctx, Task{
		Platform: "telegram",
		ChatID:   "1",
		UserID:   "1",
		Spec:     `{"kind":"daily","time":"09:00"}`,
		Prompt:   "test",
		Summary:  "test",
		NextRun:  time.Now().Add(time.Hour).UTC(),
	})
	if err != nil {
		t.Fatalf("AddTask: %v", err)
	}

	// Set multi-select goals: legacy columns must clear, TargetGoals holds all entries.
	if ok, err := s.SetTaskGoals(ctx, taskID, goals); err != nil || !ok {
		t.Fatalf("SetTaskGoals(multi): ok=%v err=%v", ok, err)
	}
	got, ok, err := s.TaskByID(ctx, taskID)
	if err != nil || !ok {
		t.Fatalf("TaskByID: ok=%v err=%v", ok, err)
	}
	if len(got.TargetGoals) != 2 || got.TargetPlatform != "" || got.TargetChatID != "" {
		t.Fatalf("expected multi goals without legacy single-target columns, got %#v", got)
	}

	// Legacy SetTaskTargetPlatform must overwrite TargetGoals so stale multi-goals do not linger.
	if ok, err := s.SetTaskTargetPlatform(ctx, taskID, "feishu"); err != nil || !ok {
		t.Fatalf("SetTaskTargetPlatform: ok=%v err=%v", ok, err)
	}
	got, _, _ = s.TaskByID(ctx, taskID)
	if len(got.TargetGoals) != 1 || got.TargetGoals[0].Kind != "dm" || got.TargetGoals[0].Platform != "feishu" {
		t.Fatalf("expected SetTaskTargetPlatform to sync TargetGoals, got %#v", got.TargetGoals)
	}

	// Clearing default goals removes setting cleanly.
	if err := s.SetDefaultTaskGoals(ctx, nil); err != nil {
		t.Fatalf("SetDefaultTaskGoals(nil): %v", err)
	}
	loadedDefaults, err = s.DefaultTaskGoals(ctx)
	if err != nil || len(loadedDefaults) != 0 {
		t.Fatalf("expected empty defaults after clear, got (%#v, %v)", loadedDefaults, err)
	}

	// KnownChannels upsert preserves existing non-empty titles when later updates have empty titles.
	if err := s.PutKnownChannel(ctx, KnownChannel{
		Platform:  "telegram",
		ChatID:    "-1001",
		ThreadID:  "42",
		ChatTitle: "工作群",
		TopicName: "技术",
	}); err != nil {
		t.Fatalf("PutKnownChannel #1: %v", err)
	}
	if err := s.PutKnownChannel(ctx, KnownChannel{
		Platform: "telegram",
		ChatID:   "-1001",
		ThreadID: "42",
	}); err != nil {
		t.Fatalf("PutKnownChannel #2: %v", err)
	}
	chs, err := s.KnownChannels(ctx, "telegram")
	if err != nil || len(chs) != 1 {
		t.Fatalf("KnownChannels got (%#v, %v)", chs, err)
	}
	if chs[0].ChatTitle != "工作群" || chs[0].TopicName != "技术" {
		t.Fatalf("expected preserved ChatTitle/TopicName, got %#v", chs[0])
	}
}

func TestTaskModeAndRecordUsageLedger(t *testing.T) {
	ctx := context.Background()
	s, err := Open(t.TempDir(), "gpt-5.4")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if err := s.SetSession(ctx, "telegram", "chat-1", "main-sess"); err != nil {
		t.Fatalf("SetSession: %v", err)
	}

	aiID, err := s.AddTask(ctx, Task{
		Platform: "telegram",
		ChatID:   "chat-1",
		UserID:   "1",
		Spec:     `{"kind":"cron","cron":"0 7 * * *"}`,
		Prompt:   "hi",
		Summary:  "Cron (0 7 * * *)：hi",
		NextRun:  time.Now().Add(time.Hour).UTC(),
		Mode:     "AI",
	})
	if err != nil {
		t.Fatalf("AddTask(ai): %v", err)
	}
	got, ok, err := s.TaskByID(ctx, aiID)
	if err != nil || !ok {
		t.Fatalf("TaskByID: ok=%v err=%v", ok, err)
	}
	if got.Mode != TaskModeAI {
		t.Fatalf("expected normalized Mode=%q, got %q", TaskModeAI, got.Mode)
	}

	// Binding a script must clear AI mode so the task is not ambiguously both script and AI.
	if ok, err := s.SetTaskScript(ctx, aiID, "/tmp/job.py"); err != nil || !ok {
		t.Fatalf("SetTaskScript: ok=%v err=%v", ok, err)
	}
	got, _, _ = s.TaskByID(ctx, aiID)
	if got.Mode != TaskModeRemind || got.Script != "/tmp/job.py" {
		t.Fatalf("expected SetTaskScript to clear Mode, got %#v", got)
	}

	// Switching back to AI mode clears Script and updates prompt.
	if ok, err := s.SetTaskMode(ctx, aiID, TaskModeAI, "ping"); err != nil || !ok {
		t.Fatalf("SetTaskMode(ai): ok=%v err=%v", ok, err)
	}
	got, _, _ = s.TaskByID(ctx, aiID)
	if got.Mode != TaskModeAI || got.Script != "" || got.Prompt != "ping" {
		t.Fatalf("unexpected task after SetTaskMode(ai): %#v", got)
	}

	if ok, err := s.SetTaskMode(ctx, aiID, TaskModeRemind, ""); err != nil || !ok {
		t.Fatalf("SetTaskMode(remind): ok=%v err=%v", ok, err)
	}
	got, _, _ = s.TaskByID(ctx, aiID)
	if got.Mode != TaskModeRemind {
		t.Fatalf("expected Mode cleared, got %#v", got)
	}

	// RecordUsageLedger writes ledger entries without mutating chats.session_id or last_usage.
	inTok, outTok := int64(12), int64(4)
	now := time.Now().UTC()
	if err := s.RecordUsageLedger(ctx, "telegram", "chat-1", "gpt-5.4", &UsageTokens{
		InputTokens:  &inTok,
		OutputTokens: &outTok,
	}, now); err != nil {
		t.Fatalf("RecordUsageLedger: %v", err)
	}
	chat, err := s.Chat(ctx, "telegram", "chat-1")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if chat.SessionID != "main-sess" || chat.LastUsage != nil {
		t.Fatalf("RecordUsageLedger mutated chat state: %#v", chat)
	}
	ledger, err := s.SummarizeUsageLedger(ctx, now, time.UTC)
	if err != nil {
		t.Fatalf("SummarizeUsageLedger: %v", err)
	}
	if ledger.Today.Turns != 1 || ledger.Today.InputTokens != 12 || ledger.Today.OutputTokens != 4 {
		t.Fatalf("unexpected ledger summary: %+v", ledger)
	}
}
