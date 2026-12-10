package feishu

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

	"github.com/gorilla/websocket"

	"github.com/rshun/agent-bot/internal/platform"
)

func TestFrameRoundTripAndMultiPartReassembly(t *testing.T) {
	orig := pbFrame{
		SeqID:   42,
		LogID:   99,
		Service: 7,
		Method:  frameMethodControl, // 0 must still be serialized in proto2!
		Headers: []pbHeader{
			{Key: "type", Value: "ping"},
			{Key: "message_id", Value: "m-1"},
		},
		PayloadEncoding: "utf-8",
		PayloadType:     "json",
		Payload:         []byte(`{"hello":"world"}`),
		LogIDNew:        "log-new",
	}
	raw := marshalFrame(orig)
	got, err := unmarshalFrame(raw)
	if err != nil {
		t.Fatalf("unmarshalFrame: %v", err)
	}
	if got.SeqID != 42 || got.LogID != 99 || got.Service != 7 || got.Method != frameMethodControl ||
		got.headerVal("type") != "ping" || string(got.Payload) != `{"hello":"world"}` || got.LogIDNew != "log-new" {
		t.Fatalf("unexpected decoded frame: %#v", got)
	}

	asm := newFrameAssembler()
	if out, ok := asm.combine("frag-1", 2, 1, []byte("world")); ok || out != nil {
		t.Fatalf("expected incomplete assembly on part 1/2")
	}
	out, ok := asm.combine("frag-1", 2, 0, []byte("hello "))
	if !ok || string(out) != "hello world" {
		t.Fatalf("expected reassembled 'hello world', got ok=%v %q", ok, out)
	}
}

func TestFeishuLongConnectionAndOpenAPIEndToEnd(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var (
		mu        sync.Mutex
		ackCodes  []int
		sentMsgs  []map[string]any
		patched   []map[string]any
		reactions []string
		wsURL     string
	)

	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// 1. Inbound group @mention message split across 2 pbbp2 fragments!
		evJSON := `{"schema":"2.0","header":{"event_id":"ev_100","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_type":"user","sender_id":{"open_id":"ou_user1","user_id":"emp_01"}},"message":{"message_id":"om_msg1","chat_id":"oc_grp1","chat_type":"group","message_type":"text","content":"{\"text\":\"@_user_1 帮我总结今天日志\"}","mentions":[{"key":"@_user_1","id":{"open_id":"ou_bot1"},"name":"AgentBot"}]}}}`
		half := len(evJSON) / 2
		f0 := marshalFrame(pbFrame{
			SeqID:   1,
			LogID:   10,
			Service: 33,
			Method:  frameMethodData,
			Headers: []pbHeader{
				{Key: "type", Value: "event"},
				{Key: "message_id", Value: "pkt_1"},
				{Key: "sum", Value: "2"},
				{Key: "seq", Value: "0"},
			},
			Payload: []byte(evJSON[:half]),
		})
		f1 := marshalFrame(pbFrame{
			SeqID:   2,
			LogID:   10,
			Service: 33,
			Method:  frameMethodData,
			Headers: []pbHeader{
				{Key: "type", Value: "event"},
				{Key: "message_id", Value: "pkt_1"},
				{Key: "sum", Value: "2"},
				{Key: "seq", Value: "1"},
			},
			Payload: []byte(evJSON[half:]),
		})
		_ = conn.WriteMessage(websocket.BinaryMessage, f0)
		_ = conn.WriteMessage(websocket.BinaryMessage, f1)

		// 2. Interactive card button click over WebSocket
		cardJSON := `{"schema":"2.0","header":{"event_id":"ev_101","event_type":"card.action.trigger"},"event":{"operator":{"open_id":"ou_user1","user_id":"emp_01"},"action":{"value":{"command":"/status"}},"context":{"open_chat_id":"oc_p2p1","open_message_id":"om_card1"}}}`
		fc := marshalFrame(pbFrame{
			SeqID:   3,
			LogID:   11,
			Service: 33,
			Method:  frameMethodData,
			Headers: []pbHeader{
				{Key: "type", Value: "card"},
				{Key: "message_id", Value: "pkt_2"},
			},
			Payload: []byte(cardJSON),
		})
		_ = conn.WriteMessage(websocket.BinaryMessage, fc)

		for {
			mt, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if mt != websocket.BinaryMessage {
				continue
			}
			respFrame, err := unmarshalFrame(raw)
			if err != nil || respFrame.Method != frameMethodData {
				continue
			}
			var ack wsAckPayload
			if json.Unmarshal(respFrame.Payload, &ack) == nil {
				mu.Lock()
				ackCodes = append(ackCodes, ack.Code)
				mu.Unlock()
			}
		}
	}))
	defer wsSrv.Close()
	wsURL = "ws" + strings.TrimPrefix(wsSrv.URL, "http") + "?service_id=33"

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"t-placeholder","expire":7200}`))
		case r.URL.Path == "/open-apis/bot/v3/info":
			_, _ = w.Write([]byte(`{"code":0,"bot":{"app_name":"AgentBot","open_id":"ou_bot1"}}`))
		case r.URL.Path == "/callback/ws/endpoint":
			_, _ = w.Write([]byte(`{"code":0,"data":{"URL":"` + wsURL + `","ClientConfig":{"PingInterval":120}}}`))
		case r.URL.Path == "/open-apis/im/v1/chats/oc_p2p1":
			_, _ = w.Write([]byte(`{"code":0,"data":{"chat_mode":"p2p"}}`))
		case r.URL.Path == "/open-apis/im/v1/chats/oc_grp1":
			_, _ = w.Write([]byte(`{"code":0,"data":{"chat_mode":"group"}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reactions"):
			var body struct {
				ReactionType struct {
					EmojiType string `json:"emoji_type"`
				} `json:"reaction_type"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			reactions = append(reactions, body.ReactionType.EmojiType)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"code":0}`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			sentMsgs = append(sentMsgs, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"code":0,"data":{"message_id":"om_out_1"}}`))
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			patched = append(patched, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"code":0}`))
		case r.Method == http.MethodPost && r.URL.Path == "/open-apis/im/v1/images":
			_, _ = w.Write([]byte(`{"code":0,"data":{"image_key":"img_v2_key"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/open-apis/im/v1/files":
			_, _ = w.Write([]byte(`{"code":0,"data":{"file_key":"file_v2_key"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()

	// Admin configured enterprise user_id "emp_01" in FEISHU_ALLOWED_USER_IDS -> pickUserID matches "emp_01"!
	bot, err := NewWithOptions("cli_placeholder", "secret_placeholder", Options{
		BaseURL:        apiSrv.URL,
		HTTPClient:     apiSrv.Client(),
		PreferredUsers: map[string]struct{}{"emp_01": {}},
	})
	if err != nil {
		t.Fatalf("NewWithOptions: %v", err)
	}
	if bot.UserID() != "ou_bot1" || bot.Username() != "AgentBot" {
		t.Fatalf("unexpected bot info: id=%q name=%q", bot.UserID(), bot.Username())
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	inCh := make(chan platform.Inbound, 4)
	go func() {
		_ = bot.Run(ctx, func(_ context.Context, in platform.Inbound, _ platform.Replier) {
			inCh <- in
		})
	}()

	in1 := <-inCh
	in2 := <-inCh

	if !in1.IsGroup || in1.UserID != "emp_01" || in1.ChatID != "oc_grp1" || in1.Text != "帮我总结今天日志" {
		t.Fatalf("unexpected inbound 1: %#v", in1)
	}
	if in2.IsGroup || !in2.DirectBotCallback || in2.UserID != "emp_01" || in2.ChatID != "oc_p2p1" || in2.Text != "/status" {
		t.Fatalf("unexpected card callback inbound 2: %#v", in2)
	}

	if err := bot.MarkReceived(ctx, in1); err != nil {
		t.Fatalf("MarkReceived: %v", err)
	}
	if err := bot.React(ctx, in1, "🎉"); err != nil {
		t.Fatalf("React: %v", err)
	}

	ph, err := bot.StartProgress(ctx, in2, "处理中…")
	if err != nil {
		t.Fatalf("StartProgress: %v", err)
	}
	if err := ph.Update(ctx, "正在搜索"); err != nil {
		t.Fatalf("Progress.Update: %v", err)
	}
	if err := ph.Finish(ctx, "总结完毕"); err != nil {
		t.Fatalf("Progress.Finish: %v", err)
	}

	if err := bot.SendWithButtons(ctx, "oc_p2p1", "选择操作", [][]platform.Button{
		{{Label: "查看额度", Command: "/usage", Style: platform.ButtonPrimary}},
	}); err != nil {
		t.Fatalf("SendWithButtons: %v", err)
	}

	imgData := []byte("PNGDATA")
	if err := bot.SendFile(ctx, "oc_p2p1", "", platform.OutFile{
		Name: "chart.png",
		Open: func() (io.ReadCloser, int64, error) {
			return io.NopCloser(bytes.NewReader(imgData)), int64(len(imgData)), nil
		},
	}); err != nil {
		t.Fatalf("SendFile image: %v", err)
	}

	docData := []byte("PDFDATA")
	if err := bot.SendFile(ctx, "oc_p2p1", "", platform.OutFile{
		Name: "report.pdf",
		Open: func() (io.ReadCloser, int64, error) {
			return io.NopCloser(bytes.NewReader(docData)), int64(len(docData)), nil
		},
	}); err != nil {
		t.Fatalf("SendFile doc: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(ackCodes) != 2 || ackCodes[0] != 200 || ackCodes[1] != 200 {
		t.Fatalf("expected 2 data ACKs with code 200, got %v", ackCodes)
	}
	if len(reactions) != 2 || reactions[0] != "EYES" || reactions[1] != "PARTY" {
		t.Fatalf("unexpected reactions: %v", reactions)
	}
	if len(patched) != 2 {
		t.Fatalf("expected 2 PATCH card edits, got %d", len(patched))
	}
}
