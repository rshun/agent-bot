package group

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestBusRoundtableAndMentionRelay(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// Open two separate Bus handles against the same directory to simulate two OS processes!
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

	if _, err := busGrok.SetRoomEnabled(ctx, plat, chatID, true, ModeRoundtable, 4); err != nil {
		t.Fatalf("enable room: %v", err)
	}
	_ = busGrok.RegisterPeer(ctx, plat, chatID, PeerInfo{AgentID: "grok", DisplayName: "Grok", BotUsername: "grok_test_bot"})
	_ = busCodex.RegisterPeer(ctx, plat, chatID, PeerInfo{AgentID: "codex", DisplayName: "Codex", BotUsername: "codex_test_bot"})

	// Both bots receive the same Telegram message ID "42" from the human user; only one timeline entry is created.
	msg1, ins1, err := busGrok.RecordUserMessage(ctx, plat, chatID, "42", "u1", "Alice", "大家觉得这个架构怎么样？", nil, false)
	if err != nil || !ins1 {
		t.Fatalf("first RecordUserMessage: ins=%v err=%v", ins1, err)
	}
	msg2, ins2, err := busCodex.RecordUserMessage(ctx, plat, chatID, "42", "u1", "Alice", "大家觉得这个架构怎么样？", nil, false)
	if err != nil || ins2 || msg2.ID != msg1.ID {
		t.Fatalf("duplicate RecordUserMessage should deduplicate: ins2=%v id1=%d id2=%d err=%v", ins2, msg1.ID, msg2.ID, err)
	}

	// Deterministic order: "codex" < "grok", so codex goes first while grok waits.
	if turn, err := busGrok.TryAcquireTurn(ctx, plat, chatID, "grok", 30*time.Second); err != nil || turn != nil {
		t.Fatalf("expected grok to wait for codex first, got turn=%+v err=%v", turn, err)
	}
	codexTurn, err := busCodex.TryAcquireTurn(ctx, plat, chatID, "codex", 30*time.Second)
	if err != nil || codexTurn == nil {
		t.Fatalf("expected codex to acquire first turn, err=%v", err)
	}
	if len(codexTurn.Delta) != 1 || codexTurn.Delta[0].Content != "大家觉得这个架构怎么样？" {
		t.Fatalf("unexpected codex delta: %+v", codexTurn.Delta)
	}

	// While codex holds the lease, grok still cannot acquire.
	if turn, _ := busGrok.TryAcquireTurn(ctx, plat, chatID, "grok", 30*time.Second); turn != nil {
		t.Fatal("grok should not acquire while codex holds active lease")
	}

	// Codex replies and explicitly @mentions grok.
	_, _, err = busCodex.CompleteTurn(ctx, plat, chatID, "codex", codexTurn.LeaseToken, codexTurn.LatestID, "Codex", "代码层面很清晰，@grok 你觉得实时性能如何？", nil)
	if err != nil {
		t.Fatalf("codex CompleteTurn: %v", err)
	}

	// Now grok acquires the turn and sees BOTH the human's question and Codex's comment!
	grokTurn, err := busGrok.TryAcquireTurn(ctx, plat, chatID, "grok", 30*time.Second)
	if err != nil || grokTurn == nil {
		t.Fatalf("expected grok to acquire turn after codex, err=%v", err)
	}
	if len(grokTurn.Delta) != 2 {
		t.Fatalf("expected grok to receive 2 delta messages (Alice + Codex), got %d", len(grokTurn.Delta))
	}

	// Grok replies and @mentions codex back for a follow-up!
	_, _, err = busGrok.CompleteTurn(ctx, plat, chatID, "grok", grokTurn.LeaseToken, grokTurn.LatestID, "Grok", "延迟完全没问题！@codex_test_bot 要不要补一个索引建议？", nil)
	if err != nil {
		t.Fatalf("grok CompleteTurn: %v", err)
	}

	// Because grok explicitly @mentioned codex_test_bot and turn_count (2) < max_turns (4), codex gets woken up again!
	codexTurn2, err := busCodex.TryAcquireTurn(ctx, plat, chatID, "codex", 30*time.Second)
	if err != nil || codexTurn2 == nil {
		t.Fatalf("expected codex to be woken by @mention from grok, err=%v", err)
	}
	if len(codexTurn2.Delta) != 1 || codexTurn2.Delta[0].SenderID != "grok" {
		t.Fatalf("expected codex delta to contain only Grok's new message, got %+v", codexTurn2.Delta)
	}

	// Codex replies without mentioning anyone; round should now settle naturally!
	_, _, err = busCodex.CompleteTurn(ctx, plat, chatID, "codex", codexTurn2.LeaseToken, codexTurn2.LatestID, "Codex", "同意，联合索引已经加上了。", nil)
	if err != nil {
		t.Fatalf("codex second CompleteTurn: %v", err)
	}

	// Neither bot speaks again because both already spoke in this round and nobody was @mentioned!
	if t1, _ := busGrok.TryAcquireTurn(ctx, plat, chatID, "grok", 30*time.Second); t1 != nil {
		t.Fatalf("expected roundtable to stop naturally for grok, got %+v", t1)
	}
	if t2, _ := busCodex.TryAcquireTurn(ctx, plat, chatID, "codex", 30*time.Second); t2 != nil {
		t.Fatalf("expected roundtable to stop naturally for codex, got %+v", t2)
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

	_, _ = bus.SetRoomEnabled(ctx, "telegram", "-1001", true, ModeRoundtable, 4)
	_, _, _ = bus.RecordUserMessage(ctx, "telegram", "-1001", "msg-100", "u1", "Bob", "开始讨论", nil, false)
	turn, _ := bus.TryAcquireTurn(ctx, "telegram", "-1001", "grok", 30*time.Second)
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
