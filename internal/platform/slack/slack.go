package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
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
	defaultAPIBase     = "https://slack.com/api"
	chunkLimit         = 3800
	blockTextLimit     = 2800
	fileLimitBytes     = 50 << 20 // 50 MB
	maxButtonRows      = 5
	maxButtonsPerRow   = 5
	maxButtonLabelRune = 70
	dedupCap           = 512
)

var (
	reSlackMention = regexp.MustCompile(`<@([A-Z0-9]+)(?:\|[^>]+)?>`)
	reSlackLink    = regexp.MustCompile(`<(https?://[^|>]+)\|([^>]+)>`)
	reSlackBareURL = regexp.MustCompile(`<(https?://[^>]+)>`)
)

// Bot connects to Slack via Socket Mode (outbound WebSocket, no public IP required)
// and delivers messages, interactive Block Kit buttons, reactions, progress updates, and files via Slack Web API.
type Bot struct {
	botToken string
	appToken string
	baseURL  string
	http     *http.Client
	dialer   *websocket.Dialer

	userID   string
	username string

	dedupMu   sync.Mutex
	dedupRing []string
	dedupSet  map[string]struct{}
}

// Options configures optional overrides (primarily for testing).
type Options struct {
	BaseURL    string
	HTTPClient *http.Client
	Dialer     *websocket.Dialer
}

// New creates a Slack Socket Mode bot and verifies credentials via auth.test.
func New(botToken, appToken string) (*Bot, error) {
	return NewWithOptions(botToken, appToken, Options{})
}

// NewWithOptions creates a Slack Socket Mode bot with custom HTTP/WebSocket options.
func NewWithOptions(botToken, appToken string, opts Options) (*Bot, error) {
	botToken = strings.TrimSpace(botToken)
	appToken = strings.TrimSpace(appToken)
	if botToken == "" || appToken == "" {
		return nil, errors.New("slack bot token and app token are required")
	}
	base := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if base == "" {
		base = defaultAPIBase
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	dialer := opts.Dialer
	if dialer == nil {
		dialer = websocket.DefaultDialer
	}
	b := &Bot{
		botToken: botToken,
		appToken: appToken,
		baseURL:  base,
		http:     hc,
		dialer:   dialer,
		dedupSet: make(map[string]struct{}, dedupCap),
	}
	var authResp struct {
		OK     bool   `json:"ok"`
		Error  string `json:"error"`
		UserID string `json:"user_id"`
		User   string `json:"user"`
	}
	if err := b.apiJSON(context.Background(), b.botToken, "auth.test", nil, &authResp); err != nil {
		return nil, b.sanitizeErr(err)
	}
	if !authResp.OK {
		return nil, fmt.Errorf("slack auth.test: %s", authResp.Error)
	}
	b.userID = strings.TrimSpace(authResp.UserID)
	b.username = strings.TrimSpace(authResp.User)
	return b, nil
}

func (b *Bot) Username() string { return b.username }
func (b *Bot) UserID() string   { return b.userID }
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
	if b.botToken != "" {
		msg = strings.ReplaceAll(msg, b.botToken, "xoxb-****")
	}
	if b.appToken != "" {
		msg = strings.ReplaceAll(msg, b.appToken, "xapp-****")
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

// Run maintains a Slack Socket Mode WebSocket connection until ctx is cancelled.
func (b *Bot) Run(ctx context.Context, handler func(context.Context, platform.Inbound, platform.Replier)) error {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cleanRefresh, err := b.runOnce(ctx, handler)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if cleanRefresh {
			backoff = time.Second
			continue
		}
		if err != nil {
			slog.Warn("slack socket mode disconnected; reconnecting", "err", b.sanitizeErr(err), "retry_in", backoff)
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

func (b *Bot) openSocketURL(ctx context.Context) (string, error) {
	var resp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		URL   string `json:"url"`
	}
	if err := b.apiJSON(ctx, b.appToken, "apps.connections.open", map[string]any{}, &resp); err != nil {
		return "", err
	}
	if !resp.OK || strings.TrimSpace(resp.URL) == "" {
		if resp.Error != "" {
			return "", fmt.Errorf("apps.connections.open: %s", resp.Error)
		}
		return "", errors.New("apps.connections.open returned empty url")
	}
	return strings.TrimSpace(resp.URL), nil
}

type socketEnvelope struct {
	EnvelopeID string          `json:"envelope_id"`
	Type       string          `json:"type"`
	Reason     string          `json:"reason,omitempty"`
	Payload    json.RawMessage `json:"payload"`
}

func (b *Bot) runOnce(ctx context.Context, handler func(context.Context, platform.Inbound, platform.Replier)) (cleanRefresh bool, err error) {
	wsURL, err := b.openSocketURL(ctx)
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
	ack := func(envelopeID string) {
		if envelopeID == "" {
			return
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_ = conn.WriteJSON(map[string]string{"envelope_id": envelopeID})
	}

	for {
		_, raw, readErr := conn.ReadMessage()
		if readErr != nil {
			return false, readErr
		}
		var env socketEnvelope
		if json.Unmarshal(raw, &env) != nil {
			continue
		}
		if env.EnvelopeID != "" {
			ack(env.EnvelopeID)
		}
		switch env.Type {
		case "hello":
			// Connected cleanly.
		case "disconnect":
			return true, nil
		case "events_api":
			b.handleEventPayload(ctx, env.Payload, handler)
		case "interactive":
			b.handleInteractivePayload(ctx, env.Payload, handler)
		case "slash_commands":
			b.handleSlashPayload(ctx, env.Payload, handler)
		}
	}
}

type slackFile struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Mimetype           string `json:"mimetype"`
	Size               int64  `json:"size"`
	URLPrivateDownload string `json:"url_private_download"`
	URLPrivate         string `json:"url_private"`
}

type slackEventPayload struct {
	EventID string `json:"event_id"`
	Event   struct {
		Type        string      `json:"type"`
		Subtype     string      `json:"subtype"`
		User        string      `json:"user"`
		Username    string      `json:"username"`
		BotID       string      `json:"bot_id"`
		Channel     string      `json:"channel"`
		ChannelType string      `json:"channel_type"`
		Text        string      `json:"text"`
		TS          string      `json:"ts"`
		ThreadTS    string      `json:"thread_ts"`
		Files       []slackFile `json:"files"`
	} `json:"event"`
}

func (b *Bot) handleEventPayload(ctx context.Context, raw json.RawMessage, handler func(context.Context, platform.Inbound, platform.Replier)) {
	var p slackEventPayload
	if json.Unmarshal(raw, &p) != nil {
		return
	}
	ev := p.Event
	if ev.Type != "message" && ev.Type != "app_mention" {
		return
	}
	if ev.BotID != "" || ev.User == "" || (b.userID != "" && ev.User == b.userID) {
		return
	}
	switch ev.Subtype {
	case "", "file_share", "thread_broadcast":
	default:
		return
	}
	if ev.Channel == "" {
		return
	}
	if ev.TS != "" && b.markSeen(ev.Channel+":"+ev.TS) {
		return
	}

	isGroup := ev.ChannelType != "im" && !strings.HasPrefix(ev.Channel, "D")
	text, mentions := b.normalizeInboundText(ev.Text, ev.Type == "app_mention")

	in := platform.Inbound{
		Platform:   platform.Slack,
		ChatID:     ev.Channel,
		ThreadID:   strings.TrimSpace(ev.ThreadTS),
		MessageID:  ev.TS,
		UserID:     ev.User,
		SenderName: ev.Username,
		Text:       text,
		IsGroup:    isGroup,
		Mentions:   mentions,
	}

	for _, f := range ev.Files {
		dlURL := strings.TrimSpace(f.URLPrivateDownload)
		if dlURL == "" {
			dlURL = strings.TrimSpace(f.URLPrivate)
		}
		if dlURL == "" {
			continue
		}
		name := strings.TrimSpace(f.Name)
		if name == "" {
			name = f.ID
		}
		imgMIME := platform.ImageMIME(f.Mimetype)
		if imgMIME == "" {
			imgMIME = platform.ImageMIMEByName(name)
		}
		if imgMIME != "" {
			if len(in.Images) >= platform.MaxImages {
				in.Skipped = true
				continue
			}
			in.Images = append(in.Images, platform.Image{
				MIME: imgMIME,
				Name: name,
				Size: f.Size,
				Load: b.fileLoader(dlURL, true),
			})
			continue
		}
		if platform.IsVoiceMIME(f.Mimetype, name) {
			if len(in.Voices) >= platform.MaxVoices {
				in.Skipped = true
				continue
			}
			in.Voices = append(in.Voices, platform.Attachment{
				MIME: f.Mimetype,
				Name: name,
				Size: f.Size,
				Load: b.fileLoader(dlURL, false),
			})
			continue
		}
		if len(in.Files) >= platform.MaxFiles {
			in.Skipped = true
			continue
		}
		in.Files = append(in.Files, platform.Attachment{
			MIME: f.Mimetype,
			Name: name,
			Size: f.Size,
			Load: b.fileLoader(dlURL, false),
		})
	}

	in.TextMessage = in.Text != "" || len(in.Images) > 0 || len(in.Files) > 0 || len(in.Voices) > 0
	var out platform.Replier = b
	if ev.ThreadTS != "" {
		out = &threadReplier{Bot: b, threadTS: ev.ThreadTS}
	}
	handler(ctx, in, out)
}

func (b *Bot) normalizeInboundText(raw string, wasAppMention bool) (string, []string) {
	var mentions []string
	seen := make(map[string]bool)
	addMention := func(m string) {
		m = strings.TrimSpace(m)
		if m != "" && !seen[m] {
			seen[m] = true
			mentions = append(mentions, m)
		}
	}
	if wasAppMention && b.userID != "" {
		addMention(b.userID)
		if b.username != "" {
			addMention(b.username)
		}
	}
	for _, sub := range reSlackMention.FindAllStringSubmatch(raw, -1) {
		if len(sub) >= 2 {
			uid := sub[1]
			addMention(uid)
			if b.userID != "" && uid == b.userID && b.username != "" {
				addMention(b.username)
			}
		}
	}

	cleaned := raw
	if b.userID != "" {
		botTagPrefix := "<@" + b.userID + ">"
		trimmed := strings.TrimSpace(cleaned)
		if strings.HasPrefix(trimmed, botTagPrefix) {
			cleaned = strings.TrimSpace(strings.TrimPrefix(trimmed, botTagPrefix))
		}
	}
	cleaned = reSlackLink.ReplaceAllString(cleaned, "$1")
	cleaned = reSlackBareURL.ReplaceAllString(cleaned, "$1")
	cleaned = strings.ReplaceAll(cleaned, "&lt;", "<")
	cleaned = strings.ReplaceAll(cleaned, "&gt;", ">")
	cleaned = strings.ReplaceAll(cleaned, "&amp;", "&")
	return strings.TrimSpace(cleaned), mentions
}

func (b *Bot) handleInteractivePayload(ctx context.Context, raw json.RawMessage, handler func(context.Context, platform.Inbound, platform.Replier)) {
	var payload struct {
		Type string `json:"type"`
		User struct {
			ID       string `json:"id"`
			Username string `json:"username"`
			Name     string `json:"name"`
		} `json:"user"`
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
		Container struct {
			ChannelID string `json:"channel_id"`
			MessageTS string `json:"message_ts"`
			ThreadTS  string `json:"thread_ts"`
		} `json:"container"`
		Message struct {
			TS       string `json:"ts"`
			ThreadTS string `json:"thread_ts"`
		} `json:"message"`
		Actions []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		} `json:"actions"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.User.ID == "" {
		return
	}
	chatID := strings.TrimSpace(payload.Channel.ID)
	if chatID == "" {
		chatID = strings.TrimSpace(payload.Container.ChannelID)
	}
	if chatID == "" {
		return
	}
	msgTS := strings.TrimSpace(payload.Message.TS)
	if msgTS == "" {
		msgTS = strings.TrimSpace(payload.Container.MessageTS)
	}
	threadTS := strings.TrimSpace(payload.Message.ThreadTS)
	if threadTS == "" {
		threadTS = strings.TrimSpace(payload.Container.ThreadTS)
	}
	senderName := strings.TrimSpace(payload.User.Username)
	if senderName == "" {
		senderName = strings.TrimSpace(payload.User.Name)
	}

	var out platform.Replier = b
	if msgTS != "" {
		out = &callbackReplier{Bot: b, threadTS: threadTS, messageTS: msgTS}
	} else if threadTS != "" {
		out = &threadReplier{Bot: b, threadTS: threadTS}
	}
	for _, act := range payload.Actions {
		cmd := strings.TrimSpace(act.Value)
		if cmd == "" {
			continue
		}
		handler(ctx, platform.Inbound{
			Platform:          platform.Slack,
			ChatID:            chatID,
			ThreadID:          threadTS,
			MessageID:         msgTS,
			UserID:            payload.User.ID,
			SenderName:        senderName,
			Text:              cmd,
			TextMessage:       true,
			IsGroup:           !strings.HasPrefix(chatID, "D"),
			DirectBotCallback: true,
		}, out)
	}
}

func (b *Bot) handleSlashPayload(ctx context.Context, raw json.RawMessage, handler func(context.Context, platform.Inbound, platform.Replier)) {
	var payload struct {
		Command   string `json:"command"`
		Text      string `json:"text"`
		UserID    string `json:"user_id"`
		UserName  string `json:"user_name"`
		ChannelID string `json:"channel_id"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.UserID == "" || payload.ChannelID == "" {
		return
	}
	cmd := strings.TrimSpace(payload.Command)
	if !strings.HasPrefix(cmd, "/") {
		cmd = "/" + cmd
	}
	full := cmd
	if extra := strings.TrimSpace(payload.Text); extra != "" {
		full += " " + extra
	}
	handler(ctx, platform.Inbound{
		Platform:          platform.Slack,
		ChatID:            payload.ChannelID,
		UserID:            payload.UserID,
		SenderName:        payload.UserName,
		Text:              full,
		TextMessage:       true,
		IsGroup:           !strings.HasPrefix(payload.ChannelID, "D"),
		DirectBotCallback: true,
	}, b)
}

func (b *Bot) fileLoader(dlURL string, isImage bool) func(context.Context) ([]byte, error) {
	return func(ctx context.Context) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
		if err != nil {
			return nil, errors.New("slack download request invalid")
		}
		req.Header.Set("Authorization", "Bearer "+b.botToken)
		resp, err := b.http.Do(req)
		if err != nil {
			return nil, b.sanitizeErr(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("slack file download http %d", resp.StatusCode)
		}
		if isImage {
			return platform.ReadImage(resp.Body)
		}
		return platform.ReadAttachment(resp.Body)
	}
}

// Send posts text (splitting long outputs cleanly) to a Slack channel or DM.
func (b *Bot) Send(ctx context.Context, chatID, text string) error {
	return b.sendInThread(ctx, chatID, "", text)
}

func (b *Bot) sendInThread(ctx context.Context, chatID, threadTS, text string) error {
	for _, chunk := range platform.Split(text, chunkLimit) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := b.postMessage(ctx, chatID, threadTS, chunk, nil); err != nil {
			return err
		}
	}
	return nil
}

// SendWithButtons posts text with interactive Block Kit action buttons below it.
func (b *Bot) SendWithButtons(ctx context.Context, chatID, text string, rows [][]platform.Button) error {
	return b.sendWithButtonsInThread(ctx, chatID, "", text, rows)
}

func (b *Bot) sendWithButtonsInThread(ctx context.Context, chatID, threadTS, text string, rows [][]platform.Button) error {
	actionBlocks := buildActionBlocks(rows)
	if len(actionBlocks) == 0 {
		return b.sendInThread(ctx, chatID, threadTS, text)
	}
	chunks := platform.Split(text, blockTextLimit)
	if len(chunks) == 0 {
		chunks = []string{" "}
	}
	for i := 0; i < len(chunks)-1; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := b.postMessage(ctx, chatID, threadTS, chunks[i], nil); err != nil {
			return err
		}
	}
	lastChunk := chunks[len(chunks)-1]
	blocks := make([]map[string]any, 0, 1+len(actionBlocks))
	blocks = append(blocks, map[string]any{
		"type": "section",
		"text": map[string]any{
			"type": "mrkdwn",
			"text": lastChunk,
		},
	})
	blocks = append(blocks, actionBlocks...)
	if _, err := b.postMessage(ctx, chatID, threadTS, lastChunk, blocks); err != nil {
		return b.sendInThread(ctx, chatID, threadTS, lastChunk)
	}
	return nil
}

func buildActionBlocks(rows [][]platform.Button) []map[string]any {
	var blocks []map[string]any
	for rIdx, row := range rows {
		if len(blocks) >= maxButtonRows {
			break
		}
		var elems []map[string]any
		for cIdx, btn := range row {
			if len(elems) >= maxButtonsPerRow {
				break
			}
			cmd := strings.TrimSpace(btn.Command)
			label := clipRunes(strings.TrimSpace(btn.Label), maxButtonLabelRune)
			if cmd == "" || label == "" {
				continue
			}
			elem := map[string]any{
				"type": "button",
				"text": map[string]any{
					"type":  "plain_text",
					"text":  label,
					"emoji": true,
				},
				"action_id": fmt.Sprintf("agentbot_%d_%d", rIdx, cIdx),
				"value":     cmd,
			}
			switch btn.Style {
			case platform.ButtonPrimary, platform.ButtonSuccess:
				elem["style"] = "primary"
			case platform.ButtonDanger:
				elem["style"] = "danger"
			}
			elems = append(elems, elem)
		}
		if len(elems) > 0 {
			blocks = append(blocks, map[string]any{
				"type":     "actions",
				"elements": elems,
			})
		}
	}
	return blocks
}

func clipRunes(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	r := []rune(s)
	return string(r[:limit-1]) + "…"
}

func (b *Bot) postMessage(ctx context.Context, chatID, threadTS, text string, blocks []map[string]any) (string, error) {
	baseChatID, scopedThread := platform.SplitScopedChatID(chatID)
	if strings.TrimSpace(threadTS) == "" {
		threadTS = scopedThread
	}
	body := map[string]any{
		"channel": baseChatID,
		"text":    text,
	}
	if threadTS != "" {
		body["thread_ts"] = threadTS
	}
	if len(blocks) > 0 {
		body["blocks"] = blocks
	}
	var resp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		TS    string `json:"ts"`
	}
	if err := b.apiJSON(ctx, b.botToken, "chat.postMessage", body, &resp); err != nil {
		return "", b.sanitizeErr(err)
	}
	if !resp.OK {
		return "", fmt.Errorf("slack chat.postMessage: %s", resp.Error)
	}
	return resp.TS, nil
}

func (b *Bot) updateMessage(ctx context.Context, chatID, ts, text string) error {
	return b.updateMessageWithBlocks(ctx, chatID, ts, text, []any{})
}

func (b *Bot) updateMessageWithBlocks(ctx context.Context, chatID, ts, text string, blocks []any) error {
	baseChatID, _ := platform.SplitScopedChatID(chatID)
	body := map[string]any{
		"channel": baseChatID,
		"ts":      ts,
		"text":    text,
		"blocks":  blocks,
	}
	var resp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := b.apiJSON(ctx, b.botToken, "chat.update", body, &resp); err != nil {
		return b.sanitizeErr(err)
	}
	if !resp.OK {
		return fmt.Errorf("slack chat.update: %s", resp.Error)
	}
	return nil
}

func (b *Bot) updateMessageWithButtons(ctx context.Context, chatID, ts, text string, rows [][]platform.Button) error {
	actionBlocks := buildActionBlocks(rows)
	if len(actionBlocks) == 0 {
		return b.updateMessage(ctx, chatID, ts, text)
	}
	chunks := platform.Split(text, blockTextLimit)
	if len(chunks) != 1 {
		return errors.New("multi-chunk edit requires new message")
	}
	blocks := make([]any, 0, 1+len(actionBlocks))
	blocks = append(blocks, map[string]any{
		"type": "section",
		"text": map[string]any{
			"type": "mrkdwn",
			"text": chunks[0],
		},
	})
	for _, blk := range actionBlocks {
		blocks = append(blocks, blk)
	}
	return b.updateMessageWithBlocks(ctx, chatID, ts, chunks[0], blocks)
}

// ListChannels enumerates Slack channels where the bot is a member, filtered by allowedGroupIDs when provided.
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
	form := url.Values{}
	form.Set("types", "public_channel,private_channel")
	form.Set("exclude_archived", "true")
	form.Set("limit", "100")
	var resp struct {
		OK       bool   `json:"ok"`
		Error    string `json:"error"`
		Channels []struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			IsMember bool   `json:"is_member"`
		} `json:"channels"`
	}
	if err := b.apiForm(ctx, b.botToken, "conversations.list", form, &resp); err != nil {
		return nil, b.sanitizeErr(err)
	}
	if !resp.OK {
		return nil, fmt.Errorf("slack conversations.list: %s", resp.Error)
	}
	var out []platform.ChannelInfo
	for _, ch := range resp.Channels {
		id := strings.TrimSpace(ch.ID)
		if id == "" || !ch.IsMember {
			continue
		}
		if !allowAll && len(allowedSet) > 0 && !allowedSet[id] {
			continue
		}
		out = append(out, platform.ChannelInfo{
			Platform:  platform.Slack,
			ChatID:    id,
			ChatTitle: strings.TrimSpace(ch.Name),
		})
	}
	return out, nil
}

func (b *Bot) deleteMessage(ctx context.Context, chatID, ts string) error {
	baseChatID, _ := platform.SplitScopedChatID(chatID)
	body := map[string]any{
		"channel": baseChatID,
		"ts":      ts,
	}
	var resp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := b.apiJSON(ctx, b.botToken, "chat.delete", body, &resp); err != nil {
		return b.sanitizeErr(err)
	}
	if !resp.OK && resp.Error != "message_not_found" {
		return fmt.Errorf("slack chat.delete: %s", resp.Error)
	}
	return nil
}

// MarkReceived adds a lightweight 👀 (:eyes:) reaction on accepted inbound messages.
func (b *Bot) MarkReceived(ctx context.Context, in platform.Inbound) error {
	if in.ChatID == "" || in.MessageID == "" {
		return nil
	}
	return b.addReaction(ctx, in.ChatID, in.MessageID, "eyes")
}

// React adds an emoji reaction on the user's Slack message.
func (b *Bot) React(ctx context.Context, in platform.Inbound, emoji string) error {
	if in.ChatID == "" || in.MessageID == "" {
		return nil
	}
	name := slackEmojiName(emoji)
	if name == "" {
		return &actions.ToolError{Msg: "不支持这个表情符号。"}
	}
	if err := b.addReaction(ctx, in.ChatID, in.MessageID, name); err != nil {
		if strings.Contains(err.Error(), "invalid_name") {
			return &actions.ToolError{Msg: "Slack 不支持这个表情名称。"}
		}
		return err
	}
	return nil
}

func (b *Bot) addReaction(ctx context.Context, channelID, ts, name string) error {
	baseChannelID, _ := platform.SplitScopedChatID(channelID)
	var resp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	err := b.apiJSON(ctx, b.botToken, "reactions.add", map[string]any{
		"channel":   baseChannelID,
		"timestamp": ts,
		"name":      name,
	}, &resp)
	if err != nil {
		return b.sanitizeErr(err)
	}
	if !resp.OK && resp.Error != "already_reacted" {
		return fmt.Errorf("slack reactions.add: %s", resp.Error)
	}
	return nil
}

var unicodeToSlackEmoji = map[string]string{
	"👍": "+1", "👎": "-1", "👀": "eyes", "❤️": "heart", "❤": "heart",
	"🎉": "tada", "✅": "white_check_mark", "❌": "x", "🔥": "fire",
	"😂": "joy", "😄": "smile", "😊": "blush", "🤔": "thinking_face",
	"🚀": "rocket", "👏": "clap", "🙏": "pray", "💡": "bulb",
	"⚠️": "warning", "⚠": "warning", "👌": "ok_hand", "💯": "100",
	"✨": "sparkles", "🫡": "saluting_face", "🤝": "handshake",
}

func slackEmojiName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if mapped, ok := unicodeToSlackEmoji[s]; ok {
		return mapped
	}
	s = strings.Trim(s, ":")
	if s == "" {
		return ""
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '+' {
			continue
		}
		return ""
	}
	return strings.ToLower(s)
}

// StartProgress posts an editable Slack progress message.
func (b *Bot) StartProgress(ctx context.Context, in platform.Inbound, text string) (platform.ProgressHandle, error) {
	return b.startProgressInThread(ctx, in.ChatID, "", text)
}

func (b *Bot) startProgressInThread(ctx context.Context, chatID, threadTS, text string) (platform.ProgressHandle, error) {
	ts, err := b.postMessage(ctx, chatID, threadTS, text, nil)
	if err != nil {
		return nil, err
	}
	return &progressHandle{bot: b, chatID: chatID, ts: ts, threadTS: threadTS}, nil
}

type progressHandle struct {
	bot      *Bot
	chatID   string
	ts       string
	threadTS string
}

func (h *progressHandle) Update(ctx context.Context, text string) error {
	chunks := platform.Split(text, chunkLimit)
	first := text
	if len(chunks) > 0 {
		first = chunks[0]
	}
	return h.bot.updateMessage(ctx, h.chatID, h.ts, first)
}

func (h *progressHandle) Finish(ctx context.Context, text string) error {
	chunks := platform.Split(text, chunkLimit)
	if len(chunks) == 0 {
		return h.Delete(ctx)
	}
	if err := h.bot.updateMessage(ctx, h.chatID, h.ts, chunks[0]); err != nil {
		return h.bot.sendInThread(ctx, h.chatID, h.threadTS, text)
	}
	for _, rest := range chunks[1:] {
		if _, err := h.bot.postMessage(ctx, h.chatID, h.threadTS, rest, nil); err != nil {
			return err
		}
	}
	return nil
}

func (h *progressHandle) Delete(ctx context.Context) error {
	return h.bot.deleteMessage(ctx, h.chatID, h.ts)
}

// SendFile uploads and shares a file to a Slack channel or DM using Slack's V2 external upload flow.
func (b *Bot) SendFile(ctx context.Context, chatID, replyTo string, f platform.OutFile) error {
	return b.sendFileInThread(ctx, chatID, "", f)
}

func (b *Bot) sendFileInThread(ctx context.Context, chatID, threadTS string, f platform.OutFile) error {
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

	form := url.Values{}
	form.Set("filename", name)
	form.Set("length", strconv.Itoa(len(data)))
	var urlResp struct {
		OK        bool   `json:"ok"`
		Error     string `json:"error"`
		UploadURL string `json:"upload_url"`
		FileID    string `json:"file_id"`
	}
	if err := b.apiForm(ctx, b.botToken, "files.getUploadURLExternal", form, &urlResp); err != nil {
		return b.sanitizeErr(err)
	}
	if !urlResp.OK || urlResp.UploadURL == "" || urlResp.FileID == "" {
		return fmt.Errorf("slack files.getUploadURLExternal: %s", urlResp.Error)
	}

	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, urlResp.UploadURL, bytes.NewReader(data))
	if err != nil {
		return errors.New("slack upload request invalid")
	}
	upReq.Header.Set("Content-Type", "application/octet-stream")
	upResp, err := b.http.Do(upReq)
	if err != nil {
		return b.sanitizeErr(err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(upResp.Body, 4096))
	_ = upResp.Body.Close()
	if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
		return fmt.Errorf("slack upload binary http %d", upResp.StatusCode)
	}

	baseChatID, scopedThread := platform.SplitScopedChatID(chatID)
	if strings.TrimSpace(threadTS) == "" {
		threadTS = scopedThread
	}
	completeBody := map[string]any{
		"files": []map[string]any{
			{"id": urlResp.FileID, "title": name},
		},
		"channel_id": baseChatID,
	}
	if caption := strings.TrimSpace(f.Caption); caption != "" {
		completeBody["initial_comment"] = caption
	}
	if threadTS != "" {
		completeBody["thread_ts"] = threadTS
	}
	var compResp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := b.apiJSON(ctx, b.botToken, "files.completeUploadExternal", completeBody, &compResp); err != nil {
		return b.sanitizeErr(err)
	}
	if !compResp.OK {
		return fmt.Errorf("slack files.completeUploadExternal: %s", compResp.Error)
	}
	return nil
}

// OpenDM opens or resolves a direct-message channel ID (`D...`) for a Slack user ID (`U...`).
func (b *Bot) OpenDM(ctx context.Context, userID string) (string, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return "", errors.New("empty slack user id")
	}
	if strings.HasPrefix(userID, "D") {
		return userID, nil
	}
	var resp struct {
		OK      bool   `json:"ok"`
		Error   string `json:"error"`
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	if err := b.apiJSON(ctx, b.botToken, "conversations.open", map[string]any{"users": userID}, &resp); err != nil {
		return "", b.sanitizeErr(err)
	}
	if !resp.OK || resp.Channel.ID == "" {
		return "", fmt.Errorf("slack conversations.open: %s", resp.Error)
	}
	return resp.Channel.ID, nil
}

// IsDMChannel reports whether chatID is a 1:1 Slack direct-message channel.
func (b *Bot) IsDMChannel(ctx context.Context, chatID string) (bool, error) {
	baseID, threadTS := platform.SplitScopedChatID(chatID)
	if baseID == "" {
		return false, nil
	}
	if threadTS != "" && !strings.HasPrefix(baseID, "D") {
		return false, nil
	}
	chatID = baseID
	if strings.HasPrefix(chatID, "D") {
		return true, nil
	}
	if strings.HasPrefix(chatID, "C") || strings.HasPrefix(chatID, "G") {
		return false, nil
	}
	form := url.Values{}
	form.Set("channel", chatID)
	var resp struct {
		OK      bool   `json:"ok"`
		Error   string `json:"error"`
		Channel struct {
			IsIM bool `json:"is_im"`
		} `json:"channel"`
	}
	if err := b.apiForm(ctx, b.botToken, "conversations.info", form, &resp); err != nil {
		return false, b.sanitizeErr(err)
	}
	if !resp.OK {
		return false, fmt.Errorf("slack conversations.info: %s", resp.Error)
	}
	return resp.Channel.IsIM, nil
}

func (b *Bot) apiJSON(ctx context.Context, token, method string, payload any, out any) error {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+"/"+strings.TrimLeft(method, "/"), body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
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
		return fmt.Errorf("slack %s http %d", method, resp.StatusCode)
	}
	if out != nil {
		return json.Unmarshal(rawResp, out)
	}
	return nil
}

func (b *Bot) apiForm(ctx context.Context, token, method string, form url.Values, out any) error {
	encoded := ""
	if form != nil {
		encoded = form.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+"/"+strings.TrimLeft(method, "/"), strings.NewReader(encoded))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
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
		return fmt.Errorf("slack %s http %d", method, resp.StatusCode)
	}
	if out != nil {
		return json.Unmarshal(rawResp, out)
	}
	return nil
}

// threadReplier keeps replies, buttons, progress updates, and files inside the originating Slack thread.
type threadReplier struct {
	*Bot
	threadTS string
}

func (r *threadReplier) Send(ctx context.Context, chatID, text string) error {
	return r.Bot.sendInThread(ctx, chatID, r.threadTS, text)
}

func (r *threadReplier) SendWithButtons(ctx context.Context, chatID, text string, rows [][]platform.Button) error {
	return r.Bot.sendWithButtonsInThread(ctx, chatID, r.threadTS, text, rows)
}

func (r *threadReplier) StartProgress(ctx context.Context, in platform.Inbound, text string) (platform.ProgressHandle, error) {
	return r.Bot.startProgressInThread(ctx, in.ChatID, r.threadTS, text)
}

func (r *threadReplier) SendFile(ctx context.Context, chatID, _ string, f platform.OutFile) error {
	return r.Bot.sendFileInThread(ctx, chatID, r.threadTS, f)
}

func (r *threadReplier) AsyncReplier() platform.Replier {
	return r
}

type callbackReplier struct {
	*Bot
	threadTS  string
	messageTS string
}

func (r *callbackReplier) Send(ctx context.Context, chatID, text string) error {
	return r.Bot.sendInThread(ctx, chatID, r.threadTS, text)
}

func (r *callbackReplier) SendWithButtons(ctx context.Context, chatID, text string, rows [][]platform.Button) error {
	return r.Bot.sendWithButtonsInThread(ctx, chatID, r.threadTS, text, rows)
}

func (r *callbackReplier) EditWithButtons(ctx context.Context, chatID, text string, rows [][]platform.Button) error {
	return r.Bot.updateMessageWithButtons(ctx, chatID, r.messageTS, text, rows)
}

func (r *callbackReplier) StartProgress(ctx context.Context, in platform.Inbound, text string) (platform.ProgressHandle, error) {
	return r.Bot.startProgressInThread(ctx, in.ChatID, r.threadTS, text)
}

func (r *callbackReplier) SendFile(ctx context.Context, chatID, _ string, f platform.OutFile) error {
	return r.Bot.sendFileInThread(ctx, chatID, r.threadTS, f)
}

func (r *callbackReplier) AsyncReplier() platform.Replier {
	if r.threadTS != "" {
		return &threadReplier{Bot: r.Bot, threadTS: r.threadTS}
	}
	return r.Bot
}
