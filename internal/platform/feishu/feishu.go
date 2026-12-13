package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/rshun/agent-bot/internal/actions"
	"github.com/rshun/agent-bot/internal/platform"
)

const (
	defaultBaseURL     = "https://open.feishu.cn"
	chunkLimit         = 3800
	fileLimitBytes     = 30 << 20 // 30 MB
	maxButtonRows      = 6
	maxButtonsPerRow   = 4
	maxButtonLabelRune = 40
	dedupCap           = 512
)

// Bot connects to Feishu / Lark via outbound WebSocket Long-Connection (pbbp2 binary protocol,
// no public IP or webhook encryption required) and sends messages, interactive cards, progress
// edits, reactions, and files via Feishu OpenAPI.
type Bot struct {
	appID     string
	appSecret string
	baseURL   string
	http      *http.Client
	dialer    *websocket.Dialer

	preferredUsers map[string]struct{}

	botOpenID string
	botName   string

	tokenMu     sync.Mutex
	accessToken string
	tokenExp    time.Time

	assembler *frameAssembler

	dedupMu   sync.Mutex
	dedupRing []string
	dedupSet  map[string]struct{}

	threadMu   sync.RWMutex
	msgThreads map[string]string
	msgRing    []string
}

// Options configures optional overrides for Feishu / Lark.
type Options struct {
	BaseURL        string
	HTTPClient     *http.Client
	Dialer         *websocket.Dialer
	PreferredUsers map[string]struct{}
}

// New creates a Feishu / Lark long-connection bot and verifies tenant credentials.
func New(appID, appSecret, baseURL string, preferredUsers map[string]struct{}) (*Bot, error) {
	return NewWithOptions(appID, appSecret, Options{
		BaseURL:        baseURL,
		PreferredUsers: preferredUsers,
	})
}

// NewWithOptions creates a Feishu / Lark bot with custom transport options.
func NewWithOptions(appID, appSecret string, opts Options) (*Bot, error) {
	appID = strings.TrimSpace(appID)
	appSecret = strings.TrimSpace(appSecret)
	if appID == "" || appSecret == "" {
		return nil, errors.New("feishu app_id and app_secret are required")
	}
	base := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if base == "" {
		base = defaultBaseURL
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	dialer := opts.Dialer
	if dialer == nil {
		dialer = websocket.DefaultDialer
	}
	pref := make(map[string]struct{}, len(opts.PreferredUsers))
	for k := range opts.PreferredUsers {
		pref[k] = struct{}{}
	}
	b := &Bot{
		appID:          appID,
		appSecret:      appSecret,
		baseURL:        base,
		http:           hc,
		dialer:         dialer,
		preferredUsers: pref,
		assembler:      newFrameAssembler(),
		dedupSet:       make(map[string]struct{}, dedupCap),
	}
	if _, err := b.tenantToken(context.Background()); err != nil {
		return nil, b.sanitizeErr(err)
	}
	b.loadBotInfo(context.Background())
	return b, nil
}

func (b *Bot) Username() string { return b.botName }
func (b *Bot) UserID() string   { return b.botOpenID }
func (b *Bot) FileLimit() int64 { return fileLimitBytes }

func (b *Bot) sanitizeErr(err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	msg := err.Error()
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		msg = urlErr.Op + ": " + urlErr.Err.Error()
	}
	if b.appSecret != "" {
		msg = strings.ReplaceAll(msg, b.appSecret, "****")
	}
	return errors.New(msg)
}

func (b *Bot) markSeen(key string) bool {
	if key == "" {
		return false
	}
	b.dedupMu.Lock()
	defer b.dedupMu.Unlock()
	if _, exists := b.dedupSet[key]; exists {
		return true
	}
	if len(b.dedupRing) >= dedupCap {
		oldest := b.dedupRing[0]
		b.dedupRing = b.dedupRing[1:]
		delete(b.dedupSet, oldest)
	}
	b.dedupRing = append(b.dedupRing, key)
	b.dedupSet[key] = struct{}{}
	return false
}

func (b *Bot) tenantToken(ctx context.Context) (string, error) {
	b.tokenMu.Lock()
	defer b.tokenMu.Unlock()
	if b.accessToken != "" && time.Now().Before(b.tokenExp) {
		return b.accessToken, nil
	}
	payload, _ := json.Marshal(map[string]string{
		"app_id":     b.appID,
		"app_secret": b.appSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+"/open-apis/auth/v3/tenant_access_token/internal", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := b.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var res struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
		Expire            int    `json:"expire"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&res); err != nil {
		return "", err
	}
	if res.Code != 0 || res.TenantAccessToken == "" {
		return "", fmt.Errorf("feishu tenant_access_token code=%d msg=%s", res.Code, res.Msg)
	}
	ttl := time.Duration(res.Expire) * time.Second
	if ttl > 3*time.Minute {
		ttl -= 2 * time.Minute
	} else if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	b.accessToken = res.TenantAccessToken
	b.tokenExp = time.Now().Add(ttl)
	return b.accessToken, nil
}

func (b *Bot) loadBotInfo(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var resp struct {
		Code int `json:"code"`
		Bot  struct {
			AppName string `json:"app_name"`
			OpenID  string `json:"open_id"`
		} `json:"bot"`
	}
	if err := b.apiJSON(ctx, http.MethodGet, "/open-apis/bot/v3/info", nil, &resp); err == nil && resp.Code == 0 {
		b.botOpenID = strings.TrimSpace(resp.Bot.OpenID)
		b.botName = strings.TrimSpace(resp.Bot.AppName)
	}
}

type wsClientConfig struct {
	ReconnectCount    int `json:"ReconnectCount"`
	ReconnectInterval int `json:"ReconnectInterval"`
	ReconnectNonce    int `json:"ReconnectNonce"`
	PingInterval      int `json:"PingInterval"`
}

func (b *Bot) fetchWSEndpoint(ctx context.Context) (wsURL string, serviceID int32, pingDur time.Duration, err error) {
	body, _ := json.Marshal(map[string]string{
		"AppID":     b.appID,
		"AppSecret": b.appSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+"/callback/ws/endpoint", bytes.NewReader(body))
	if err != nil {
		return "", 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("locale", "zh")
	resp, err := b.http.Do(req)
	if err != nil {
		return "", 0, 0, err
	}
	defer resp.Body.Close()
	var res struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			URL          string          `json:"URL"`
			ClientConfig *wsClientConfig `json:"ClientConfig"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&res); err != nil {
		return "", 0, 0, err
	}
	if res.Code != 0 || strings.TrimSpace(res.Data.URL) == "" {
		return "", 0, 0, fmt.Errorf("feishu ws endpoint code=%d msg=%s", res.Code, res.Msg)
	}
	u, err := url.Parse(strings.TrimSpace(res.Data.URL))
	if err != nil {
		return "", 0, 0, err
	}
	if sid, convErr := strconv.Atoi(u.Query().Get("service_id")); convErr == nil {
		serviceID = int32(sid)
	}
	pingDur = 90 * time.Second
	if res.Data.ClientConfig != nil && res.Data.ClientConfig.PingInterval > 0 {
		pingDur = time.Duration(res.Data.ClientConfig.PingInterval) * time.Second
	}
	return u.String(), serviceID, pingDur, nil
}

// Run maintains a Feishu WebSocket Long-Connection until ctx is cancelled.
func (b *Bot) Run(ctx context.Context, handler func(context.Context, platform.Inbound, platform.Replier)) error {
	backoff := 2 * time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := b.runOnce(ctx, handler)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			slog.Warn("feishu long connection closed; reconnecting", "err", b.sanitizeErr(err), "retry_in", backoff)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}
}

type wsAckPayload struct {
	Code    int               `json:"code"`
	Headers map[string]string `json:"headers,omitempty"`
	Data    []byte            `json:"data,omitempty"`
}

func (b *Bot) runOnce(ctx context.Context, handler func(context.Context, platform.Inbound, platform.Replier)) error {
	wsURL, serviceID, pingInterval, err := b.fetchWSEndpoint(ctx)
	if err != nil {
		return err
	}
	conn, _, err := b.dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return err
	}
	defer conn.Close()

	done := make(chan struct{})
	defer close(done)

	var writeMu sync.Mutex
	writeFrame := func(f pbFrame) error {
		raw := marshalFrame(f)
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteMessage(websocket.BinaryMessage, raw)
	}

	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = writeFrame(pbFrame{
					Service: serviceID,
					Method:  frameMethodControl,
					Headers: []pbHeader{{Key: headerType, Value: "ping"}},
				})
			}
		}
	}()

	ackBytes, _ := json.Marshal(wsAckPayload{Code: 200})

	for {
		msgType, raw, readErr := conn.ReadMessage()
		if readErr != nil {
			return readErr
		}
		if msgType != websocket.BinaryMessage {
			continue
		}
		frame, decErr := unmarshalFrame(raw)
		if decErr != nil {
			continue
		}
		switch frame.Method {
		case frameMethodControl:
			if frame.headerVal(headerType) == "ping" {
				_ = writeFrame(pbFrame{
					SeqID:   frame.SeqID,
					LogID:   frame.LogID,
					Service: frame.Service,
					Method:  frameMethodControl,
					Headers: []pbHeader{{Key: headerType, Value: "pong"}},
				})
			}
		case frameMethodData:
			start := time.Now()
			sum := parsePositiveInt(frame.headerVal(headerSum), 1)
			seq := parsePositiveInt(frame.headerVal(headerSeq), 0)
			msgID := frame.headerVal(headerMessageID)
			fullPayload, ready := b.assembler.combine(msgID, sum, seq, frame.Payload)
			if !ready {
				continue
			}

			respHeaders := append([]pbHeader(nil), frame.Headers...)
			respHeaders = append(respHeaders, pbHeader{
				Key:   headerBizRT,
				Value: strconv.FormatInt(max(int64(1), time.Since(start).Milliseconds()), 10),
			})
			_ = writeFrame(pbFrame{
				SeqID:   frame.SeqID,
				LogID:   frame.LogID,
				Service: frame.Service,
				Method:  frameMethodData,
				Headers: respHeaders,
				Payload: ackBytes,
			})

			switch frame.headerVal(headerType) {
			case "event":
				b.handleEventJSON(ctx, fullPayload, handler)
			case "card":
				b.handleCardJSON(ctx, fullPayload, handler)
			default:
				b.handleEventJSON(ctx, fullPayload, handler)
			}
		}
	}
}

type feishuUserID struct {
	OpenID  string `json:"open_id"`
	UserID  string `json:"user_id"`
	UnionID string `json:"union_id"`
}

func (b *Bot) pickUserID(id feishuUserID) string {
	candidates := []string{
		strings.TrimSpace(id.OpenID),
		strings.TrimSpace(id.UserID),
		strings.TrimSpace(id.UnionID),
	}
	if len(b.preferredUsers) > 0 {
		for _, c := range candidates {
			if c != "" {
				if _, ok := b.preferredUsers[c]; ok {
					return c
				}
			}
		}
	}
	for _, c := range candidates {
		if c != "" {
			return c
		}
	}
	return ""
}

type feishuMention struct {
	Key  string       `json:"key"`
	ID   feishuUserID `json:"id"`
	Name string       `json:"name"`
}

type feishuEventEnvelope struct {
	Schema string `json:"schema"`
	Header struct {
		EventID   string `json:"event_id"`
		EventType string `json:"event_type"`
	} `json:"header"`
	Event json.RawMessage `json:"event"`
}

type feishuMessageEvent struct {
	Sender struct {
		SenderID   feishuUserID `json:"sender_id"`
		SenderType string       `json:"sender_type"`
	} `json:"sender"`
	Message struct {
		MessageID   string          `json:"message_id"`
		RootID      string          `json:"root_id"`
		ParentID    string          `json:"parent_id"`
		ThreadID    string          `json:"thread_id"`
		ChatID      string          `json:"chat_id"`
		ChatType    string          `json:"chat_type"`
		MessageType string          `json:"message_type"`
		Content     string          `json:"content"`
		Mentions    []feishuMention `json:"mentions"`
	} `json:"message"`
}

func (b *Bot) handleEventJSON(ctx context.Context, raw []byte, handler func(context.Context, platform.Inbound, platform.Replier)) {
	var env feishuEventEnvelope
	if json.Unmarshal(raw, &env) != nil {
		return
	}
	if env.Header.EventID != "" && b.markSeen("ev:"+env.Header.EventID) {
		return
	}
	switch env.Header.EventType {
	case "im.message.receive_v1":
		b.handleReceiveMessage(ctx, env.Event, handler)
	case "card.action.trigger":
		b.handleCardJSON(ctx, raw, handler)
	}
}

func (b *Bot) handleReceiveMessage(ctx context.Context, raw json.RawMessage, handler func(context.Context, platform.Inbound, platform.Replier)) {
	var ev feishuMessageEvent
	if json.Unmarshal(raw, &ev) != nil {
		return
	}
	if ev.Sender.SenderType != "" && ev.Sender.SenderType != "user" {
		return
	}
	msg := ev.Message
	if msg.ChatID == "" || msg.MessageID == "" {
		return
	}
	if b.markSeen("msg:" + msg.MessageID) {
		return
	}
	uid := b.pickUserID(ev.Sender.SenderID)
	if uid == "" || (b.botOpenID != "" && ev.Sender.SenderID.OpenID == b.botOpenID) {
		return
	}

	isGroup := msg.ChatType != "p2p"
	var topicThreadID string
	if isGroup && strings.TrimSpace(msg.ThreadID) != "" {
		if r := strings.TrimSpace(msg.RootID); r != "" {
			topicThreadID = r
		} else {
			topicThreadID = strings.TrimSpace(msg.MessageID)
		}
		b.rememberMessageThread(msg.MessageID, topicThreadID)
	}

	in := platform.Inbound{
		Platform:  platform.Feishu,
		ChatID:    msg.ChatID,
		ThreadID:  topicThreadID,
		MessageID: msg.MessageID,
		UserID:    uid,
		IsGroup:   isGroup,
	}

	var mentions []string
	mentionMap := make(map[string]feishuMention, len(msg.Mentions))
	for _, m := range msg.Mentions {
		mentionMap[m.Key] = m
		if m.ID.OpenID != "" {
			mentions = append(mentions, m.ID.OpenID)
		}
		if m.Name != "" {
			mentions = append(mentions, m.Name)
		}
	}
	in.Mentions = mentions

	switch msg.MessageType {
	case "text":
		var content struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(msg.Content), &content) == nil {
			in.Text = b.cleanFeishuText(content.Text, mentionMap)
		}
	case "post":
		txt, imgKeys := extractPostContent(msg.Content)
		in.Text = b.cleanFeishuText(txt, mentionMap)
		for _, ik := range imgKeys {
			if len(in.Images) >= platform.MaxImages {
				in.Skipped = true
				continue
			}
			in.Images = append(in.Images, platform.Image{
				MIME: "image/png",
				Name: ik + ".png",
				Load: b.resourceLoader(msg.MessageID, ik, "image", true),
			})
		}
	case "image":
		var content struct {
			ImageKey string `json:"image_key"`
		}
		if json.Unmarshal([]byte(msg.Content), &content) == nil && content.ImageKey != "" {
			in.Images = append(in.Images, platform.Image{
				MIME: "image/png",
				Name: content.ImageKey + ".png",
				Load: b.resourceLoader(msg.MessageID, content.ImageKey, "image", true),
			})
		}
	case "audio":
		var content struct {
			FileKey string `json:"file_key"`
		}
		if json.Unmarshal([]byte(msg.Content), &content) == nil && content.FileKey != "" {
			in.Voices = append(in.Voices, platform.Attachment{
				MIME: "audio/ogg",
				Name: content.FileKey + ".opus",
				Load: b.resourceLoader(msg.MessageID, content.FileKey, "file", false),
			})
		}
	case "file", "media":
		var content struct {
			FileKey  string `json:"file_key"`
			FileName string `json:"file_name"`
		}
		if json.Unmarshal([]byte(msg.Content), &content) == nil && content.FileKey != "" {
			name := strings.TrimSpace(content.FileName)
			if name == "" {
				name = content.FileKey
			}
			if imgMIME := platform.ImageMIMEByName(name); imgMIME != "" {
				in.Images = append(in.Images, platform.Image{
					MIME: imgMIME,
					Name: name,
					Load: b.resourceLoader(msg.MessageID, content.FileKey, "file", true),
				})
			} else if platform.IsVoiceMIME("", name) {
				in.Voices = append(in.Voices, platform.Attachment{
					MIME: "audio/ogg",
					Name: name,
					Load: b.resourceLoader(msg.MessageID, content.FileKey, "file", false),
				})
			} else {
				in.Files = append(in.Files, platform.Attachment{
					Name: name,
					Load: b.resourceLoader(msg.MessageID, content.FileKey, "file", false),
				})
			}
		}
	default:
		in.Skipped = true
	}

	if msg.ParentID != "" {
		in.ReplyToText = b.fetchMessageText(ctx, msg.ParentID)
	}

	in.TextMessage = in.Text != "" || len(in.Images) > 0 || len(in.Files) > 0 || len(in.Voices) > 0
	handler(ctx, in, &messageReplier{Bot: b, replyToID: msg.MessageID, inThread: topicThreadID != ""})
}

func (b *Bot) cleanFeishuText(raw string, mentions map[string]feishuMention) string {
	s := raw
	for key, m := range mentions {
		isSelf := (b.botOpenID != "" && m.ID.OpenID == b.botOpenID) ||
			(b.botName != "" && strings.EqualFold(m.Name, b.botName))
		if isSelf {
			s = strings.ReplaceAll(s, key, "")
		} else if m.Name != "" {
			s = strings.ReplaceAll(s, key, "@"+m.Name)
		}
	}
	return strings.TrimSpace(s)
}

func extractPostContent(raw string) (string, []string) {
	var parsed map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &parsed) != nil {
		return "", nil
	}
	type postBody struct {
		Title   string `json:"title"`
		Content [][]struct {
			Tag      string `json:"tag"`
			Text     string `json:"text"`
			Href     string `json:"href"`
			UserName string `json:"user_name"`
			ImageKey string `json:"image_key"`
		} `json:"content"`
	}
	var body postBody
	if _, hasContent := parsed["content"]; hasContent {
		_ = json.Unmarshal([]byte(raw), &body)
	} else {
		for _, locKey := range []string{"zh_cn", "en_us", "ja_jp"} {
			if sub, ok := parsed[locKey]; ok {
				if json.Unmarshal(sub, &body) == nil && len(body.Content) > 0 {
					break
				}
			}
		}
		if len(body.Content) == 0 {
			for _, sub := range parsed {
				if json.Unmarshal(sub, &body) == nil && len(body.Content) > 0 {
					break
				}
			}
		}
	}

	var lines []string
	if t := strings.TrimSpace(body.Title); t != "" {
		lines = append(lines, t)
	}
	var imgs []string
	for _, para := range body.Content {
		var line strings.Builder
		for _, el := range para {
			switch el.Tag {
			case "text":
				line.WriteString(el.Text)
			case "a":
				if el.Href != "" {
					line.WriteString(el.Href)
				} else {
					line.WriteString(el.Text)
				}
			case "at":
				if el.UserName != "" {
					line.WriteString("@" + el.UserName)
				}
			case "img":
				if el.ImageKey != "" {
					imgs = append(imgs, el.ImageKey)
				}
			}
		}
		if s := strings.TrimSpace(line.String()); s != "" {
			lines = append(lines, s)
		}
	}
	return strings.Join(lines, "\n"), imgs
}

func (b *Bot) fetchMessageText(ctx context.Context, messageID string) string {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Items []struct {
				MsgType string `json:"msg_type"`
				Body    struct {
					Content string `json:"content"`
				} `json:"body"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := b.apiJSON(ctx, http.MethodGet, "/open-apis/im/v1/messages/"+url.PathEscape(messageID), nil, &resp); err != nil || resp.Code != 0 || len(resp.Data.Items) == 0 {
		return ""
	}
	item := resp.Data.Items[0]
	switch item.MsgType {
	case "text":
		var c struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(item.Body.Content), &c) == nil {
			return strings.TrimSpace(c.Text)
		}
	case "post":
		txt, _ := extractPostContent(item.Body.Content)
		return txt
	case "interactive":
		return extractInteractiveCardText(item.Body.Content)
	}
	return ""
}

func extractInteractiveCardText(raw string) string {
	var card struct {
		Elements []json.RawMessage `json:"elements"`
	}
	if json.Unmarshal([]byte(raw), &card) != nil {
		return ""
	}
	var parts []string
	var walk func(items []json.RawMessage)
	walk = func(items []json.RawMessage) {
		for _, item := range items {
			var elem struct {
				Tag     string `json:"tag"`
				Content string `json:"content"`
				Text    *struct {
					Content string `json:"content"`
				} `json:"text"`
				Elements []json.RawMessage `json:"elements"`
			}
			if json.Unmarshal(item, &elem) != nil {
				continue
			}
			if elem.Content != "" {
				parts = append(parts, strings.TrimSpace(elem.Content))
			} else if elem.Text != nil && elem.Text.Content != "" {
				parts = append(parts, strings.TrimSpace(elem.Text.Content))
			}
			if len(elem.Elements) > 0 {
				walk(elem.Elements)
			}
		}
	}
	walk(card.Elements)
	return strings.Join(parts, "\n")
}

func (b *Bot) handleCardJSON(ctx context.Context, raw []byte, handler func(context.Context, platform.Inbound, platform.Replier)) {
	// Supports both v2 `card.action.trigger` event envelope and v1 direct card callback JSON.
	var payload struct {
		OpenID        string `json:"open_id"`
		UserID        string `json:"user_id"`
		OpenChatID    string `json:"open_chat_id"`
		OpenMessageID string `json:"open_message_id"`
		Action        struct {
			Value map[string]any `json:"value"`
		} `json:"action"`
		Event *struct {
			Operator struct {
				OpenID  string `json:"open_id"`
				UserID  string `json:"user_id"`
				UnionID string `json:"union_id"`
			} `json:"operator"`
			Action struct {
				Value map[string]any `json:"value"`
			} `json:"action"`
			Context struct {
				OpenChatID    string `json:"open_chat_id"`
				OpenMessageID string `json:"open_message_id"`
			} `json:"context"`
		} `json:"event"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return
	}

	var (
		uid   string
		chat  string
		msgID string
		val   map[string]any
	)
	if payload.Event != nil {
		uid = b.pickUserID(feishuUserID{
			OpenID:  payload.Event.Operator.OpenID,
			UserID:  payload.Event.Operator.UserID,
			UnionID: payload.Event.Operator.UnionID,
		})
		chat = strings.TrimSpace(payload.Event.Context.OpenChatID)
		msgID = strings.TrimSpace(payload.Event.Context.OpenMessageID)
		val = payload.Event.Action.Value
	} else {
		uid = b.pickUserID(feishuUserID{
			OpenID: payload.OpenID,
			UserID: payload.UserID,
		})
		chat = strings.TrimSpace(payload.OpenChatID)
		msgID = strings.TrimSpace(payload.OpenMessageID)
		val = payload.Action.Value
	}
	if uid == "" || val == nil {
		return
	}
	cmd, _ := val["command"].(string)
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return
	}
	if chat == "" {
		chat = uid
	}
	isGroup := false
	baseChat, _ := platform.SplitScopedChatID(chat)
	if strings.HasPrefix(baseChat, "oc_") {
		if isDM, err := b.IsDMChannel(ctx, baseChat); err == nil {
			isGroup = !isDM
		}
	}
	var cardThreadID string
	if isGroup && msgID != "" {
		cardThreadID = b.lookupMessageThread(msgID)
	}
	var out platform.Replier = b
	if cardThreadID != "" {
		out = &messageReplier{Bot: b, replyToID: cardThreadID, inThread: true}
	}
	handler(ctx, platform.Inbound{
		Platform:          platform.Feishu,
		ChatID:            baseChat,
		ThreadID:          cardThreadID,
		MessageID:         msgID,
		UserID:            uid,
		Text:              cmd,
		TextMessage:       true,
		IsGroup:           isGroup,
		DirectBotCallback: true,
	}, out)
}

func (b *Bot) resourceLoader(messageID, fileKey, resType string, isImage bool) func(context.Context) ([]byte, error) {
	return func(ctx context.Context) ([]byte, error) {
		tok, err := b.tenantToken(ctx)
		if err != nil {
			return nil, b.sanitizeErr(err)
		}
		endpoint := fmt.Sprintf("%s/open-apis/im/v1/messages/%s/resources/%s?type=%s",
			b.baseURL, url.PathEscape(messageID), url.PathEscape(fileKey), url.QueryEscape(resType))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, errors.New("feishu resource request invalid")
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := b.http.Do(req)
		if err != nil {
			return nil, b.sanitizeErr(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("feishu resource download http %d", resp.StatusCode)
		}
		if isImage {
			return platform.ReadImage(resp.Body)
		}
		return platform.ReadAttachment(resp.Body)
	}
}

func receiveIDTypeFor(target string) (idType, cleanID string) {
	t := strings.TrimSpace(target)
	switch {
	case strings.HasPrefix(t, "oc_"):
		return "chat_id", t
	case strings.HasPrefix(t, "ou_"):
		return "open_id", t
	case strings.HasPrefix(t, "on_"):
		return "union_id", t
	case strings.HasPrefix(t, "user:"):
		return "user_id", strings.TrimPrefix(t, "user:")
	default:
		return "user_id", t
	}
}

func buildCardContent(text string, rows [][]platform.Button) (string, error) {
	elements := []map[string]any{
		{
			"tag":     "markdown",
			"content": text,
		},
	}
	addedRows := 0
	for _, row := range rows {
		if addedRows >= maxButtonRows {
			break
		}
		var actionsList []map[string]any
		for _, btn := range row {
			if len(actionsList) >= maxButtonsPerRow {
				break
			}
			cmd := strings.TrimSpace(btn.Command)
			label := clipRunes(strings.TrimSpace(btn.Label), maxButtonLabelRune)
			if cmd == "" || label == "" {
				continue
			}
			btnType := "default"
			switch btn.Style {
			case platform.ButtonPrimary, platform.ButtonSuccess:
				btnType = "primary"
			case platform.ButtonDanger:
				btnType = "danger"
			}
			actionsList = append(actionsList, map[string]any{
				"tag":  "button",
				"type": btnType,
				"text": map[string]any{
					"tag":     "plain_text",
					"content": label,
				},
				"value": map[string]string{
					"command": cmd,
				},
			})
		}
		if len(actionsList) > 0 {
			elements = append(elements, map[string]any{
				"tag":     "action",
				"actions": actionsList,
			})
			addedRows++
		}
	}
	card := map[string]any{
		"config": map[string]any{
			"wide_screen_mode": true,
		},
		"elements": elements,
	}
	raw, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func clipRunes(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	r := []rune(s)
	return string(r[:limit-1]) + "…"
}

// Send posts Markdown card messages (splitting long replies) to a Feishu chat or user.
func (b *Bot) Send(ctx context.Context, chatID, text string) error {
	return b.sendChunks(ctx, chatID, "", text, nil)
}

// SendWithButtons posts a Feishu interactive Markdown card with clickable action buttons.
func (b *Bot) SendWithButtons(ctx context.Context, chatID, text string, rows [][]platform.Button) error {
	return b.sendChunks(ctx, chatID, "", text, rows)
}

func (b *Bot) sendChunks(ctx context.Context, chatID, replyTo, text string, rows [][]platform.Button) error {
	return b.sendChunksInThread(ctx, chatID, replyTo, false, text, rows)
}

func (b *Bot) sendChunksInThread(ctx context.Context, chatID, replyTo string, inThread bool, text string, rows [][]platform.Button) error {
	chunks := platform.Split(text, chunkLimit)
	if len(chunks) == 0 {
		chunks = []string{" "}
	}
	for i, chunk := range chunks {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var chunkRows [][]platform.Button
		if i == len(chunks)-1 {
			chunkRows = rows
		}
		cardStr, err := buildCardContent(chunk, chunkRows)
		if err != nil {
			return err
		}
		quote := ""
		if i == 0 || inThread {
			quote = replyTo
		}
		if _, err := b.sendRawMessageWithThread(ctx, chatID, quote, inThread, "interactive", cardStr); err != nil {
			// Fallback to plain text if interactive cards are disabled on the app.
			plainBytes, _ := json.Marshal(map[string]string{"text": chunk})
			if _, plainErr := b.sendRawMessageWithThread(ctx, chatID, quote, inThread, "text", string(plainBytes)); plainErr != nil {
				return err
			}
		}
	}
	return nil
}

func (b *Bot) rememberMessageThread(messageID, rootThreadID string) {
	messageID = strings.TrimSpace(messageID)
	rootThreadID = strings.TrimSpace(rootThreadID)
	if messageID == "" || rootThreadID == "" {
		return
	}
	b.threadMu.Lock()
	defer b.threadMu.Unlock()
	if b.msgThreads == nil {
		b.msgThreads = make(map[string]string, dedupCap)
	}
	if _, exists := b.msgThreads[messageID]; !exists {
		if len(b.msgRing) >= dedupCap*2 {
			evict := b.msgRing[0]
			b.msgRing = b.msgRing[1:]
			delete(b.msgThreads, evict)
		}
		b.msgRing = append(b.msgRing, messageID)
	}
	b.msgThreads[messageID] = rootThreadID
}

func (b *Bot) lookupMessageThread(messageID string) string {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return ""
	}
	b.threadMu.RLock()
	defer b.threadMu.RUnlock()
	return b.msgThreads[messageID]
}

func (b *Bot) sendRawMessage(ctx context.Context, chatID, replyTo, msgType, content string) (string, error) {
	return b.sendRawMessageWithThread(ctx, chatID, replyTo, false, msgType, content)
}

func (b *Bot) sendRawMessageWithThread(ctx context.Context, chatID, replyTo string, replyInThread bool, msgType, content string) (string, error) {
	baseChatID, scopedThread := platform.SplitScopedChatID(chatID)
	if scopedThread != "" {
		replyInThread = true
		if replyTo == "" {
			replyTo = scopedThread
		}
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			MessageID string `json:"message_id"`
		} `json:"data"`
	}
	if replyTo != "" {
		payload := map[string]any{
			"msg_type": msgType,
			"content":  content,
		}
		if replyInThread {
			payload["reply_in_thread"] = true
		}
		err := b.apiJSON(ctx, http.MethodPost, "/open-apis/im/v1/messages/"+url.PathEscape(replyTo)+"/reply", payload, &resp)
		if err == nil && resp.Code == 0 {
			if scopedThread != "" {
				b.rememberMessageThread(resp.Data.MessageID, scopedThread)
			} else if replyInThread {
				if root := b.lookupMessageThread(replyTo); root != "" {
					b.rememberMessageThread(resp.Data.MessageID, root)
				} else {
					b.rememberMessageThread(resp.Data.MessageID, replyTo)
				}
			}
			return resp.Data.MessageID, nil
		}
	}
	idType, cleanID := receiveIDTypeFor(baseChatID)
	path := "/open-apis/im/v1/messages?receive_id_type=" + url.QueryEscape(idType)
	err := b.apiJSON(ctx, http.MethodPost, path, map[string]any{
		"receive_id": cleanID,
		"msg_type":   msgType,
		"content":    content,
	}, &resp)
	if err != nil {
		return "", b.sanitizeErr(err)
	}
	if resp.Code != 0 {
		return "", fmt.Errorf("feishu send message code=%d msg=%s", resp.Code, resp.Msg)
	}
	return resp.Data.MessageID, nil
}

func (b *Bot) patchCardMessage(ctx context.Context, messageID, text string) error {
	cardStr, err := buildCardContent(text, nil)
	if err != nil {
		return err
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	err = b.apiJSON(ctx, http.MethodPatch, "/open-apis/im/v1/messages/"+url.PathEscape(messageID), map[string]any{
		"content": cardStr,
	}, &resp)
	if err != nil {
		return b.sanitizeErr(err)
	}
	if resp.Code != 0 {
		return fmt.Errorf("feishu patch message code=%d msg=%s", resp.Code, resp.Msg)
	}
	return nil
}

func (b *Bot) deleteMessage(ctx context.Context, messageID string) error {
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	err := b.apiJSON(ctx, http.MethodDelete, "/open-apis/im/v1/messages/"+url.PathEscape(messageID), nil, &resp)
	if err != nil {
		return b.sanitizeErr(err)
	}
	if resp.Code != 0 {
		return fmt.Errorf("feishu delete message code=%d msg=%s", resp.Code, resp.Msg)
	}
	return nil
}

// MarkReceived adds a lightweight 👀 (EYES) reaction on accepted inbound messages.
func (b *Bot) MarkReceived(ctx context.Context, in platform.Inbound) error {
	if in.MessageID == "" {
		return nil
	}
	return b.addReaction(ctx, in.MessageID, "EYES")
}

// React adds an emoji reaction on the user's Feishu message.
func (b *Bot) React(ctx context.Context, in platform.Inbound, emoji string) error {
	if in.MessageID == "" {
		return nil
	}
	code := feishuEmojiType(emoji)
	if code == "" {
		return &actions.ToolError{Msg: "飞书暂不支持这个表情符号。"}
	}
	return b.addReaction(ctx, in.MessageID, code)
}

func (b *Bot) addReaction(ctx context.Context, messageID, emojiType string) error {
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	err := b.apiJSON(ctx, http.MethodPost, "/open-apis/im/v1/messages/"+url.PathEscape(messageID)+"/reactions", map[string]any{
		"reaction_type": map[string]string{"emoji_type": emojiType},
	}, &resp)
	if err != nil {
		return b.sanitizeErr(err)
	}
	if resp.Code != 0 {
		return fmt.Errorf("feishu add reaction code=%d msg=%s", resp.Code, resp.Msg)
	}
	return nil
}

var unicodeToFeishuEmoji = map[string]string{
	"👍": "THUMBSUP", "👎": "THUMBSDOWN", "👀": "EYES", "❤️": "HEART", "❤": "HEART",
	"🎉": "PARTY", "✅": "DONE", "❌": "CROSSMARK", "🔥": "FIRE",
	"😂": "LAUGH", "😄": "SMILE", "😊": "BLUSH", "🤔": "THINKING",
	"🚀": "ROCKET", "👏": "APPLAUSE", "🙏": "THANKS", "💡": "IDEA",
	"👌": "OK", "💯": "HUNDRED", "✨": "GLITTER", "🤝": "HANDSHAKE",
}

func feishuEmojiType(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if mapped, ok := unicodeToFeishuEmoji[s]; ok {
		return mapped
	}
	for _, r := range s {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			continue
		}
		return ""
	}
	return strings.ToUpper(s)
}

// StartProgress posts an editable Feishu interactive card message.
func (b *Bot) StartProgress(ctx context.Context, in platform.Inbound, text string) (platform.ProgressHandle, error) {
	return b.startProgressWithReply(ctx, in.ChatID, "", text)
}

func (b *Bot) startProgressWithReply(ctx context.Context, chatID, replyTo, text string) (platform.ProgressHandle, error) {
	return b.startProgressWithThread(ctx, chatID, replyTo, false, text)
}

func (b *Bot) startProgressWithThread(ctx context.Context, chatID, replyTo string, inThread bool, text string) (platform.ProgressHandle, error) {
	cardStr, err := buildCardContent(text, nil)
	if err != nil {
		return nil, err
	}
	msgID, err := b.sendRawMessageWithThread(ctx, chatID, replyTo, inThread, "interactive", cardStr)
	if err != nil {
		return nil, err
	}
	return &progressHandle{bot: b, chatID: chatID, replyTo: replyTo, inThread: inThread, messageID: msgID}, nil
}

type progressHandle struct {
	bot       *Bot
	chatID    string
	replyTo   string
	inThread  bool
	messageID string
}

func (h *progressHandle) Update(ctx context.Context, text string) error {
	chunks := platform.Split(text, chunkLimit)
	first := text
	if len(chunks) > 0 {
		first = chunks[0]
	}
	return h.bot.patchCardMessage(ctx, h.messageID, first)
}

func (h *progressHandle) Finish(ctx context.Context, text string) error {
	chunks := platform.Split(text, chunkLimit)
	if len(chunks) == 0 {
		return h.Delete(ctx)
	}
	if err := h.bot.patchCardMessage(ctx, h.messageID, chunks[0]); err != nil {
		return h.bot.sendChunksInThread(ctx, h.chatID, h.replyTo, h.inThread, text, nil)
	}
	for _, rest := range chunks[1:] {
		if err := h.bot.sendChunksInThread(ctx, h.chatID, h.replyTo, h.inThread, rest, nil); err != nil {
			return err
		}
	}
	return nil
}

func (h *progressHandle) Delete(ctx context.Context) error {
	return h.bot.deleteMessage(ctx, h.messageID)
}

// SendFile uploads an image, audio clip, or document to Feishu and sends it to the target chat.
func (b *Bot) SendFile(ctx context.Context, chatID, replyTo string, f platform.OutFile) error {
	return b.sendFileWithThread(ctx, chatID, replyTo, false, f)
}

func (b *Bot) sendFileWithThread(ctx context.Context, chatID, replyTo string, inThread bool, f platform.OutFile) error {
	rc, size, err := f.Open()
	if err != nil {
		return err
	}
	data, readErr := io.ReadAll(io.LimitReader(rc, fileLimitBytes+1))
	_ = rc.Close()
	if readErr != nil {
		return readErr
	}
	if int64(len(data)) > fileLimitBytes || size > fileLimitBytes {
		return platform.ErrFileTooLarge
	}
	name := strings.TrimSpace(f.Name)
	if name == "" {
		name = "attachment.bin"
	}

	if platform.ImageMIMEByName(name) != "" {
		imgKey, upErr := b.uploadImage(ctx, name, data)
		if upErr != nil {
			return upErr
		}
		content, _ := json.Marshal(map[string]string{"image_key": imgKey})
		if _, err := b.sendRawMessageWithThread(ctx, chatID, replyTo, inThread, "image", string(content)); err != nil {
			return err
		}
		if capText := strings.TrimSpace(f.Caption); capText != "" {
			_ = b.sendChunksInThread(ctx, chatID, replyTo, inThread, capText, nil)
		}
		return nil
	}

	fileType := feishuFileType(name)
	fileKey, upErr := b.uploadFile(ctx, name, fileType, data)
	if upErr != nil {
		return upErr
	}
	msgType := "file"
	if fileType == "opus" {
		msgType = "audio"
	}
	content, _ := json.Marshal(map[string]string{"file_key": fileKey})
	if _, err := b.sendRawMessageWithThread(ctx, chatID, replyTo, inThread, msgType, string(content)); err != nil {
		return err
	}
	if capText := strings.TrimSpace(f.Caption); capText != "" {
		_ = b.sendChunksInThread(ctx, chatID, replyTo, inThread, capText, nil)
	}
	return nil
}

func feishuFileType(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".opus":
		return "opus"
	case ".mp4":
		return "mp4"
	case ".pdf":
		return "pdf"
	case ".doc", ".docx":
		return "doc"
	case ".xls", ".xlsx":
		return "xls"
	case ".ppt", ".pptx":
		return "ppt"
	default:
		return "stream"
	}
}

func (b *Bot) uploadImage(ctx context.Context, name string, data []byte) (string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("image_type", "message")
	fw, err := mw.CreateFormFile("image", name)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(data); err != nil {
		return "", err
	}
	_ = mw.Close()

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			ImageKey string `json:"image_key"`
		} `json:"data"`
	}
	if err := b.apiMultipart(ctx, "/open-apis/im/v1/images", mw.FormDataContentType(), &buf, &resp); err != nil {
		return "", b.sanitizeErr(err)
	}
	if resp.Code != 0 || resp.Data.ImageKey == "" {
		return "", fmt.Errorf("feishu upload image code=%d msg=%s", resp.Code, resp.Msg)
	}
	return resp.Data.ImageKey, nil
}

func (b *Bot) uploadFile(ctx context.Context, name, fileType string, data []byte) (string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("file_type", fileType)
	_ = mw.WriteField("file_name", name)
	fw, err := mw.CreateFormFile("file", name)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(data); err != nil {
		return "", err
	}
	_ = mw.Close()

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			FileKey string `json:"file_key"`
		} `json:"data"`
	}
	if err := b.apiMultipart(ctx, "/open-apis/im/v1/files", mw.FormDataContentType(), &buf, &resp); err != nil {
		return "", b.sanitizeErr(err)
	}
	if resp.Code != 0 || resp.Data.FileKey == "" {
		return "", fmt.Errorf("feishu upload file code=%d msg=%s", resp.Code, resp.Msg)
	}
	return resp.Data.FileKey, nil
}

// OpenDM resolves a direct-message target identifier for a Feishu user (`ou_...`, `on_...`, or `user_id`).
func (b *Bot) OpenDM(_ context.Context, userID string) (string, error) {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return "", errors.New("empty feishu user id")
	}
	return uid, nil
}

// IsDMChannel reports whether chatID refers to a 1:1 Feishu private conversation.
func (b *Bot) IsDMChannel(ctx context.Context, chatID string) (bool, error) {
	baseID, threadID := platform.SplitScopedChatID(chatID)
	if baseID == "" {
		return false, nil
	}
	if threadID != "" {
		return false, nil
	}
	id := baseID
	if strings.HasPrefix(id, "ou_") || strings.HasPrefix(id, "on_") || strings.HasPrefix(id, "user:") {
		return true, nil
	}
	if !strings.HasPrefix(id, "oc_") {
		return true, nil
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			ChatMode string `json:"chat_mode"`
		} `json:"data"`
	}
	if err := b.apiJSON(ctx, http.MethodGet, "/open-apis/im/v1/chats/"+url.PathEscape(id), nil, &resp); err != nil {
		return false, b.sanitizeErr(err)
	}
	if resp.Code != 0 {
		return false, fmt.Errorf("feishu get chat code=%d msg=%s", resp.Code, resp.Msg)
	}
	return resp.Data.ChatMode == "p2p", nil
}

// ListChannels lists Feishu group chats that the bot belongs to, filtered by allowedGroupIDs when provided.
func (b *Bot) ListChannels(ctx context.Context, allowedGroupIDs []string) ([]platform.ChannelInfo, error) {
	if b == nil {
		return nil, nil
	}
	allowAll := false
	allowedSet := make(map[string]bool)
	for _, raw := range allowedGroupIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if id == "*" {
			allowAll = true
			continue
		}
		base, _ := platform.SplitScopedChatID(id)
		allowedSet[base] = true
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Items []struct {
				ChatID string `json:"chat_id"`
				Name   string `json:"name"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := b.apiJSON(ctx, http.MethodGet, "/open-apis/im/v1/chats?page_size=50", nil, &resp); err != nil {
		return nil, b.sanitizeErr(err)
	}
	if resp.Code != 0 {
		return nil, fmt.Errorf("feishu list chats code=%d msg=%s", resp.Code, resp.Msg)
	}
	var out []platform.ChannelInfo
	for _, item := range resp.Data.Items {
		id := strings.TrimSpace(item.ChatID)
		if id == "" {
			continue
		}
		if !allowAll && len(allowedSet) > 0 && !allowedSet[id] {
			continue
		}
		out = append(out, platform.ChannelInfo{
			Platform:  platform.Feishu,
			ChatID:    id,
			ChatTitle: strings.TrimSpace(item.Name),
		})
	}
	return out, nil
}

func (b *Bot) apiJSON(ctx context.Context, method, path string, payload any, out any) error {
	tok, err := b.tenantToken(ctx)
	if err != nil {
		return err
	}
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("feishu %s %s http %d", method, path, resp.StatusCode)
	}
	if out != nil {
		return json.Unmarshal(rawResp, out)
	}
	return nil
}

func (b *Bot) apiMultipart(ctx context.Context, path, contentType string, body io.Reader, out any) error {
	tok, err := b.tenantToken(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", contentType)
	resp, err := b.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("feishu POST %s http %d", path, resp.StatusCode)
	}
	if out != nil {
		return json.Unmarshal(rawResp, out)
	}
	return nil
}

// messageReplier quotes the triggering Feishu message on direct turn replies while providing
// Bot as the durable AsyncReplier for background push deliveries.
type messageReplier struct {
	*Bot
	replyToID string
	inThread  bool
}

func (r *messageReplier) Send(ctx context.Context, chatID, text string) error {
	return r.Bot.sendChunksInThread(ctx, chatID, r.replyToID, r.inThread, text, nil)
}

func (r *messageReplier) SendWithButtons(ctx context.Context, chatID, text string, rows [][]platform.Button) error {
	return r.Bot.sendChunksInThread(ctx, chatID, r.replyToID, r.inThread, text, rows)
}

func (r *messageReplier) StartProgress(ctx context.Context, in platform.Inbound, text string) (platform.ProgressHandle, error) {
	return r.Bot.startProgressWithThread(ctx, in.ChatID, r.replyToID, r.inThread, text)
}

func (r *messageReplier) SendFile(ctx context.Context, chatID, replyTo string, f platform.OutFile) error {
	if replyTo == "" {
		replyTo = r.replyToID
	}
	return r.Bot.sendFileWithThread(ctx, chatID, replyTo, r.inThread, f)
}

func (r *messageReplier) AsyncReplier() platform.Replier {
	return r.Bot
}
