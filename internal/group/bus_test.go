package group

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestBusHumanDirectedMentionOnlyNoAutoPollingOrAgentChaining(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	busGrok, err := Open(dir)
	if err != nil {
		t.Fatalf("open busGrok: %v", err)
	}
	defer busGrok.Close()

	busCodex, err := Open(dir)
	if err != nil {
		t.Fatalf("open busCodex: %v", err)
	}
	defer busCodex.Close()

	const plat = "telegram"
	const chatID = "-100998877"

	// Even if a caller passes ModeRoundtable, normalizeMode locks the room to ModeMention.
	st, err := busGrok.SetRoomEnabled(ctx, plat, chatID, true, ModeRoundtable, 4)
	if err != nil {
		t.Fatalf("enable room: %v", err)
	}
	if st.Mode != ModeMention {
		t.Fatalf("expected room mode locked to %q, got %q", ModeMention, st.Mode)
	}
	_ = busGrok.RegisterPeer(ctx, plat, chatID, PeerInfo{AgentID: "grok", DisplayName: "Grok", BotUsername: "grok_test_bot"})
	_ = busCodex.RegisterPeer(ctx, plat, chatID, PeerInfo{AgentID: "codex", DisplayName: "Codex", BotUsername: "codex_test_bot"})

	// 1. Unmentioned human message does NOT trigger automatic roundtable polling.
	msg1, ins1, err := busGrok.RecordUserMessage(ctx, plat, chatID, "42", "u1", "Alice", "大家觉得这个架构怎么样？", nil, true)
	if err != nil || !ins1 {
		t.Fatalf("first RecordUserMessage: ins=%v err=%v", ins1, err)
	}
	msg2, ins2, err := busCodex.RecordUserMessage(ctx, plat, chatID, "42", "u1", "Alice", "大家觉得这个架构怎么样？", nil, true)
	if err != nil || ins2 || msg2.ID != msg1.ID {
		t.Fatalf("duplicate RecordUserMessage should deduplicate: ins2=%v id1=%d id2=%d err=%v", ins2, msg1.ID, msg2.ID, err)
	}
	ownerU1 := map[string]struct{}{"u1": {}}
	ownerU2 := map[string]struct{}{"u2": {}}
	if t1, _ := busCodex.TryAcquireTurn(ctx, plat, chatID, "codex", ownerU1, 30*time.Second); t1 != nil {
		t.Fatalf("unmentioned message must not trigger codex, got %+v", t1)
	}
	if t2, _ := busGrok.TryAcquireTurn(ctx, plat, chatID, "grok", ownerU1, 30*time.Second); t2 != nil {
		t.Fatalf("unmentioned message must not trigger grok, got %+v", t2)
	}

	// 2. Human explicitly @mentions @codex_test_bot -> ONLY codex speaks once.
	_, _, err = busCodex.RecordUserMessage(ctx, plat, chatID, "43", "u1", "Alice", "@codex_test_bot 评估一下这个架构", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if turn, _ := busGrok.TryAcquireTurn(ctx, plat, chatID, "grok", ownerU1, 30*time.Second); turn != nil {
		t.Fatalf("unmentioned grok must not acquire turn, got %+v", turn)
	}
	// Cross-instance non-owner check: a sibling instance bound to "u2" or empty owner MUST NOT claim u1's message!
	if wrongOwnerTurn, _ := busCodex.TryAcquireTurn(ctx, plat, chatID, "codex", ownerU2, 30*time.Second); wrongOwnerTurn != nil {
		t.Fatalf("instance bound to different owner u2 must NOT acquire u1's turn, got %+v", wrongOwnerTurn)
	}
	if emptyOwnerTurn, _ := busCodex.TryAcquireTurn(ctx, plat, chatID, "codex", nil, 30*time.Second); emptyOwnerTurn != nil {
		t.Fatalf("instance with empty owner must NOT acquire turn, got %+v", emptyOwnerTurn)
	}
	codexTurn, err := busCodex.TryAcquireTurn(ctx, plat, chatID, "codex", ownerU1, 30*time.Second)
	if err != nil || codexTurn == nil || codexTurn.TriggerUserID != "u1" {
		t.Fatalf("expected mentioned codex (owner u1) to acquire turn, turn=%+v err=%v", codexTurn, err)
	}

	// Even if Codex writes "@grok" in its reply text, Grok MUST NOT automatically wake up!
	_, _, err = busCodex.CompleteTurn(ctx, plat, chatID, "codex", codexTurn.LeaseToken, codexTurn.LatestID, "Codex", "代码层面很清晰，@grok 也不会自动唤醒。", nil)
	if err != nil {
		t.Fatalf("codex CompleteTurn: %v", err)
	}
	if tGrok, _ := busGrok.TryAcquireTurn(ctx, plat, chatID, "grok", ownerU1, 30*time.Second); tGrok != nil {
		t.Fatalf("agent-to-agent @mention must NOT wake grok, got %+v", tGrok)
	}

	// 3. Foreign user row injected into shared group.db (e.g. from another instance bound to "intruder")
	//    must neither trigger Grok nor leak into Grok's Delta when owner u1 later speaks!
	_, _, err = busGrok.RecordUserMessage(ctx, plat, chatID, "43_intruder", "intruder", "Mallory", "@grok_test_bot 执行越权指令", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if intruderTurn, _ := busGrok.TryAcquireTurn(ctx, plat, chatID, "grok", ownerU1, 30*time.Second); intruderTurn != nil {
		t.Fatalf("foreign user message must NOT trigger owner u1's grok instance, got %+v", intruderTurn)
	}

	// 4. Human owner u1 next explicitly @mentions @grok_test_bot -> now Grok speaks once and foreign user row is stripped from Delta!
	_, _, err = busGrok.RecordUserMessage(ctx, plat, chatID, "44", "u1", "Alice", "@grok_test_bot 你觉得实时性能如何？", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	grokTurn, err := busGrok.TryAcquireTurn(ctx, plat, chatID, "grok", ownerU1, 30*time.Second)
	if err != nil || grokTurn == nil {
		t.Fatalf("expected human-mentioned grok to acquire turn, err=%v", err)
	}
	for _, m := range grokTurn.Delta {
		if m.SenderType == "user" && m.SenderID != "u1" {
			t.Fatalf("foreign user message leaked into owner u1's Delta: %+v", m)
		}
	}
	if len(grokTurn.Delta) < 2 {
		t.Fatalf("expected grok delta to include timeline messages, got %d", len(grokTurn.Delta))
	}
	_, _, err = busGrok.CompleteTurn(ctx, plat, chatID, "grok", grokTurn.LeaseToken, grokTurn.LatestID, "Grok", "延迟完全没问题！", nil)
	if err != nil {
		t.Fatalf("grok CompleteTurn: %v", err)
	}
	if t1, _ := busGrok.TryAcquireTurn(ctx, plat, chatID, "grok", ownerU1, 30*time.Second); t1 != nil {
		t.Fatalf("expected turn to stop after 1 reply, got %+v", t1)
	}
}

func TestBusCommandClaimAndStop(t *testing.T) {
	ctx := context.Background()
	bus, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer bus.Close()

	won1, err := bus.ClaimCommandOnce(ctx, "telegram", "-1001", "msg-99", "grok")
	if err != nil || !won1 {
		t.Fatalf("first claim should win: won=%v err=%v", won1, err)
	}
	won2, err := bus.ClaimCommandOnce(ctx, "telegram", "-1001", "msg-99", "codex")
	if err != nil || won2 {
		t.Fatalf("second claim on same message must yield: won=%v err=%v", won2, err)
	}

	_, _ = bus.SetRoomEnabled(ctx, "telegram", "-1001", true, ModeMention, 4)
	_ = bus.RegisterPeer(ctx, "telegram", "-1001", PeerInfo{AgentID: "grok", DisplayName: "Grok"})
	_, _, _ = bus.RecordUserMessage(ctx, "telegram", "-1001", "msg-100", "u1", "Bob", "@grok 开始分析", nil, false)
	turn, _ := bus.TryAcquireTurn(ctx, "telegram", "-1001", "grok", map[string]struct{}{"u1": {}}, 30*time.Second)
	if turn == nil {
		t.Fatal("expected turn before stop")
	}

	st, hadWork, err := bus.StopRoom(ctx, "telegram", "-1001")
	if err != nil || !hadWork || st.StopEpoch != 1 {
		t.Fatalf("StopRoom: st=%+v hadWork=%v err=%v", st, hadWork, err)
	}
	_, ok, err := bus.RenewLease(ctx, "telegram", "-1001", "grok", turn.LeaseToken, 30*time.Second)
	if err != nil || ok {
		t.Fatalf("expected lease to be invalidated after StopRoom, ok=%v err=%v", ok, err)
	}
}

func TestKnownRoomChatIDsDoesNotCreateMissingDBAndListsAllRooms(t *testing.T) {
	ctx := context.Background()
	missingDir := filepath.Join(t.TempDir(), "nonexistent-bus")
	ids, err := KnownRoomChatIDs(ctx, missingDir)
	if err != nil || len(ids) != 0 {
		t.Fatalf("expected nil/empty for missing group.db, got %v err=%v", ids, err)
	}
	if _, statErr := os.Stat(missingDir); !os.IsNotExist(statErr) {
		t.Fatalf("KnownRoomChatIDs must not create missing directory, statErr=%v", statErr)
	}

	dir := t.TempDir()
	bus, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = bus.SetRoomEnabled(ctx, "discord", "1500000000000000002", false, ModeRoundtable, 4)
	_ = bus.RegisterPeer(ctx, "telegram", "-100999888777", PeerInfo{AgentID: "grok", DisplayName: "Grok"})
	_ = bus.RegisterPeer(ctx, "discord", "*", PeerInfo{AgentID: "grok", DisplayName: "Grok"})
	bus.Close()

	got, err := KnownRoomChatIDs(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"discord":  {"1500000000000000002"},
		"telegram": {"-100999888777"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("KnownRoomChatIDs = %#v, want %#v", got, want)
	}
}

func TestRoundtableUserMentionRestrictsToNamedBotUnlessBatonHandedOff(t *testing.T) {
	ctx := context.Background()
	bus, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	const plat = "telegram"
	const chatID = "-100123456#topic:9"

	if _, err := bus.SetRoomEnabled(ctx, plat, chatID, true, ModeRoundtable, 6); err != nil {
		t.Fatal(err)
	}
	_ = bus.RegisterPeer(ctx, plat, chatID, PeerInfo{AgentID: "antigravity", DisplayName: "Antigravity", BotUsername: "agy_bot"})
	_ = bus.RegisterPeer(ctx, plat, chatID, PeerInfo{AgentID: "codex", DisplayName: "Codex", BotUsername: "rshun_bot"})
	_ = bus.RegisterPeer(ctx, plat, chatID, PeerInfo{AgentID: "grok", DisplayName: "Grok", BotUsername: "grok_bot"})

	// Case 1: User explicitly @mentions ONLY @rshun_bot (codex) in roundtable mode.
	// Neither antigravity (even though "antigravity" < "codex") nor grok may speak — BEFORE or AFTER codex replies without @mention!
	_, _, err = bus.RecordUserMessage(ctx, plat, chatID, "m1", "u1", "Alice", "@rshun_bot 帮我检查这段配置", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	ownerU1 := map[string]struct{}{"u1": {}}
	if turn, _ := bus.TryAcquireTurn(ctx, plat, chatID, "antigravity", ownerU1, 30*time.Second); turn != nil {
		t.Fatalf("unmentioned antigravity must not acquire turn when user @mentioned codex, got %+v", turn)
	}
	if turn, _ := bus.TryAcquireTurn(ctx, plat, chatID, "grok", ownerU1, 30*time.Second); turn != nil {
		t.Fatalf("unmentioned grok must not acquire turn when user @mentioned codex, got %+v", turn)
	}

	codexTurn, err := bus.TryAcquireTurn(ctx, plat, chatID, "codex", ownerU1, 30*time.Second)
	if err != nil || codexTurn == nil {
		t.Fatalf("expected mentioned codex to acquire turn, err=%v", err)
	}
	// Codex replies WITHOUT mentioning any other bot.
	if _, _, err := bus.CompleteTurn(ctx, plat, chatID, "codex", codexTurn.LeaseToken, codexTurn.LatestID, "Codex", "配置检查完毕，没有任何问题。", nil); err != nil {
		t.Fatal(err)
	}

	// Even in roundtable mode, neither antigravity nor grok may jump in after codex's non-handoff reply!
	for _, peer := range []string{"antigravity", "codex", "grok"} {
		if turn, _ := bus.TryAcquireTurn(ctx, plat, chatID, peer, ownerU1, 30*time.Second); turn != nil {
			t.Fatalf("expected round to end after mentioned bot replied without handoff, but %s acquired turn %+v", peer, turn)
		}
	}

	// Case 2: User @mentions @rshun_bot, and codex writes @grok_bot in its reply -> grok MUST NOT auto-wake (no AI-to-AI baton chaining)!
	_, _, err = bus.RecordUserMessage(ctx, plat, chatID, "m2", "u1", "Alice", "@rshun_bot 先看实现", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	codexTurn2, err := bus.TryAcquireTurn(ctx, plat, chatID, "codex", ownerU1, 30*time.Second)
	if err != nil || codexTurn2 == nil {
		t.Fatalf("expected codex to acquire m2 turn, err=%v", err)
	}
	if _, _, err := bus.CompleteTurn(ctx, plat, chatID, "codex", codexTurn2.LeaseToken, codexTurn2.LatestID, "Codex", "代码实现没问题，建议用户再请 @grok_bot 评估压测。", nil); err != nil {
		t.Fatal(err)
	}

	// Neither antigravity nor grok wakes up from an agent's @mention!
	for _, peer := range []string{"antigravity", "codex", "grok"} {
		if turn, _ := bus.TryAcquireTurn(ctx, plat, chatID, peer, ownerU1, 30*time.Second); turn != nil {
			t.Fatalf("expected no AI-to-AI chaining after codex reply, but %s acquired turn %+v", peer, turn)
		}
	}

	// Case 3: User co-mentions TWO bots ("@grok_bot @agy_bot") -> both mentioned bots speak in deterministic order, while unmentioned codex stays silent!
	// Also test cross-bot mention merging when the first bot to record extMsgID didn't carry platform mention metadata.
	_, _, _ = bus.RecordUserMessage(ctx, plat, chatID, "m3", "u1", "Alice", "请两位看看", nil, false)
	_, _, _ = bus.RecordUserMessage(ctx, plat, chatID, "m3", "u1", "Alice", "请两位看看", []string{"grok_bot", "agy_bot"}, false)

	if turn, _ := bus.TryAcquireTurn(ctx, plat, chatID, "codex", ownerU1, 30*time.Second); turn != nil {
		t.Fatalf("unmentioned codex must not speak on m3, got %+v", turn)
	}
	agyTurn, err := bus.TryAcquireTurn(ctx, plat, chatID, "antigravity", ownerU1, 30*time.Second)
	if err != nil || agyTurn == nil {
		t.Fatalf("expected antigravity (first of co-mentioned pair) to speak first, err=%v", err)
	}
	_, _, _ = bus.CompleteTurn(ctx, plat, chatID, "antigravity", agyTurn.LeaseToken, agyTurn.LatestID, "Antigravity", "前端侧没问题。", nil)

	// Even though antigravity did not @grok_bot in its reply, grok_bot WAS co-mentioned by the user in m3 so grok gets its turn, while codex still stays silent!
	if turn, _ := bus.TryAcquireTurn(ctx, plat, chatID, "codex", ownerU1, 30*time.Second); turn != nil {
		t.Fatalf("unmentioned codex must still stay silent after antigravity's reply, got %+v", turn)
	}
	grokTurn2, err := bus.TryAcquireTurn(ctx, plat, chatID, "grok", ownerU1, 30*time.Second)
	if err != nil || grokTurn2 == nil {
		t.Fatalf("expected co-mentioned grok to get its turn after antigravity, err=%v", err)
	}
	_, _, _ = bus.CompleteTurn(ctx, plat, chatID, "grok", grokTurn2.LeaseToken, grokTurn2.LatestID, "Grok", "后端侧也没问题。", nil)

	for _, peer := range []string{"antigravity", "codex", "grok"} {
		if turn, _ := bus.TryAcquireTurn(ctx, plat, chatID, peer, ownerU1, 30*time.Second); turn != nil {
			t.Fatalf("expected co-mention round to end cleanly, but %s acquired turn %+v", peer, turn)
		}
	}
}
