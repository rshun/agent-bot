package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/rshun/agent-bot/internal/platform"
)

func TestSlackSocketModeEndToEnd(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var (
		mu          sync.Mutex
		acks        []string
		posted      []map[string]any
		updated     []map[string]any
		reactions   []map[string]any
		completedUp []map[string]any
		uploadedRaw []byte
		wsURL       string
	)

	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		_ = conn.WriteJSON(map[string]any{"type": "hello"})
		// 1. Group @mention message + duplicate event delivery (must deduplicate!)
		evMsg := map[string]any{
			"envelope_id": "env-1",
			"type":        "events_api",
			"payload": map[string]any{
				"event_id": "Ev1",
				"event": map[string]any{
					"type":         "app_mention",
					"user":         "U123USER",
					"channel":      "C999GROUP",
					"channel_type": "channel",
					"text":         "<@U000BOT> 帮我看下 <https://example.com|文档>",
					"ts":           "1700000001.000100",
				},
			},
		}
		_ = conn.WriteJSON(evMsg)
		evDup := map[string]any{
			"envelope_id": "env-1b",
			"type":        "events_api",
			"payload": map[string]any{
				"event_id": "Ev1b",
				"event": map[string]any{
					"type":         "message",
					"user":         "U123USER",
					"channel":      "C999GROUP",
					"channel_type": "channel",
					"text":         "<@U000BOT> 帮我看下 <https://example.com|文档>",
					"ts":           "1700000001.000100",
				},
			},
		}
		_ = conn.WriteJSON(evDup)

		// 2. Interactive button click
		_ = conn.WriteJSON(map[string]any{
			"envelope_id": "env-2",
			"type":        "interactive",
			"payload": map[string]any{
				"type":    "block_actions",
				"user":    map[string]any{"id": "U123USER", "username": "alice"},
				"channel": map[string]any{"id": "D888DM"},
				"message": map[string]any{"ts": "1700000002.000200"},
				"actions": []map[string]any{{"action_id": "agentbot_0_0", "value": "/status"}},
			},
		})

		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var ack map[string]string
			if json.Unmarshal(raw, &ack) == nil && ack["envelope_id"] != "" {
				mu.Lock()
				acks = append(acks, ack["envelope_id"])
				mu.Unlock()
			}
		}
	}))
	defer wsSrv.Close()
	wsURL = "ws" + strings.TrimPrefix(wsSrv.URL, "http")

	var apiSrv *httptest.Server
	apiSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/auth.test":
			_, _ = w.Write([]byte(`{"ok":true,"user_id":"U000BOT","user":"agent_bot"}`))
		case "/apps.connections.open":
			_, _ = w.Write([]byte(`{"ok":true,"url":"` + wsURL + `"}`))
		case "/chat.postMessage":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			posted = append(posted, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"ts":"1700000099.000001"}`))
		case "/chat.update":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			updated = append(updated, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/chat.delete":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/reactions.add":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			reactions = append(reactions, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/conversations.open":
			_, _ = w.Write([]byte(`{"ok":true,"channel":{"id":"D888DM"}}`))
		case "/files.getUploadURLExternal":
			_, _ = w.Write([]byte(`{"ok":true,"upload_url":"` + apiSrv.URL + `/upload-bin","file_id":"F123"}`))
		case "/upload-bin":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploadedRaw = raw
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case "/files.completeUploadExternal":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			completedUp = append(completedUp, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()

	bot, err := NewWithOptions("xoxb-placeholder-token", "xapp-placeholder-token", Options{
		BaseURL:    apiSrv.URL,
		HTTPClient: apiSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWithOptions: %v", err)
	}
	if bot.UserID() != "U000BOT" || bot.Username() != "agent_bot" {
		t.Fatalf("unexpected bot identity: id=%q user=%q", bot.UserID(), bot.Username())
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	inCh := make(chan platform.Inbound, 8)
	go func() {
		_ = bot.Run(ctx, func(_ context.Context, in platform.Inbound, _ platform.Replier) {
			inCh <- in
		})
	}()

	in1 := <-inCh
	in2 := <-inCh
	// Wait briefly to verify the duplicate ts message was dropped.
	select {
	case extra := <-inCh:
		t.Fatalf("unexpected duplicate inbound event: %#v", extra)
	case <-time.After(60 * time.Millisecond):
	}

	if !in1.IsGroup || in1.ChatID != "C999GROUP" || in1.Text != "帮我看下 https://example.com" {
		t.Fatalf("unexpected mention inbound: %#v", in1)
	}
	if in2.IsGroup || !in2.DirectBotCallback || in2.ChatID != "D888DM" || in2.Text != "/status" {
		t.Fatalf("unexpected button callback inbound: %#v", in2)
	}

	// Verify outbound features: OpenDM, IsDMChannel, MarkReceived, React, Progress, SendWithButtons, SendFile.
	dmID, err := bot.OpenDM(ctx, "U123USER")
	if err != nil || dmID != "D888DM" {
		t.Fatalf("OpenDM = %q err=%v", dmID, err)
	}
	if isDM, err := bot.IsDMChannel(ctx, "D888DM"); err != nil || !isDM {
		t.Fatalf("expected D888DM to be DM, got %v %v", isDM, err)
	}
	if isDM, err := bot.IsDMChannel(ctx, "C999GROUP"); err != nil || isDM {
		t.Fatalf("expected C999GROUP to be group, got %v %v", isDM, err)
	}

	if err := bot.MarkReceived(ctx, in1); err != nil {
		t.Fatalf("MarkReceived: %v", err)
	}
	if err := bot.React(ctx, in1, "👍"); err != nil {
		t.Fatalf("React: %v", err)
	}

	ph, err := bot.StartProgress(ctx, in2, "处理中…")
	if err != nil {
		t.Fatalf("StartProgress: %v", err)
	}
	if err := ph.Update(ctx, "正在搜索"); err != nil {
		t.Fatalf("Progress.Update: %v", err)
	}
	if err := ph.Finish(ctx, "最终回答"); err != nil {
		t.Fatalf("Progress.Finish: %v", err)
	}

	if err := bot.SendWithButtons(ctx, "D888DM", "状态面板", [][]platform.Button{
		{{Label: "查看额度", Command: "/usage", Style: platform.ButtonPrimary}},
	}); err != nil {
		t.Fatalf("SendWithButtons: %v", err)
	}

	payload := []byte("hello slack file")
	if err := bot.SendFile(ctx, "D888DM", "", platform.OutFile{
		Name:    "report.txt",
		Caption: "测试文件",
		Open: func() (io.ReadCloser, int64, error) {
			return io.NopCloser(bytes.NewReader(payload)), int64(len(payload)), nil
		},
	}); err != nil {
		t.Fatalf("SendFile: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(acks) < 3 {
		t.Fatalf("expected >= 3 socket mode ACKs, got %v", acks)
	}
	if len(reactions) != 2 || reactions[0]["name"] != "eyes" || reactions[1]["name"] != "+1" {
		t.Fatalf("unexpected reactions: %#v", reactions)
	}
	if len(updated) != 2 {
		t.Fatalf("expected 2 chat.update calls, got %d", len(updated))
	}
	if string(uploadedRaw) != "hello slack file" || len(completedUp) != 1 {
		t.Fatalf("unexpected file upload state: raw=%q completed=%#v", uploadedRaw, completedUp)
	}
}
