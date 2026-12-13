package telegram

import (
	"bytes"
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

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

var (
	reBotToken     = regexp.MustCompile(`\bbot\d+:[A-Za-z0-9_-]+`)
	reBareBotToken = regexp.MustCompile(`\b\d{6,}:[A-Za-z0-9_-]{20,}`)
)

func init() {
	_ = tgbotapi.SetLogger(botLogger{})
}

// RedactBotToken masks Telegram bot tokens in URLs and error messages.
func RedactBotToken(text, token string) string {
	if text == "" {
		return ""
	}
	out := text
	if token != "" {
		out = strings.ReplaceAll(out, token, "****")
	}
	out = reBotToken.ReplaceAllString(out, "bot****")
	out = reBareBotToken.ReplaceAllString(out, "****")
	return out
}

func sanitizeErr(err error, token string) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		cp := *urlErr
		cp.URL = RedactBotToken(cp.URL, token)
		cp.Err = sanitizeErr(cp.Err, token)
		return &cp
	}
	msg := err.Error()
	clean := RedactBotToken(msg, token)
	if clean != msg {
		return errors.New(clean)
	}
	return err
}

type safeHTTPClient struct {
	base   tgbotapi.HTTPClient
	token  string
	topics *topicTracker
}

func (c *safeHTTPClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.base.Do(req)
	if err != nil {
		return nil, sanitizeErr(err, c.token)
	}
	if c.topics != nil && req != nil && req.URL != nil && strings.HasSuffix(req.URL.Path, "/getUpdates") && resp != nil && resp.Body != nil {
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		if readErr == nil && len(raw) > 0 {
			c.topics.ingestUpdatesJSON(raw)
		}
	}
	return resp, nil
}

type msgTopicMeta struct {
	threadID  string
	topicName string
}

// topicTracker extracts Bot API 6.3+ forum topic fields (message_thread_id, is_topic_message,
// forum_topic_created.name) directly from getUpdates JSON without upgrading go-telegram-bot-api v5.5.1.
type topicTracker struct {
	mu         sync.RWMutex
	byMsg      map[string]msgTopicMeta
	msgOrder   []string
	topicNames map[string]string
}

const maxTrackedTopicMsgs = 2048

func newTopicTracker() *topicTracker {
	return &topicTracker{
		byMsg:      make(map[string]msgTopicMeta),
		topicNames: make(map[string]string),
	}
}

type rawTGTopicInfo struct {
	Name string `json:"name"`
}

type rawTGMessage struct {
	MessageID       int  `json:"message_id"`
	MessageThreadID int  `json:"message_thread_id"`
	IsTopicMessage  bool `json:"is_topic_message"`
	Chat            *struct {
		ID      int64 `json:"id"`
		IsForum bool  `json:"is_forum"`
	} `json:"chat"`
	ForumTopicCreated *rawTGTopicInfo `json:"forum_topic_created"`
	ForumTopicEdited  *rawTGTopicInfo `json:"forum_topic_edited"`
	ReplyToMessage    *struct {
		ForumTopicCreated *rawTGTopicInfo `json:"forum_topic_created"`
		ForumTopicEdited  *rawTGTopicInfo `json:"forum_topic_edited"`
	} `json:"reply_to_message"`
}

func (t *topicTracker) ingestUpdatesJSON(raw []byte) {
	if t == nil {
		return
	}
	var env struct {
		OK     bool `json:"ok"`
		Result []struct {
			Message       *rawTGMessage `json:"message"`
			CallbackQuery *struct {
				Message *rawTGMessage `json:"message"`
			} `json:"callback_query"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &env) != nil || !env.OK {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, upd := range env.Result {
		if upd.Message != nil {
			t.recordLocked(upd.Message)
		}
		if upd.CallbackQuery != nil && upd.CallbackQuery.Message != nil {
			t.recordLocked(upd.CallbackQuery.Message)
		}
	}
}

func (t *topicTracker) recordLocked(m *rawTGMessage) {
	if m == nil || m.Chat == nil || m.MessageID == 0 || m.MessageThreadID <= 0 {
		return
	}
	isForumTopic := m.IsTopicMessage || m.Chat.IsForum ||
		m.ForumTopicCreated != nil || m.ForumTopicEdited != nil ||
		(m.ReplyToMessage != nil && (m.ReplyToMessage.ForumTopicCreated != nil || m.ReplyToMessage.ForumTopicEdited != nil))
	if !isForumTopic {
		return
	}
	chatStr := strconv.FormatInt(m.Chat.ID, 10)
	threadStr := strconv.Itoa(m.MessageThreadID)
	topicKey := chatStr + ":" + threadStr

	var name string
	switch {
	case m.ForumTopicEdited != nil && strings.TrimSpace(m.ForumTopicEdited.Name) != "":
		name = strings.TrimSpace(m.ForumTopicEdited.Name)
	case m.ForumTopicCreated != nil && strings.TrimSpace(m.ForumTopicCreated.Name) != "":
		name = strings.TrimSpace(m.ForumTopicCreated.Name)
	case m.ReplyToMessage != nil && m.ReplyToMessage.ForumTopicEdited != nil && strings.TrimSpace(m.ReplyToMessage.ForumTopicEdited.Name) != "":
		name = strings.TrimSpace(m.ReplyToMessage.ForumTopicEdited.Name)
	case m.ReplyToMessage != nil && m.ReplyToMessage.ForumTopicCreated != nil && strings.TrimSpace(m.ReplyToMessage.ForumTopicCreated.Name) != "":
		name = strings.TrimSpace(m.ReplyToMessage.ForumTopicCreated.Name)
	}
	if name != "" {
		t.topicNames[topicKey] = name
	} else {
		name = t.topicNames[topicKey]
	}

	msgKey := chatStr + ":" + strconv.Itoa(m.MessageID)
	if _, exists := t.byMsg[msgKey]; !exists {
		if len(t.msgOrder) >= maxTrackedTopicMsgs {
			evict := t.msgOrder[0]
			t.msgOrder = t.msgOrder[1:]
			delete(t.byMsg, evict)
		}
		t.msgOrder = append(t.msgOrder, msgKey)
	}
	t.byMsg[msgKey] = msgTopicMeta{threadID: threadStr, topicName: name}
}

type topicSnapshot struct {
	chatID    string
	threadID  string
	topicName string
}

func (t *topicTracker) snapshot() []topicSnapshot {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	seen := make(map[string]int)
	var out []topicSnapshot
	add := func(chatID, threadID, name string) {
		chatID = strings.TrimSpace(chatID)
		threadID = strings.TrimSpace(threadID)
		name = strings.TrimSpace(name)
		if chatID == "" || threadID == "" {
			return
		}
		key := chatID + ":" + threadID
		if idx, exists := seen[key]; exists {
			if out[idx].topicName == "" && name != "" {
				out[idx].topicName = name
			}
			return
		}
		seen[key] = len(out)
		out = append(out, topicSnapshot{
			chatID:    chatID,
			threadID:  threadID,
			topicName: name,
		})
	}
	for k, name := range t.topicNames {
		if chatID, threadID, ok := strings.Cut(k, ":"); ok {
			add(chatID, threadID, name)
		}
	}
	for msgKey, meta := range t.byMsg {
		if chatID, _, ok := strings.Cut(msgKey, ":"); ok {
			add(chatID, meta.threadID, meta.topicName)
		}
	}
	return out
}

func (t *topicTracker) lookup(chatID int64, messageID int) (threadID, topicName string) {
	if t == nil || messageID == 0 {
		return "", ""
	}
	chatStr := strconv.FormatInt(chatID, 10)
	msgKey := chatStr + ":" + strconv.Itoa(messageID)
	t.mu.RLock()
	defer t.mu.RUnlock()
	meta, ok := t.byMsg[msgKey]
	if !ok {
		return "", ""
	}
	if meta.topicName == "" && meta.threadID != "" {
		meta.topicName = t.topicNames[chatStr+":"+meta.threadID]
	}
	return meta.threadID, meta.topicName
}

type botLogger struct {
	warn func(msg string, args ...any)
}

func (l botLogger) logText(raw string) {
	clean := strings.TrimSpace(RedactBotToken(raw, ""))
	if clean == "" {
		return
	}
	if l.warn != nil {
		l.warn("telegram", "detail", clean)
		return
	}
	slog.Warn("telegram", "detail", clean)
}

func (l botLogger) Println(v ...any) {
	l.logText(fmt.Sprintln(v...))
}

func (l botLogger) Printf(format string, v ...any) {
	l.logText(fmt.Sprintf(format, v...))
}
