package dingtalk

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

func TestDingTalkStreamAndOpenAPIEndToEnd(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var (
		mu          sync.Mutex
		acks        []streamAck
		whPayloads  []map[string]any
		otoPayloads []map[string]any
		grpPayloads []map[string]any
		wsURL       string
		apiURL      string
	)

	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ticket") != "tkt_123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// 1. System ping frame
		_ = conn.WriteJSON(streamFrame{
			SpecVersion: "1.0",
			Type:        "SYSTEM",
			Headers:     map[string]string{"topic": "ping", "messageId": "sys_1"},
			Data:        `{"opaque":"123"}`,
		})

		// 2. Private DM bot message
		dmData, _ := json.Marshal(map[string]any{
			"msgId":            "msg_dm_1",
			"msgtype":          "text",
			"conversationId":   "cid_private_conv",
			"conversationType": "1",
			"chatbotUserId":    "$:LWCP_v1:$bot999",
			"robotCode":        "ding_robot_code",
			"senderId":         "$:LWCP_v1:$user1",
			"senderStaffId":    "staff_alice",
			"senderNick":       "Alice",
			"sessionWebhook":   apiURL + "/session-wh",
			"text":             map[string]string{"content": " 查一下服务状态 "},
		})
		_ = conn.WriteJSON(streamFrame{
			SpecVersion: "1.0",
			Type:        "CALLBACK",
			Headers:     map[string]string{"topic": topicBotMessages, "messageId": "cb_1"},
			Data:        string(dmData),
		})

		// 3. Group @mention message
		grpData, _ := json.Marshal(map[string]any{
			"msgId":            "msg_grp_1",
			"msgtype":          "text",
			"conversationId":   "cidGroupRoom888==",
			"conversationType": "2",
			"chatbotUserId":    "$:LWCP_v1:$bot999",
			"senderStaffId":    "staff_alice",
			"senderNick":       "Alice",
			"isInAtList":       true,
			"text":             map[string]string{"content": "/discuss 架构评审"},
		})
		_ = conn.WriteJSON(streamFrame{
			SpecVersion: "1.0",
			Type:        "CALLBACK",
			Headers:     map[string]string{"topic": topicBotMessages, "messageId": "cb_2"},
			Data:        string(grpData),
		})

		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var ack streamAck
			if json.Unmarshal(raw, &ack) == nil {
				mu.Lock()
				acks = append(acks, ack)
				mu.Unlock()
			}
		}
	}))
	defer wsSrv.Close()
	wsURL = "ws" + strings.TrimPrefix(wsSrv.URL, "http")

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1.0/oauth2/accessToken":
			_, _ = w.Write([]byte(`{"accessToken":"dt_tok_placeholder","expireIn":7200}`))
		case "/v1.0/gateway/connections/open":
			_, _ = w.Write([]byte(`{"endpoint":"` + wsURL + `","ticket":"tkt_123"}`))
		case "/session-wh":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			whPayloads = append(whPayloads, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
		case "/v1.0/robot/oToMessages/batchSend":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			otoPayloads = append(otoPayloads, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"processQueryKey":"pqk_1"}`))
		case "/v1.0/robot/groupMessages/send":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			grpPayloads = append(grpPayloads, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"processQueryKey":"pqk_2"}`))
		case "/media/upload":
			_, _ = w.Write([]byte(`{"errcode":0,"media_id":"@lADP_media_123"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()
	apiURL = apiSrv.URL

	bot, err := NewWithOptions("ding_client_placeholder", "ding_secret_placeholder", Options{
		RobotCode:      "ding_robot_code",
		APIBaseURL:     apiSrv.URL,
		OAPIBaseURL:    apiSrv.URL,
		HTTPClient:     apiSrv.Client(),
		PreferredUsers: map[string]struct{}{"staff_alice": {}},
	})
	if err != nil {
		t.Fatalf("NewWithOptions: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type captured struct {
		in  platform.Inbound
		out platform.Replier
	}
	inCh := make(chan captured, 4)
	go func() {
		_ = bot.Run(ctx, func(_ context.Context, in platform.Inbound, out platform.Replier) {
			inCh <- captured{in: in, out: out}
		})
	}()

	c1 := <-inCh
	c2 := <-inCh

	if c1.in.IsGroup || c1.in.ChatID != "dm:staff_alice" || c1.in.UserID != "staff_alice" || c1.in.Text != "查一下服务状态" {
		t.Fatalf("unexpected DM inbound: %#v", c1.in)
	}
	if !c2.in.IsGroup || c2.in.ChatID != "cidGroupRoom888==" || c2.in.Text != "/discuss 架构评审" {
		t.Fatalf("unexpected Group inbound: %#v", c2.in)
	}

	// Reply via sessionReplier with interactive dtmd:// buttons!
	br, ok := c1.out.(platform.ButtonReplier)
	if !ok {
		t.Fatal("expected sessionReplier to implement ButtonReplier")
	}
	if err := br.SendWithButtons(ctx, c1.in.ChatID, "服务正常", [][]platform.Button{
		{{Label: "查看额度", Command: "/usage"}},
	}); err != nil {
		t.Fatalf("SendWithButtons: %v", err)
	}

	// Direct async push (no cached webhook for staff_bob) -> uses oToMessages/batchSend!
	dmBob, _ := bot.OpenDM(ctx, "staff_bob")
	if isDM, _ := bot.IsDMChannel(ctx, dmBob); !isDM {
		t.Fatalf("expected %q to be DM", dmBob)
	}
	if isDM, _ := bot.IsDMChannel(ctx, "cidGroupRoom888=="); isDM {
		t.Fatal("expected cidGroupRoom888== to be group")
	}
	if err := bot.Send(ctx, dmBob, "定时任务推送"); err != nil {
		t.Fatalf("async DM Send: %v", err)
	}
	if err := bot.Send(ctx, "cidGroupRoom888==", "群组圆桌发言"); err != nil {
		t.Fatalf("group Send: %v", err)
	}

	// File upload + send
	rawDoc := []byte("report content")
	if err := bot.SendFile(ctx, dmBob, "", platform.OutFile{
		Name: "summary.txt",
		Open: func() (io.ReadCloser, int64, error) {
			return io.NopCloser(bytes.NewReader(rawDoc)), int64(len(rawDoc)), nil
		},
	}); err != nil {
		t.Fatalf("SendFile: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(acks)
		mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(acks) < 3 {
		t.Fatalf("expected >= 3 stream ACKs (ping + 2 callbacks), got %d", len(acks))
	}
	if len(whPayloads) != 1 {
		t.Fatalf("expected 1 sessionWebhook reply, got %d", len(whPayloads))
	}
	mdMap, _ := whPayloads[0]["markdown"].(map[string]any)
	mdText, _ := mdMap["text"].(string)
	if !strings.Contains(mdText, "dtmd://dingtalkclient/sendMessage?content=%2Fusage") {
		t.Fatalf("expected dtmd button link in markdown, got %q", mdText)
	}
	if len(otoPayloads) != 2 || len(grpPayloads) != 1 {
		t.Fatalf("expected 2 oToMessages (text + file) and 1 groupMessages, got oto=%d grp=%d", len(otoPayloads), len(grpPayloads))
	}
}
