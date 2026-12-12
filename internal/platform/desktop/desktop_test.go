package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/store"
)

func TestValidateLoopbackAddr(t *testing.T) {
	valid := []string{"127.0.0.1:18791", "127.0.0.1:0", "localhost:18792", "[::1]:18793"}
	for _, addr := range valid {
		if err := ValidateLoopbackAddr(addr); err != nil {
			t.Fatalf("expected %q to be valid loopback, got err: %v", addr, err)
		}
	}
	invalid := []string{"", "0.0.0.0:18791", "192.168.1.5:18791", "example.com:18791", "127.0.0.1"}
	for _, addr := range invalid {
		if err := ValidateLoopbackAddr(addr); err == nil {
			t.Fatalf("expected %q to be rejected", addr)
		}
	}
}

func TestDesktopAuthOriginIdempotencyAndReplay(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir, "gpt-5.4")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	workDir := filepath.Join(dir, "proj-alpha")
	if err := os.MkdirAll(workDir, 0o750); err != nil {
		t.Fatalf("mkdir workdir: %v", err)
	}
	if err := st.PutChatContext(context.Background(), store.ChatContext{
		Platform:    platform.Desktop,
		ChatID:      "grp:default:proj:p1:req:r1",
		ProjectID:   "p1",
		ProjectName: "Alpha",
		WorkDir:     workDir,
		Background:  "Test project background",
	}); err != nil {
		t.Fatalf("put chat context: %v", err)
	}

	var handledCount atomic.Int32
	var sawDirectCallback atomic.Bool
	var cancelled atomic.Bool

	bot, err := New(Options{
		ListenAddr:    "127.0.0.1:0",
		Token:         "secret-local-token",
		Store:         st,
		AttachmentDir: filepath.Join(dir, "attachments"),
		Meta: BotMeta{
			AgentID:     "codex",
			DisplayName: "Codex",
			BotHandle:   "codex",
			Engine:      "codex",
			Version:     "test",
		},
		OnCancel: func(ctx context.Context, chatID string, isGroup bool) bool {
			cancelled.Store(true)
			return true
		},
	})
	if err != nil {
		t.Fatalf("new desktop bot: %v", err)
	}

	eager, interval := bot.ProgressPolicy()
	if !eager || interval != 0 {
		t.Fatalf("expected eager=true, interval=0, got eager=%v interval=%v", eager, interval)
	}

	handledCh := make(chan platform.Inbound, 4)
	bot.SetHandler(func(ctx context.Context, in platform.Inbound, out platform.Replier) {
		handledCount.Add(1)
		if in.DirectBotCallback {
			sawDirectCallback.Store(true)
		}
		handledCh <- in
		_ = out.Send(ctx, in.ChatID, "ack:"+in.Text)
	})

	srv := httptest.NewServer(bot.HTTPHandler())
	defer srv.Close()

	// 1. Reject missing token
	resp, err := http.Get(srv.URL + "/api/v1/meta")
	if err != nil {
		t.Fatalf("get meta: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	// 2. Reject untrusted web Origin
	reqBadOrigin, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/meta", nil)
	reqBadOrigin.Header.Set("Authorization", "Bearer secret-local-token")
	reqBadOrigin.Header.Set("Origin", "https://evil.example")
	resp, err = http.DefaultClient.Do(reqBadOrigin)
	if err != nil {
		t.Fatalf("bad origin request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted origin, got %d", resp.StatusCode)
	}

	// 3. Accept valid token + Tauri origin + idempotency deduplication
	payload := InboundRequest{
		ChatID:            "grp:default:proj:p1:req:r1",
		MessageID:         "m-1",
		IdempotencyKey:    "btn-click-uuid-1",
		IsGroup:           true,
		Text:              "/model gpt-5.4",
		DirectBotCallback: true,
	}
	bodyBytes, _ := json.Marshal(payload)
	sendOnce := func() map[string]any {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/messages", bytes.NewReader(bodyBytes))
		req.Header.Set("Authorization", "Bearer secret-local-token")
		req.Header.Set("Origin", "tauri://localhost")
		req.Header.Set("Content-Type", "application/json")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post message: %v", err)
		}
		defer r.Body.Close()
		if r.StatusCode != http.StatusAccepted {
			t.Fatalf("expected 202, got %d", r.StatusCode)
		}
		var out map[string]any
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		return out
	}

	first := sendOnce()
	if first["duplicate"] != false || first["accepted"] != true {
		t.Fatalf("unexpected first response: %+v", first)
	}
	second := sendOnce()
	if second["duplicate"] != true || second["accepted"] != false {
		t.Fatalf("expected duplicate rejection on second click, got: %+v", second)
	}

	select {
	case in := <-handledCh:
		if !in.DirectBotCallback {
			t.Fatalf("expected DirectBotCallback=true")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for inbound handler")
	}
	if handledCount.Load() != 1 || !sawDirectCallback.Load() {
		t.Fatalf("expected exactly 1 execution, got %d", handledCount.Load())
	}

	// 4. SendFile attaches portable project_ref when file is inside work_dir
	projFile := filepath.Join(workDir, "docs", "spec.md")
	if err := os.MkdirAll(filepath.Dir(projFile), 0o750); err != nil {
		t.Fatalf("mkdir docs: %v", err)
	}
	if err := os.WriteFile(projFile, []byte("# Spec\n"), 0o644); err != nil {
		t.Fatalf("write spec: %v", err)
	}
	err = bot.SendFile(context.Background(), "grp:default:proj:p1:req:r1", "m-1", platform.OutFile{
		Name:       "spec.md",
		Caption:    "Project spec",
		SourcePath: projFile,
		Open: func() (io.ReadCloser, int64, error) {
			f, err := os.Open(projFile)
			if err != nil {
				return nil, 0, err
			}
			info, _ := f.Stat()
			return f, info.Size(), nil
		},
	})
	if err != nil {
		t.Fatalf("SendFile: %v", err)
	}

	// 5. Cancel emits cancelling -> cancelled
	cancelReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/chats/grp:default:proj:p1:req:r1/cancel", strings.NewReader(`{"is_group":true}`))
	cancelReq.Header.Set("Authorization", "Bearer secret-local-token")
	cancelResp, err := http.DefaultClient.Do(cancelReq)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	cancelResp.Body.Close()
	if !cancelled.Load() {
		t.Fatalf("expected OnCancel callback to be invoked")
	}

	// 6. WebSocket replay from after_seq=0 retrieves persisted events in order without gaps
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ws?token=secret-local-token&after_seq=0"
	wsHeaders := http.Header{"Origin": []string{"http://tauri.localhost"}}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, wsHeaders)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.Close()

	var (
		gotEvents    []EventEnvelope
		sawSyncDone  bool
		sawProjRef   bool
		cancelStates []string
	)
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for !sawSyncDone {
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ws read: %v", err)
		}
		var frame struct {
			Type  string        `json:"type"`
			Event EventEnvelope `json:"event"`
		}
		if err := json.Unmarshal(data, &frame); err != nil {
			t.Fatalf("unmarshal ws frame: %v", err)
		}
		switch frame.Type {
		case "event":
			gotEvents = append(gotEvents, frame.Event)
			if frame.Event.Type == "file" {
				var p struct {
					Attachment AttachmentMeta `json:"attachment"`
				}
				_ = json.Unmarshal(frame.Event.Payload, &p)
				if p.Attachment.ProjectRef != nil && p.Attachment.ProjectRef.ProjectID == "p1" && p.Attachment.ProjectRef.RelPath == "docs/spec.md" {
					sawProjRef = true
				}
			}
			if frame.Event.Type == "cancel_status" {
				var p struct {
					Status string `json:"status"`
				}
				_ = json.Unmarshal(frame.Event.Payload, &p)
				cancelStates = append(cancelStates, p.Status)
			}
		case "sync_complete":
			sawSyncDone = true
		}
	}
	if len(gotEvents) < 4 {
		t.Fatalf("expected at least 4 replayed events, got %d", len(gotEvents))
	}
	for i := 1; i < len(gotEvents); i++ {
		if gotEvents[i].SeqID <= gotEvents[i-1].SeqID {
			t.Fatalf("seq_id not strictly monotonic: %d <= %d", gotEvents[i].SeqID, gotEvents[i-1].SeqID)
		}
	}
	if !sawProjRef {
		t.Fatalf("expected file event to carry portable project_ref")
	}
	if len(cancelStates) != 2 || cancelStates[0] != "cancelling" || cancelStates[1] != "cancelled" {
		t.Fatalf("expected [cancelling cancelled], got %v", cancelStates)
	}

	// 7. Upload & download attachment endpoint
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "note.txt")
	_, _ = fw.Write([]byte("hello attachment"))
	_ = mw.Close()

	upReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/attachments", &buf)
	upReq.Header.Set("Authorization", "Bearer secret-local-token")
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upResp, err := http.DefaultClient.Do(upReq)
	if err != nil {
		t.Fatalf("upload attachment: %v", err)
	}
	defer upResp.Body.Close()
	if upResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", upResp.StatusCode)
	}
	var attMeta AttachmentMeta
	if err := json.NewDecoder(upResp.Body).Decode(&attMeta); err != nil {
		t.Fatalf("decode attachment meta: %v", err)
	}
	if attMeta.ID == "" || attMeta.Size != int64(len("hello attachment")) {
		t.Fatalf("unexpected attachment meta: %+v", attMeta)
	}
}

func TestDesktopLifecycleAndUpgradeEndpoints(t *testing.T) {
	shutdownCh := make(chan struct{}, 1)
	restartCh := make(chan struct{}, 1)
	upgradeRestartCh := make(chan struct{}, 1)

	bot, err := New(Options{
		ListenAddr: "127.0.0.1:0",
		Token:      "desktop-mgmt-token",
		Meta: BotMeta{
			AgentID:     "codex",
			DisplayName: "Codex",
			BotHandle:   "codex",
			Engine:      "codex",
			Version:     "v0.8.0",
		},
		OnShutdown: func() {
			select {
			case shutdownCh <- struct{}{}:
			default:
			}
		},
		OnRestart: func() error {
			select {
			case restartCh <- struct{}{}:
			default:
			}
			return nil
		},
		OnCheckUpgrade: func(ctx context.Context) (UpgradeCheckInfo, error) {
			return UpgradeCheckInfo{
				BotCurrent:     "v0.8.0",
				BotLatest:      "v0.8.1",
				BotUpdateReady: true,
				BotWritable:    true,
				CLIDisplay:     "Codex CLI",
				CLISupported:   true,
				CLICurrent:     "0.128.0",
				CLILatest:      "0.128.0",
			}, nil
		},
		OnRunUpgrade: func(ctx context.Context, req UpgradeRunRequest) (UpgradeRunInfo, func(), error) {
			target := req.Target
			if target == "" {
				target = "all"
			}
			return UpgradeRunInfo{
					Target:     target,
					BotChanged: true,
					BotOldVer:  "v0.8.0",
					BotNewVer:  "v0.8.1",
					Restarting: true,
					Summary:    "agent-bot updated",
				}, func() {
					select {
					case upgradeRestartCh <- struct{}{}:
					default:
					}
				}, nil
		},
	})
	if err != nil {
		t.Fatalf("New desktop bot: %v", err)
	}
	srv := httptest.NewServer(bot.HTTPHandler())
	defer srv.Close()

	// Unauthenticated call must fail with 401.
	unauthResp, err := http.Get(srv.URL + "/api/v1/upgrade/check")
	if err != nil {
		t.Fatalf("unauth check: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauthResp.StatusCode)
	}

	// Authenticated upgrade check
	chkReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/upgrade/check", nil)
	chkReq.Header.Set("Authorization", "Bearer desktop-mgmt-token")
	chkResp, err := http.DefaultClient.Do(chkReq)
	if err != nil {
		t.Fatalf("upgrade check: %v", err)
	}
	defer chkResp.Body.Close()
	if chkResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", chkResp.StatusCode)
	}
	var chkInfo UpgradeCheckInfo
	if err := json.NewDecoder(chkResp.Body).Decode(&chkInfo); err != nil {
		t.Fatalf("decode check info: %v", err)
	}
	if !chkInfo.BotUpdateReady || chkInfo.BotLatest != "v0.8.1" {
		t.Fatalf("unexpected upgrade check info: %+v", chkInfo)
	}

	// Authenticated upgrade run
	runReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/upgrade/run", bytes.NewBufferString(`{"target":"bot","expected_tag":"v0.8.1"}`))
	runReq.Header.Set("Authorization", "Bearer desktop-mgmt-token")
	runReq.Header.Set("Content-Type", "application/json")
	runResp, err := http.DefaultClient.Do(runReq)
	if err != nil {
		t.Fatalf("upgrade run: %v", err)
	}
	defer runResp.Body.Close()
	if runResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", runResp.StatusCode)
	}
	var runInfo UpgradeRunInfo
	if err := json.NewDecoder(runResp.Body).Decode(&runInfo); err != nil {
		t.Fatalf("decode run info: %v", err)
	}
	if !runInfo.BotChanged || !runInfo.Restarting || runInfo.Target != "bot" {
		t.Fatalf("unexpected run info: %+v", runInfo)
	}
	select {
	case <-upgradeRestartCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for post-upgrade restart callback")
	}

	// Lifecycle restart & shutdown
	rstReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/lifecycle/restart", nil)
	rstReq.Header.Set("Authorization", "Bearer desktop-mgmt-token")
	rstResp, err := http.DefaultClient.Do(rstReq)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	_ = rstResp.Body.Close()
	if rstResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on restart, got %d", rstResp.StatusCode)
	}
	select {
	case <-restartCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for restart callback")
	}

	sdReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/lifecycle/shutdown", nil)
	sdReq.Header.Set("Authorization", "Bearer desktop-mgmt-token")
	sdResp, err := http.DefaultClient.Do(sdReq)
	if err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	_ = sdResp.Body.Close()
	if sdResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on shutdown, got %d", sdResp.StatusCode)
	}
	select {
	case <-shutdownCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for shutdown callback")
	}
}
