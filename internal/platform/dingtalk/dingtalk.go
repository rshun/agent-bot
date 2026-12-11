package dingtalk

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
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/rshun/agent-bot/internal/platform"
)

const (
	defaultAPIBase  = "https://api.dingtalk.com"
	defaultOAPIBase = "https://oapi.dingtalk.com"
	chunkLimit      = 3800
	fileLimitBytes  = 20 << 20 // 20 MB (DingTalk media/upload cap)
	dedupCap        = 512

	topicBotMessages  = "/v1.0/im/bot/messages/get"
	topicCardCallback = "/v1.0/card/instances/callback"
)

type cachedWebhook struct {
	url       string
	expiresAt time.Time
}

// Bot connects to DingTalk via outbound Stream Mode (WebSocket, no public IP required)
// and delivers Markdown replies, clickable dtmd:// action buttons, and uploaded files
// via sessionWebhook and DingTalk Robot OpenAPI.
type Bot struct {
	clientID     string
	clientSecret string
	robotCode    string
	apiBase      string
	oapiBase     string
	http         *http.Client
	dialer       *websocket.Dialer

	preferredUsers map[string]struct{}

	idMu          sync.RWMutex
	chatbotUserID string

	tokenMu     sync.Mutex
	accessToken string
	tokenExp    time.Time

	whMu     sync.RWMutex
	webhooks map[string]cachedWebhook

	dedupMu   sync.Mutex
	dedupRing []string
	dedupSet  map[string]struct{}
}

// Options configures optional overrides for DingTalk.
type Options struct {
	RobotCode      string
	APIBaseURL     string
	OAPIBaseURL    string
	HTTPClient     *http.Client
	Dialer         *websocket.Dialer
	PreferredUsers map[string]struct{}
}

// New creates a DingTalk Stream Mode bot and verifies OAuth2 app credentials.
func New(clientID, clientSecret, robotCode string, preferredUsers map[string]struct{}) (*Bot, error) {
	return NewWithOptions(clientID, clientSecret, Options{
		RobotCode:      robotCode,
		PreferredUsers: preferredUsers,
	})
}

// NewWithOptions creates a DingTalk Stream Mode bot with custom transport options.
func NewWithOptions(clientID, clientSecret string, opts Options) (*Bot, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	if clientID == "" || clientSecret == "" {
		return nil, errors.New("dingtalk client_id and client_secret are required")
	}
	robotCode := strings.TrimSpace(opts.RobotCode)
	if robotCode == "" {
		robotCode = clientID
	}
	apiBase := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBase == "" {
		apiBase = defaultAPIBase
	}
	oapiBase := strings.TrimRight(strings.TrimSpace(opts.OAPIBaseURL), "/")
	if oapiBase == "" {
		oapiBase = defaultOAPIBase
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
		clientID:       clientID,
		clientSecret:   clientSecret,
		robotCode:      robotCode,
		apiBase:        apiBase,
		oapiBase:       oapiBase,
		http:           hc,
		dialer:         dialer,
		preferredUsers: pref,
		webhooks:       make(map[string]cachedWebhook),
		dedupSet:       make(map[string]struct{}, dedupCap),
	}
	if _, err := b.token(context.Background()); err != nil {
		return nil, b.sanitizeErr(err)
	}
	return b, nil
}

func (b *Bot) Username() string { return b.robotCode }

func (b *Bot) UserID() string {
	b.idMu.RLock()
	defer b.idMu.RUnlock()
	if b.chatbotUserID != "" {
		return b.chatbotUserID
	}
	return b.robotCode
}

func (b *Bot) setChatbotUserID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	b.idMu.Lock()
	b.chatbotUserID = id
	b.idMu.Unlock()
}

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
	if b.clientSecret != "" {
		msg = strings.ReplaceAll(msg, b.clientSecret, "****")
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

func (b *Bot) token(ctx context.Context) (string, error) {
	b.tokenMu.Lock()
	defer b.tokenMu.Unlock()
	if b.accessToken != "" && time.Now().Before(b.tokenExp) {
		return b.accessToken, nil
	}
	payload, _ := json.Marshal(map[string]string{
		"appKey":    b.clientID,
		"appSecret": b.clientSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.apiBase+"/v1.0/oauth2/accessToken", bytes.NewReader(payload))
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
		AccessToken string `json:"accessToken"`
		ExpireIn    int64  `json:"expireIn"`
		Code        string `json:"code"`
		Message     string `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&res); err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || res.AccessToken == "" {
		return "", fmt.Errorf("dingtalk accessToken http=%d code=%s msg=%s", resp.StatusCode, res.Code, res.Message)
	}
	ttl := time.Duration(res.ExpireIn) * time.Second
	if ttl > 3*time.Minute {
		ttl -= 2 * time.Minute
	} else if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	b.accessToken = res.AccessToken
	b.tokenExp = time.Now().Add(ttl)
	return b.accessToken, nil
}

func (b *Bot) rememberWebhook(chatID, whURL string, expiredMillis int64) {
	chatID = strings.TrimSpace(chatID)
	whURL = strings.TrimSpace(whURL)
	if chatID == "" || whURL == "" {
		return
	}
	exp := time.Now().Add(25 * time.Minute)
	if expiredMillis > 0 {
		if parsed := time.UnixMilli(expiredMillis); parsed.After(time.Now()) {
			exp = parsed.Add(-30 * time.Second)
		}
	}
	b.whMu.Lock()
	b.webhooks[chatID] = cachedWebhook{url: whURL, expiresAt: exp}
	b.whMu.Unlock()
}

func (b *Bot) activeWebhook(chatID string) string {
	b.whMu.RLock()
	wh, ok := b.webhooks[strings.TrimSpace(chatID)]
	b.whMu.RUnlock()
	if !ok || wh.url == "" || time.Now().After(wh.expiresAt) {
		return ""
	}
	return wh.url
}

func (b *Bot) openStreamGateway(ctx context.Context) (string, error) {
	reqBody := map[string]any{
		"clientId":     b.clientID,
		"clientSecret": b.clientSecret,
		"subscriptions": []map[string]string{
			{"type": "EVENT", "topic": "*"},
			{"type": "CALLBACK", "topic": topicBotMessages},
			{"type": "CALLBACK", "topic": topicCardCallback},
		},
		"ua": "agent-bot",
	}
	raw, _ := json.Marshal(reqBody)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.apiBase+"/v1.0/gateway/connections/open", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Accept", "application/json")
	resp, err := b.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var res struct {
		Endpoint string `json:"endpoint"`
		Ticket   string `json:"ticket"`
		Code     string `json:"code"`
		Message  string `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&res); err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || strings.TrimSpace(res.Endpoint) == "" || strings.TrimSpace(res.Ticket) == "" {
		return "", fmt.Errorf("dingtalk gateway open http=%d code=%s msg=%s", resp.StatusCode, res.Code, res.Message)
	}
	sep := "?"
	if strings.Contains(res.Endpoint, "?") {
		sep = "&"
	}
	return strings.TrimSpace(res.Endpoint) + sep + "ticket=" + url.QueryEscape(strings.TrimSpace(res.Ticket)), nil
}

// Run maintains a DingTalk Stream WebSocket connection until ctx is cancelled.
func (b *Bot) Run(ctx context.Context, handler func(context.Context, platform.Inbound, platform.Replier)) error {
	backoff := 2 * time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cleanRefresh, err := b.runOnce(ctx, handler)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if cleanRefresh {
			backoff = 2 * time.Second
			continue
		}
		if err != nil {
			slog.Warn("dingtalk stream disconnected; reconnecting", "err", b.sanitizeErr(err), "retry_in", backoff)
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

type streamFrame struct {
	SpecVersion string            `json:"specVersion"`
	Type        string            `json:"type"`
	Headers     map[string]string `json:"headers"`
	Data        string            `json:"data"`
}

type streamAck struct {
	Code    int               `json:"code"`
	Headers map[string]string `json:"headers"`
	Message string            `json:"message"`
	Data    string            `json:"data"`
}

func (b *Bot) runOnce(ctx context.Context, handler func(context.Context, platform.Inbound, platform.Replier)) (cleanRefresh bool, err error) {
	wsURL, err := b.openStreamGateway(ctx)
	if err != nil {
		return false, err
	}
	conn, _, err := b.dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return false, err
	}
	defer conn.Close()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	var writeMu sync.Mutex
	sendAck := func(msgID, data string) {
		if msgID == "" {
			return
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_ = conn.WriteJSON(streamAck{
			Code: 200,
			Headers: map[string]string{
				"contentType": "application/json",
				"messageId":   msgID,
			},
			Message: "OK",
			Data:    data,
		})
	}

	for {
		_, raw, readErr := conn.ReadMessage()
		if readErr != nil {
			return false, readErr
		}
		var frame streamFrame
		if json.Unmarshal(raw, &frame) != nil {
			continue
		}
		msgID := frame.Headers["messageId"]
		topic := frame.Headers["topic"]

		switch strings.ToUpper(strings.TrimSpace(frame.Type)) {
		case "SYSTEM":
			switch strings.ToLower(strings.TrimSpace(topic)) {
			case "ping":
				sendAck(msgID, frame.Data)
			case "disconnect":
				sendAck(msgID, `{"status":"ok"}`)
				return true, nil
			default:
				sendAck(msgID, `{"status":"ok"}`)
			}
		case "CALLBACK":
			sendAck(msgID, `{"response":null}`)
			switch topic {
			case topicBotMessages:
				b.handleBotMessage(ctx, frame.Data, handler)
			case topicCardCallback:
				b.handleCardCallback(ctx, frame.Data, handler)
			}
		case "EVENT":
			sendAck(msgID, `{"status":"SUCCESS"}`)
		}
	}
}

type dingBotMessage struct {
	MsgID                     string `json:"msgId"`
	MsgType                   string `json:"msgtype"`
	ConversationID            string `json:"conversationId"`
	ConversationType          string `json:"conversationType"` // "1" = DM, "2" = Group
	ChatbotUserID             string `json:"chatbotUserId"`
	RobotCode                 string `json:"robotCode"`
	SenderID                  string `json:"senderId"`
	SenderStaffID             string `json:"senderStaffId"`
	SenderNick                string `json:"senderNick"`
	SessionWebhook            string `json:"sessionWebhook"`
	SessionWebhookExpiredTime int64  `json:"sessionWebhookExpiredTime"`
	IsInAtList                bool   `json:"isInAtList"`
	AtUsers                   []struct {
		DingtalkID string `json:"dingtalkId"`
		StaffID    string `json:"staffId"`
	} `json:"atUsers"`
	Text struct {
		Content string `json:"content"`
	} `json:"text"`
	Content struct {
		DownloadCode string `json:"downloadCode"`
		FileName     string `json:"fileName"`
		Recognition  string `json:"recognition"`
		RichText     []struct {
			Text                string `json:"text"`
			DownloadCode        string `json:"downloadCode"`
			PictureDownloadCode string `json:"pictureDownloadCode"`
			Type                string `json:"type"`
		} `json:"richText"`
	} `json:"content"`
}

func (b *Bot) pickUserID(staffID, senderID string) string {
	candidates := []string{
		strings.TrimSpace(staffID),
		strings.TrimSpace(senderID),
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

func (b *Bot) handleBotMessage(ctx context.Context, rawData string, handler func(context.Context, platform.Inbound, platform.Replier)) {
	var msg dingBotMessage
	if json.Unmarshal([]byte(rawData), &msg) != nil {
		return
	}
	if msg.MsgID != "" && b.markSeen("msg:"+msg.MsgID) {
		return
	}
	if msg.ChatbotUserID != "" {
		b.setChatbotUserID(msg.ChatbotUserID)
	}
	uid := b.pickUserID(msg.SenderStaffID, msg.SenderID)
	if uid == "" {
		return
	}

	isGroup := msg.ConversationType == "2"
	var chatID string
	if isGroup {
		chatID = strings.TrimSpace(msg.ConversationID)
	} else {
		chatID = "dm:" + uid
	}
	if chatID == "" {
		return
	}
	b.rememberWebhook(chatID, msg.SessionWebhook, msg.SessionWebhookExpiredTime)

	var mentions []string
	seenMention := make(map[string]bool)
	addMention := func(m string) {
		m = strings.TrimSpace(m)
		if m != "" && !seenMention[m] {
			seenMention[m] = true
			mentions = append(mentions, m)
		}
	}
	if msg.IsInAtList {
		addMention(b.UserID())
		addMention(b.Username())
	}
	for _, u := range msg.AtUsers {
		addMention(u.DingtalkID)
		addMention(u.StaffID)
	}

	robotCode := strings.TrimSpace(msg.RobotCode)
	if robotCode == "" {
		robotCode = b.robotCode
	}

	in := platform.Inbound{
		Platform:   platform.DingTalk,
		ChatID:     chatID,
		MessageID:  msg.MsgID,
		UserID:     uid,
		SenderName: strings.TrimSpace(msg.SenderNick),
		IsGroup:    isGroup,
		Mentions:   mentions,
	}

	switch strings.ToLower(strings.TrimSpace(msg.MsgType)) {
	case "text":
		in.Text = strings.TrimSpace(msg.Text.Content)
	case "picture":
		if dc := strings.TrimSpace(msg.Content.DownloadCode); dc != "" {
			in.Images = append(in.Images, platform.Image{
				MIME: "image/jpeg",
				Name: "image.jpg",
				Load: b.downloadCodeLoader(dc, robotCode, true),
			})
		}
	case "audio":
		if dc := strings.TrimSpace(msg.Content.DownloadCode); dc != "" {
			in.Voices = append(in.Voices, platform.Attachment{
				MIME: "audio/ogg",
				Name: "voice.ogg",
				Load: b.downloadCodeLoader(dc, robotCode, false),
			})
		} else if rec := strings.TrimSpace(msg.Content.Recognition); rec != "" {
			in.Text = rec
		}
	case "file", "video":
		if dc := strings.TrimSpace(msg.Content.DownloadCode); dc != "" {
			name := strings.TrimSpace(msg.Content.FileName)
			if name == "" {
				name = "attachment.bin"
			}
			if imgMIME := platform.ImageMIMEByName(name); imgMIME != "" {
				in.Images = append(in.Images, platform.Image{
					MIME: imgMIME,
					Name: name,
					Load: b.downloadCodeLoader(dc, robotCode, true),
				})
			} else if platform.IsVoiceMIME("", name) {
				in.Voices = append(in.Voices, platform.Attachment{
					MIME: "audio/ogg",
					Name: name,
					Load: b.downloadCodeLoader(dc, robotCode, false),
				})
			} else {
				in.Files = append(in.Files, platform.Attachment{
					Name: name,
					Load: b.downloadCodeLoader(dc, robotCode, false),
				})
			}
		}
	case "richtext":
		var parts []string
		for _, rt := range msg.Content.RichText {
			if t := strings.TrimSpace(rt.Text); t != "" {
				parts = append(parts, t)
			}
			picCode := strings.TrimSpace(rt.PictureDownloadCode)
			if picCode == "" && strings.EqualFold(rt.Type, "picture") {
				picCode = strings.TrimSpace(rt.DownloadCode)
			}
			if picCode != "" {
				if len(in.Images) >= platform.MaxImages {
					in.Skipped = true
					continue
				}
				in.Images = append(in.Images, platform.Image{
					MIME: "image/jpeg",
					Name: "richtext.jpg",
					Load: b.downloadCodeLoader(picCode, robotCode, true),
				})
			}
		}
		in.Text = strings.TrimSpace(strings.Join(parts, "\n"))
	default:
		in.Skipped = true
	}

	in.TextMessage = in.Text != "" || len(in.Images) > 0 || len(in.Files) > 0 || len(in.Voices) > 0
	var out platform.Replier = b
	if wh := strings.TrimSpace(msg.SessionWebhook); wh != "" {
		out = &sessionReplier{Bot: b, webhookURL: wh}
	}
	handler(ctx, in, out)
}

func (b *Bot) handleCardCallback(ctx context.Context, rawData string, handler func(context.Context, platform.Inbound, platform.Replier)) {
	var payload struct {
		UserID          string `json:"userId"`
		OpenSpaceID     string `json:"openSpaceId"`
		OutTrackID      string `json:"outTrackId"`
		CardPrivateData struct {
			Params map[string]any `json:"params"`
		} `json:"cardPrivateData"`
	}
	if json.Unmarshal([]byte(rawData), &payload) != nil || strings.TrimSpace(payload.UserID) == "" {
		return
	}
	cmd, _ := payload.CardPrivateData.Params["command"].(string)
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return
	}
	uid := b.pickUserID(payload.UserID, "")
	chatID := "dm:" + uid
	isGroup := false
	// OpenSpaceID format: dtv1.card//IM_GROUP.<cid...>; IM_ROBOT.<uid>
	if idx := strings.Index(payload.OpenSpaceID, "IM_GROUP."); idx >= 0 {
		rest := payload.OpenSpaceID[idx+len("IM_GROUP."):]
		if semi := strings.IndexByte(rest, ';'); semi > 0 {
			rest = rest[:semi]
		}
		if strings.TrimSpace(rest) != "" {
			chatID = strings.TrimSpace(rest)
			isGroup = true
		}
	}
	handler(ctx, platform.Inbound{
		Platform:          platform.DingTalk,
		ChatID:            chatID,
		MessageID:         payload.OutTrackID,
		UserID:            uid,
		Text:              cmd,
		TextMessage:       true,
		IsGroup:           isGroup,
		DirectBotCallback: true,
	}, b)
}

func (b *Bot) downloadCodeLoader(downloadCode, robotCode string, isImage bool) func(context.Context) ([]byte, error) {
	return func(ctx context.Context) ([]byte, error) {
		var res struct {
			DownloadURL string `json:"downloadUrl"`
			Code        string `json:"code"`
			Message     string `json:"message"`
		}
		err := b.apiV1JSON(ctx, "/v1.0/robot/messageFiles/download", map[string]string{
			"downloadCode": downloadCode,
			"robotCode":    robotCode,
		}, &res)
		if err != nil {
			return nil, b.sanitizeErr(err)
		}
		if strings.TrimSpace(res.DownloadURL) == "" {
			return nil, fmt.Errorf("dingtalk downloadUrl empty (code=%s)", res.Code)
		}
		dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(res.DownloadURL), nil)
		if err != nil {
			return nil, errors.New("dingtalk download request invalid")
		}
		resp, err := b.http.Do(dlReq)
		if err != nil {
			return nil, b.sanitizeErr(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("dingtalk media download http %d", resp.StatusCode)
		}
		if isImage {
			return platform.ReadImage(resp.Body)
		}
		return platform.ReadAttachment(resp.Body)
	}
}

// Send posts Markdown text (splitting long outputs cleanly) to a DingTalk DM or group chat.
func (b *Bot) Send(ctx context.Context, chatID, text string) error {
	return b.sendMarkdownWithWebhook(ctx, chatID, "", text)
}

// SendWithButtons renders clickable dtmd://dingtalkclient/sendMessage action links below the Markdown reply
// so interactive commands work natively on DingTalk PC and Mobile without pre-registering card templates.
func (b *Bot) SendWithButtons(ctx context.Context, chatID, text string, rows [][]platform.Button) error {
	return b.sendWithButtonsViaWebhook(ctx, chatID, "", text, rows)
}

func (b *Bot) sendWithButtonsViaWebhook(ctx context.Context, chatID, webhookURL, text string, rows [][]platform.Button) error {
	btnMD := formatDTMDButtons(rows)
	if btnMD == "" {
		return b.sendMarkdownWithWebhook(ctx, chatID, webhookURL, text)
	}
	combined := strings.TrimSpace(text)
	if combined != "" {
		combined += "\n\n---\n" + btnMD
	} else {
		combined = btnMD
	}
	return b.sendMarkdownWithWebhook(ctx, chatID, webhookURL, combined)
}

func formatDTMDButtons(rows [][]platform.Button) string {
	var lineStrs []string
	for _, row := range rows {
		var links []string
		for _, btn := range row {
			cmd := strings.TrimSpace(btn.Command)
			label := strings.TrimSpace(btn.Label)
			if cmd == "" || label == "" {
				continue
			}
			safeLabel := strings.NewReplacer("[", "【", "]", "】").Replace(label)
			encodedCmd := strings.ReplaceAll(url.QueryEscape(cmd), "+", "%20")
			links = append(links, fmt.Sprintf("[%s](dtmd://dingtalkclient/sendMessage?content=%s)", safeLabel, encodedCmd))
		}
		if len(links) > 0 {
			lineStrs = append(lineStrs, strings.Join(links, " · "))
		}
	}
	return strings.Join(lineStrs, "\n\n")
}

func markdownTitle(text string) string {
	for _, line := range strings.Split(text, "\n") {
		clean := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#*- >`"))
		if clean == "" {
			continue
		}
		if utf8.RuneCountInString(clean) > 32 {
			r := []rune(clean)
			return string(r[:32]) + "…"
		}
		return clean
	}
	return "Agent 回复"
}

func (b *Bot) sendMarkdownWithWebhook(ctx context.Context, chatID, explicitWebhook, text string) error {
	baseChatID, _ := platform.SplitScopedChatID(chatID)
	chunks := platform.Split(text, chunkLimit)
	for _, chunk := range chunks {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		title := markdownTitle(chunk)
		wh := strings.TrimSpace(explicitWebhook)
		if wh == "" {
			wh = b.activeWebhook(baseChatID)
		}
		if wh != "" {
			if err := b.postSessionWebhook(ctx, wh, title, chunk); err == nil {
				continue
			}
		}
		paramBytes, _ := json.Marshal(map[string]string{
			"title": title,
			"text":  chunk,
		})
		if err := b.sendRobotMsgKey(ctx, baseChatID, "sampleMarkdown", string(paramBytes)); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bot) postSessionWebhook(ctx context.Context, whURL, title, mdText string) error {
	payload, _ := json.Marshal(map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]string{
			"title": title,
			"text":  mdText,
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, whURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := b.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var res struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("dingtalk sessionWebhook http %d", resp.StatusCode)
	}
	if len(bytes.TrimSpace(raw)) > 0 && json.Unmarshal(raw, &res) == nil && res.ErrCode != 0 {
		return fmt.Errorf("dingtalk sessionWebhook errcode=%d msg=%s", res.ErrCode, res.ErrMsg)
	}
	return nil
}

func (b *Bot) sendRobotMsgKey(ctx context.Context, chatID, msgKey, msgParam string) error {
	target, _ := platform.SplitScopedChatID(chatID)
	if target == "" {
		return errors.New("empty dingtalk chat_id")
	}
	if strings.HasPrefix(target, "cid") {
		err := b.apiV1JSON(ctx, "/v1.0/robot/groupMessages/send", map[string]any{
			"robotCode":          b.robotCode,
			"openConversationId": target,
			"msgKey":             msgKey,
			"msgParam":           msgParam,
		}, nil)
		return b.sanitizeErr(err)
	}
	staffID := strings.TrimPrefix(target, "dm:")
	err := b.apiV1JSON(ctx, "/v1.0/robot/oToMessages/batchSend", map[string]any{
		"robotCode": b.robotCode,
		"userIds":   []string{staffID},
		"msgKey":    msgKey,
		"msgParam":  msgParam,
	}, nil)
	return b.sanitizeErr(err)
}

// SendFile uploads a local file or image via DingTalk OAPI media/upload and delivers it to the chat.
func (b *Bot) SendFile(ctx context.Context, chatID, _ string, f platform.OutFile) error {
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

	isImg := platform.ImageMIMEByName(name) != ""
	mediaType := "file"
	if isImg {
		mediaType = "image"
	}
	mediaID, err := b.uploadMedia(ctx, mediaType, name, data)
	if err != nil {
		return err
	}

	if isImg {
		param, _ := json.Marshal(map[string]string{"photoURL": mediaID})
		if err := b.sendRobotMsgKey(ctx, chatID, "sampleImageMsg", string(param)); err != nil {
			return err
		}
	} else {
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
		if ext == "" {
			ext = "bin"
		}
		param, _ := json.Marshal(map[string]string{
			"mediaId":  mediaID,
			"fileName": name,
			"fileType": ext,
		})
		if err := b.sendRobotMsgKey(ctx, chatID, "sampleFile", string(param)); err != nil {
			return err
		}
	}
	if capText := strings.TrimSpace(f.Caption); capText != "" {
		_ = b.Send(ctx, chatID, capText)
	}
	return nil
}

func (b *Bot) uploadMedia(ctx context.Context, mediaType, name string, data []byte) (string, error) {
	tok, err := b.token(ctx)
	if err != nil {
		return "", b.sanitizeErr(err)
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("media", name)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(data); err != nil {
		return "", err
	}
	_ = mw.Close()

	endpoint := fmt.Sprintf("%s/media/upload?access_token=%s&type=%s",
		b.oapiBase, url.QueryEscape(tok), url.QueryEscape(mediaType))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
	if err != nil {
		return "", errors.New("dingtalk media upload request invalid")
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := b.http.Do(req)
	if err != nil {
		return "", b.sanitizeErr(err)
	}
	defer resp.Body.Close()
	var res struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
		MediaID string `json:"media_id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&res); err != nil {
		return "", err
	}
	if res.ErrCode != 0 || res.MediaID == "" {
		return "", fmt.Errorf("dingtalk media/upload errcode=%d msg=%s", res.ErrCode, res.ErrMsg)
	}
	return res.MediaID, nil
}

// OpenDM resolves the canonical direct-message chat identifier (`dm:<staffId>`) for a DingTalk user.
func (b *Bot) OpenDM(_ context.Context, userID string) (string, error) {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return "", errors.New("empty dingtalk user id")
	}
	if strings.HasPrefix(uid, "dm:") {
		return uid, nil
	}
	return "dm:" + uid, nil
}

// IsDMChannel reports whether chatID refers to a 1:1 DingTalk private chat rather than a group (`cid...`).
func (b *Bot) IsDMChannel(_ context.Context, chatID string) (bool, error) {
	id, threadID := platform.SplitScopedChatID(chatID)
	if id == "" {
		return false, nil
	}
	if threadID != "" || strings.HasPrefix(id, "cid") {
		return false, nil
	}
	return true, nil
}

func (b *Bot) apiV1JSON(ctx context.Context, path string, payload any, out any) error {
	tok, err := b.token(ctx)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.apiBase+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("x-acs-dingtalk-access-token", tok)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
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
		return fmt.Errorf("dingtalk %s http %d: %s", path, resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}
	if out != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		return json.Unmarshal(rawResp, out)
	}
	return nil
}

// sessionReplier uses the inbound turn's DingTalk sessionWebhook for low-latency replies while
// returning Bot (OpenAPI fallback) as its durable AsyncReplier for background/scheduled deliveries.
type sessionReplier struct {
	*Bot
	webhookURL string
}

func (r *sessionReplier) Send(ctx context.Context, chatID, text string) error {
	return r.Bot.sendMarkdownWithWebhook(ctx, chatID, r.webhookURL, text)
}

func (r *sessionReplier) SendWithButtons(ctx context.Context, chatID, text string, rows [][]platform.Button) error {
	return r.Bot.sendWithButtonsViaWebhook(ctx, chatID, r.webhookURL, text, rows)
}

func (r *sessionReplier) AsyncReplier() platform.Replier {
	return r.Bot
}
