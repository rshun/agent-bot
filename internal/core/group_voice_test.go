package core

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	engpkg "github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/group"
	"github.com/rshun/agent-bot/internal/media"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/store"
)

type namedTestEngine struct {
	fakeEngine
	name    string
	display string
}

func (n *namedTestEngine) EngineName() string  { return n.name }
func (n *namedTestEngine) DisplayName() string { return n.display }

type mediaOutRecorder struct {
	mu    sync.Mutex
	texts []string
	files []string
}

func (m *mediaOutRecorder) Send(_ context.Context, _, text string) error {
	m.mu.Lock()
	m.texts = append(m.texts, text)
	m.mu.Unlock()
	return nil
}

func (m *mediaOutRecorder) SendWithButtons(ctx context.Context, chatID, text string, _ [][]platform.Button) error {
	return m.Send(ctx, chatID, text)
}

func (m *mediaOutRecorder) FileLimit() int64 { return 10 << 20 }

func (m *mediaOutRecorder) SendFile(_ context.Context, _, _ string, f platform.OutFile) error {
	rc, _, err := f.Open()
	if err != nil {
		return err
	}
	_, _ = io.ReadAll(rc)
	_ = rc.Close()
	m.mu.Lock()
	m.files = append(m.files, f.Name)
	m.mu.Unlock()
	return nil
}

func fakeMP3Bytes() []byte {
	buf := make([]byte, 128)
	copy(buf, []byte("ID3\x03\x00\x00\x00\x00\x00\x10"))
	return buf
}

func TestInboundVoiceDualReplyAndTutorMode(t *testing.T) {
	ctx := context.Background()

	// Mock Whisper STT + TTS HTTP endpoints.
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/audio/transcriptions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"I very like learning Golang"}`))
	})
	mux.HandleFunc("/tts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(fakeMP3Bytes())
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	db, err := store.Open(t.TempDir(), "gpt-5.4")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	eng := &namedTestEngine{
		name:    "codex",
		display: "Codex",
		fakeEngine: fakeEngine{
			replyFor: func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
				return engpkg.HeadlessResult{
					Text:      "You can say: I really enjoy learning Go! What project are you building?",
					SessionID: opts.SessionID,
				}, nil
			},
		},
	}

	mediaDir := t.TempDir()
	svc := &Service{
		Store:        db,
		Engine:       eng,
		AllowedUsers: map[string]map[string]struct{}{platform.Telegram: {"u1": {}}},
		MediaDir:     mediaDir,
		UploadDir:    t.TempDir(),
		Transcriber: &media.Transcriber{
			Client:  srv.Client(),
			BaseURL: srv.URL + "/v1",
			APIKey:  "placeholder_test_key",
		},
		Synthesizer: &media.Synthesizer{
			Client:      srv.Client(),
			DictBaseURL: srv.URL + "/dict",
			TTSBaseURL:  srv.URL + "/tts",
			TTSAPIKey:   "placeholder_tts_key",
		},
	}

	out := &mediaOutRecorder{}
	svc.Handle(ctx, platform.Inbound{
		Platform:    platform.Telegram,
		ChatID:      "101",
		MessageID:   "1",
		UserID:      "u1",
		TextMessage: true,
		Voices: []platform.Attachment{{
			MIME: "audio/ogg",
			Name: "voice.ogg",
			Size: 16,
			Load: func(context.Context) ([]byte, error) { return []byte("ogg-voice-data"), nil },
		}},
	}, out)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		out.mu.Lock()
		done := len(out.texts) >= 1 && len(out.files) >= 1
		out.mu.Unlock()
		if done {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	out.mu.Lock()
	if len(out.texts) != 1 || len(out.files) != 1 {
		t.Fatalf("expected 1 text + 1 mp3 voice reply, got texts=%v files=%v", out.texts, out.files)
	}
	out.mu.Unlock()

	eng.mu.Lock()
	if len(eng.calls) != 1 || !strings.Contains(eng.calls[0].Prompt, "I very like learning Golang") {
		t.Fatalf("expected transcribed speech in prompt, got %#v", eng.calls)
	}
	eng.mu.Unlock()

	// Enable /tutor mode and verify plain text also injects tutor guidance and synthesizes audio.
	waitTexts := func(want int) {
		t.Helper()
		dl := time.Now().Add(3 * time.Second)
		for time.Now().Before(dl) {
			out.mu.Lock()
			n := len(out.texts)
			out.mu.Unlock()
			if n >= want {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		out.mu.Lock()
		defer out.mu.Unlock()
		t.Fatalf("timed out waiting for %d texts, got %d: %v", want, len(out.texts), out.texts)
	}

	svc.Handle(ctx, platform.Inbound{
		Platform:    platform.Telegram,
		ChatID:      "101",
		MessageID:   "2",
		UserID:      "u1",
		Text:        "/tutor on",
		TextMessage: true,
	}, out)
	waitTexts(2)

	out.mu.Lock()
	tutorEnableMsg := out.texts[1]
	out.mu.Unlock()
	if !strings.Contains(tutorEnableMsg, "本功能使用 AI 合成语音，非真人录音。") {
		t.Fatalf("expected AI synthetic voice disclosure in /tutor enable prompt, got: %q", tutorEnableMsg)
	}

	svc.Handle(ctx, platform.Inbound{
		Platform:    platform.Telegram,
		ChatID:      "101",
		MessageID:   "3",
		UserID:      "u1",
		Text:        "Yesterday I go to office late.",
		TextMessage: true,
	}, out)

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		out.mu.Lock()
		done := len(out.texts) >= 3 && len(out.files) >= 2
		out.mu.Unlock()
		if done {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	eng.mu.Lock()
	if len(eng.calls) < 2 || !strings.Contains(eng.calls[1].Prompt, "随身口语外教模式已开启") {
		eng.mu.Unlock()
		t.Fatalf("expected tutor guidance in prompt, got %#v", eng.calls)
	}
	eng.mu.Unlock()

	// Verify /voice on and /voice auto also include the AI synthetic voice disclosure, while /voice off omits it.
	svc.Handle(ctx, platform.Inbound{
		Platform:    platform.Telegram,
		ChatID:      "101",
		MessageID:   "4",
		UserID:      "u1",
		Text:        "/voice on",
		TextMessage: true,
	}, out)
	waitTexts(4)
	svc.Handle(ctx, platform.Inbound{
		Platform:    platform.Telegram,
		ChatID:      "101",
		MessageID:   "5",
		UserID:      "u1",
		Text:        "/voice off",
		TextMessage: true,
	}, out)
	waitTexts(5)

	out.mu.Lock()
	voiceOnMsg := out.texts[3]
	voiceOffMsg := out.texts[4]
	out.mu.Unlock()
	if !strings.Contains(voiceOnMsg, "本功能使用 AI 合成语音，非真人录音。") {
		t.Fatalf("expected AI synthetic voice disclosure in /voice on prompt, got: %q", voiceOnMsg)
	}
	if strings.Contains(voiceOffMsg, "本功能使用 AI 合成语音，非真人录音。") {
		t.Fatalf("did not expect synthetic voice disclosure when switching to /voice off, got: %q", voiceOffMsg)
	}
}

func TestAntigravityNativeAudioFallback(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir(), "gemini-4-hydrogen-medium")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	eng := &namedTestEngine{name: "antigravity", display: "Antigravity"}
	svc := &Service{
		Store:        db,
		Engine:       eng,
		AllowedUsers: map[string]map[string]struct{}{platform.Telegram: {"u1": {}}},
		UploadDir:    t.TempDir(),
	}
	out := &mediaOutRecorder{}
	svc.Handle(ctx, platform.Inbound{
		Platform:    platform.Telegram,
		ChatID:      "202",
		MessageID:   "9",
		UserID:      "u1",
		TextMessage: true,
		Voices: []platform.Attachment{{
			MIME: "audio/ogg",
			Name: "note.ogg",
			Size: 8,
			Load: func(context.Context) ([]byte, error) { return []byte("raw-opus"), nil },
		}},
	}, out)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		out.mu.Lock()
		n := len(out.texts)
		out.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if len(eng.calls) != 1 || len(eng.calls[0].ReadDirs) == 0 || !strings.Contains(eng.calls[0].Prompt, "语音音频文件") {
		t.Fatalf("expected native audio file & ReadDirs for Antigravity fallback, got %#v", eng.calls)
	}
}

func TestMultiAgentGroupChatAcrossThreeServices(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	busDir := t.TempDir()
	groupChatID := "-100556677"

	var chatMu sync.Mutex
	var chatTranscript []string

	makeBotSvc := func(agentName, display, botHandle string, trainingOptOut bool, replyFn func(engpkg.ReplyOptions) string) *Service {
		db, err := store.Open(t.TempDir(), "default-m")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		bus, err := group.Open(busDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = bus.Close() })

		replier := replierFunc(func(_ context.Context, _, text string) error {
			chatMu.Lock()
			chatTranscript = append(chatTranscript, "["+display+"]: "+text)
			chatMu.Unlock()
			return nil
		})
		eng := &namedTestEngine{
			name:    agentName,
			display: display,
			fakeEngine: fakeEngine{
				replyFor: func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
					return engpkg.HeadlessResult{Text: replyFn(opts), SessionID: opts.SessionID}, nil
				},
			},
		}
		svc := &Service{
			Store:               db,
			Engine:              eng,
			GroupBus:            bus,
			GroupMaxTurns:       4,
			GroupMode:           group.ModeMention,
			GroupTrainingOptOut: trainingOptOut,
			AllowedUsers:        map[string]map[string]struct{}{platform.Telegram: {"admin1": {}}},
			BotProfiles: map[string]group.PeerInfo{
				platform.Telegram: {BotUsername: botHandle},
			},
			Senders: map[string]platform.Replier{
				platform.Telegram: replier,
			},
		}
		svc.StartGroupCoordinator(ctx)
		return svc
	}

	svcAgy := makeBotSvc("antigravity", "Antigravity", "agy_bot", true, func(_ engpkg.ReplyOptions) string {
		// Even if Antigravity writes @grok_bot in its reply, Grok must NOT auto-wake until human mentions it.
		return "从全局架构看本地 WAL 非常轻量。@grok_bot"
	})
	svcCodex := makeBotSvc("codex", "Codex", "codex_bot", false, func(opts engpkg.ReplyOptions) string {
		// Codex has GroupTrainingOptOut=false and no OPENAI_API_KEY, so Antigravity's output must be filtered out!
		if strings.Contains(opts.Prompt, "从全局架构看本地 WAL 非常轻量") {
			return "错误：未声明训练关闭却收到了竞品 AI 输出"
		}
		return "已按隔离模式仅读取用户本人提问。"
	})
	svcGrok := makeBotSvc("grok", "Grok", "grok_bot", true, func(opts engpkg.ReplyOptions) string {
		if !strings.Contains(opts.Prompt, "从全局架构看本地 WAL 非常轻量") {
			return "错误：已声明训练关闭却未收到同伴增量上下文"
		}
		return "只要开启 busy_timeout 并保持短事务，三五个 Agent 聊天完全零压力！"
	})
	services := []*Service{svcAgy, svcCodex, svcGrok}

	broadcastToGroup := func(msgID, userID, text string) {
		for _, s := range services {
			s.Handle(ctx, platform.Inbound{
				Platform:    platform.Telegram,
				ChatID:      groupChatID,
				MessageID:   msgID,
				UserID:      userID,
				SenderName:  "Shun",
				IsGroup:     true,
				Text:        text,
				TextMessage: true,
			}, s.Senders[platform.Telegram])
		}
	}

	// 1. Stranger in group is silently ignored (never spams "没有权限。").
	broadcastToGroup("m0", "stranger999", "hello")
	time.Sleep(150 * time.Millisecond)
	chatMu.Lock()
	if len(chatTranscript) != 0 {
		t.Fatalf("expected silent ignore for stranger, got %v", chatTranscript)
	}
	chatMu.Unlock()

	// 2. Admin enables group with /group on -> only ONE bot replies with the status panel!
	broadcastToGroup("m1", "admin1", "/group on")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		chatMu.Lock()
		n := len(chatTranscript)
		chatMu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	chatMu.Lock()
	if len(chatTranscript) != 1 || !strings.Contains(chatTranscript[0], "已开启本群多 Agent 互聊") {
		t.Fatalf("expected exactly 1 /group on confirmation, got %v", chatTranscript)
	}
	chatTranscript = nil
	chatMu.Unlock()

	// 3. Unmentioned message does NOT trigger automatic polling.
	broadcastToGroup("m2_no_mention", "admin1", "评估一下 SQLite WAL 群聊总线方案")
	time.Sleep(250 * time.Millisecond)
	chatMu.Lock()
	if len(chatTranscript) != 0 {
		t.Fatalf("expected 0 automatic roundtable replies without @mention, got %v", chatTranscript)
	}
	chatMu.Unlock()

	// 4. Human explicitly @mentions @agy_bot -> ONLY Antigravity replies (and its internal @grok_bot does NOT auto-wake Grok!).
	broadcastToGroup("m2", "admin1", "@agy_bot 评估一下 SQLite WAL 群聊总线方案")
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		chatMu.Lock()
		n := len(chatTranscript)
		chatMu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	time.Sleep(250 * time.Millisecond)
	chatMu.Lock()
	if len(chatTranscript) != 1 || !strings.HasPrefix(chatTranscript[0], "[Antigravity]:") {
		t.Fatalf("expected strictly 1 reply from Antigravity without auto-chaining Grok, got %v", chatTranscript)
	}
	chatMu.Unlock()

	// 5. Human next explicitly @mentions @grok_bot and @codex_bot -> Grok (opt-out=true) sees Antigravity's context, Codex (opt-out=false) isolates peer AI outputs!
	t.Setenv("OPENAI_API_KEY", "")
	broadcastToGroup("m3", "admin1", "@grok_bot @codex_bot 请你们两位分别补充看法")
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		chatMu.Lock()
		n := len(chatTranscript)
		chatMu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	time.Sleep(250 * time.Millisecond)

	chatMu.Lock()
	defer chatMu.Unlock()
	if len(chatTranscript) != 3 {
		t.Fatalf("expected 3 total replies across m2+m3, got %d: %v", len(chatTranscript), chatTranscript)
	}
	for _, msg := range chatTranscript {
		if strings.Contains(msg, "错误：") {
			t.Fatalf("group context isolation or sync check failed: %v", chatTranscript)
		}
	}
	// Verify private DM channels and persistent private recipient tables were NOT polluted by group chat ID.
	for _, s := range services {
		if got := s.cachedChat(platform.Telegram); got != "" {
			t.Fatalf("group chat ID leaked into private dmChannels cache: %q", got)
		}
		if known, err := s.Store.KnownChats(ctx, platform.Telegram); err != nil || len(known) != 0 {
			t.Fatalf("group chat ID leaked into Store.KnownChats: %#v err=%v", known, err)
		}
		if sessions, err := s.Store.AllSessions(ctx); err != nil || len(sessions) != 0 {
			t.Fatalf("group chat turn leaked into private /sessions list: %#v err=%v", sessions, err)
		}
	}
}

type replierFunc func(ctx context.Context, chatID, text string) error

func (f replierFunc) Send(ctx context.Context, chatID, text string) error {
	return f(ctx, chatID, text)
}

func TestSharedGroupBusReverifiesSingleOwnerBeforeExecution(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	busDir := t.TempDir()
	groupChatID := "-100667788"

	busCodex, err := group.Open(busDir)
	if err != nil {
		t.Fatal(err)
	}
	defer busCodex.Close()
	_, _ = busCodex.SetRoomEnabled(ctx, platform.Telegram, groupChatID, true, group.ModeMention, 4)

	dbCodex, err := store.Open(t.TempDir(), "gpt-5.4")
	if err != nil {
		t.Fatal(err)
	}
	defer dbCodex.Close()

	codexEng := &namedTestEngine{
		name:    "codex",
		display: "Codex",
		fakeEngine: fakeEngine{
			replyFor: func(opts engpkg.ReplyOptions) (engpkg.HeadlessResult, error) {
				return engpkg.HeadlessResult{Text: "Codex 已核验本人请求", SessionID: opts.SessionID}, nil
			},
		},
	}
	var outMu sync.Mutex
	var codexReplies []string
	codexOut := replierFunc(func(_ context.Context, _, text string) error {
		outMu.Lock()
		codexReplies = append(codexReplies, text)
		outMu.Unlock()
		return nil
	})
	svcCodex := &Service{
		Store:        dbCodex,
		Engine:       codexEng,
		GroupBus:     busCodex,
		AllowedUsers: map[string]map[string]struct{}{platform.Telegram: {"owner_a": {}}},
		BotProfiles:  map[string]group.PeerInfo{platform.Telegram: {BotUsername: "codex_bot"}},
		Senders:      map[string]platform.Replier{platform.Telegram: codexOut},
	}
	_ = busCodex.RegisterPeer(ctx, platform.Telegram, groupChatID, svcCodex.myPeerInfo(platform.Telegram))

	// Sibling service sharing the same GROUP_BUS_DIR but bound to a DIFFERENT user ("owner_b").
	busPeer, err := group.Open(busDir)
	if err != nil {
		t.Fatal(err)
	}
	defer busPeer.Close()
	dbPeer, err := store.Open(t.TempDir(), "openai/gpt-5.4")
	if err != nil {
		t.Fatal(err)
	}
	defer dbPeer.Close()
	svcPeer := &Service{
		Store:        dbPeer,
		Engine:       &namedTestEngine{name: "opencode", display: "OpenCode"},
		GroupBus:     busPeer,
		AllowedUsers: map[string]map[string]struct{}{platform.Telegram: {"owner_b": {}}},
		BotProfiles:  map[string]group.PeerInfo{platform.Telegram: {BotUsername: "oc_bot"}},
		Senders:      map[string]platform.Replier{platform.Telegram: replierFunc(func(context.Context, string, string) error { return nil })},
	}

	// 1. owner_b sends "@codex_bot 越权调用" -> svcPeer accepts owner_b and writes into shared group.db,
	//    while svcCodex MUST reject it both at stepGroupRooms/TryAcquireTurn and at runClaimedGroupTurn!
	inForeign := platform.Inbound{
		Platform:    platform.Telegram,
		ChatID:      groupChatID,
		MessageID:   "f1",
		UserID:      "owner_b",
		SenderName:  "Bob",
		IsGroup:     true,
		Text:        "@codex_bot 越权调用",
		TextMessage: true,
	}
	svcPeer.Handle(ctx, inForeign, svcPeer.Senders[platform.Telegram])
	svcCodex.Handle(ctx, inForeign, codexOut)
	time.Sleep(120 * time.Millisecond)

	svcCodex.stepGroupRooms(ctx)

	// Defense-in-depth: even if runClaimedGroupTurn is called directly with a mismatched TriggerUserID or foreign Delta, 0 engine calls occur!
	svcCodex.runClaimedGroupTurn(ctx, codexOut, &group.ClaimedTurn{
		Room:          group.RoomState{Platform: platform.Telegram, ChatID: groupChatID, Enabled: true},
		TriggerUserID: "owner_b",
		Delta:         []group.Message{{ID: 1, SenderType: "user", SenderID: "owner_b", SenderName: "Bob", Content: "@codex_bot 越权调用"}},
	})

	codexEng.mu.Lock()
	if len(codexEng.calls) != 0 {
		codexEng.mu.Unlock()
		t.Fatalf("expected 0 Codex CLI calls for non-owner shared group message, got %d", len(codexEng.calls))
	}
	codexEng.mu.Unlock()

	// 2. Now real owner_a sends "@codex_bot 本人正常提问" -> Codex executes once, and owner_b's earlier message is NOT in the prompt!
	inOwner := platform.Inbound{
		Platform:    platform.Telegram,
		ChatID:      groupChatID,
		MessageID:   "o1",
		UserID:      "owner_a",
		SenderName:  "Alice",
		IsGroup:     true,
		Text:        "@codex_bot 本人正常提问",
		TextMessage: true,
	}
	svcCodex.Handle(ctx, inOwner, codexOut)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		svcCodex.stepGroupRooms(ctx)
		outMu.Lock()
		n := len(codexReplies)
		outMu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	codexEng.mu.Lock()
	defer codexEng.mu.Unlock()
	if len(codexEng.calls) != 1 {
		t.Fatalf("expected 1 Codex CLI call for verified owner_a, got %d", len(codexEng.calls))
	}
	if strings.Contains(codexEng.calls[0].Prompt, "越权调用") {
		t.Fatalf("foreign user prompt leaked into verified owner's group turn:\n%s", codexEng.calls[0].Prompt)
	}
	if !strings.Contains(codexEng.calls[0].Prompt, "本人正常提问") {
		t.Fatalf("expected owner_a's message in prompt:\n%s", codexEng.calls[0].Prompt)
	}
}
