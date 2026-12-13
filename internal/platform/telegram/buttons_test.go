package telegram

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/rshun/agent-bot/internal/platform"
)

func TestBuildInlineMarkupAndCallbackHandling(t *testing.T) {
	rows := [][]platform.Button{
		{
			{Label: "✓ gpt-5.4", Command: "/model gpt-5.4", Style: platform.ButtonSuccess},
			{Label: "o3", Command: "/model o3", Style: platform.ButtonSecondary},
			{Label: "too-long", Command: "/" + strings.Repeat("x", 70)}, // skipped (>64 bytes)
		},
	}
	markup := buildInlineMarkup(rows)
	if markup == "" {
		t.Fatal("expected non-empty inline_keyboard JSON")
	}
	var parsed tgInlineMarkup
	if err := json.Unmarshal([]byte(markup), &parsed); err != nil {
		t.Fatalf("unmarshal markup: %v", err)
	}
	if len(parsed.InlineKeyboard) != 1 || len(parsed.InlineKeyboard[0]) != 2 {
		t.Fatalf("unexpected keyboard layout: %#v", parsed.InlineKeyboard)
	}
	if parsed.InlineKeyboard[0][0].CallbackData != "/model gpt-5.4" {
		t.Fatalf("unexpected callback_data: %#v", parsed.InlineKeyboard[0][0])
	}

	var calls []progressCall
	bot := progressBot(t, &calls, func(method string, _ int) string {
		if method == "answerCallbackQuery" {
			return `{"ok":true,"result":true}`
		}
		return ""
	})

	reply := &messageReply{Bot: bot, messageID: 55}
	if err := reply.SendWithButtons(context.Background(), "1001", "选择模型", rows); err != nil {
		t.Fatalf("SendWithButtons: %v", err)
	}
	if len(calls) != 1 || calls[0].method != "sendMessage" || calls[0].form["reply_markup"] != markup {
		t.Fatalf("unexpected sendMessage calls: %#v", calls)
	}

	var gotInbound platform.Inbound
	bot.handleCallback(context.Background(), &tgbotapi.CallbackQuery{
		ID:   "cb-1",
		From: &tgbotapi.User{ID: 42},
		Message: &tgbotapi.Message{
			MessageID: 88,
			Chat:      &tgbotapi.Chat{ID: 1001, Type: "private"},
		},
		Data: "/model o3",
	}, func(_ context.Context, in platform.Inbound, _ platform.Replier) {
		gotInbound = in
	})

	if len(calls) != 2 || calls[1].method != "answerCallbackQuery" || calls[1].form["callback_query_id"] != "cb-1" {
		t.Fatalf("expected answerCallbackQuery call, got %#v", calls)
	}
	if gotInbound.Platform != platform.Telegram || gotInbound.ChatID != "1001" || gotInbound.UserID != "42" || gotInbound.Text != "/model o3" || !gotInbound.TextMessage {
		t.Fatalf("unexpected callback inbound: %#v", gotInbound)
	}
}

func TestCallbackReplyEditWithButtonsAndListChannels(t *testing.T) {
	var calls []progressCall
	bot := progressBot(t, &calls, func(method string, _ int) string {
		switch method {
		case "answerCallbackQuery":
			return `{"ok":true,"result":true}`
		case "editMessageText":
			return `{"ok":true,"result":{"message_id":99}}`
		case "getChat":
			return `{"ok":true,"result":{"id":-1001,"type":"supergroup","title":"核心工作群"}}`
		}
		return ""
	})
	bot.topics = newTopicTracker()
	bot.topics.ingestUpdatesJSON([]byte(`{
		"ok":true,
		"result":[{
			"message":{
				"message_id":12,
				"message_thread_id":42,
				"is_topic_message":true,
				"chat":{"id":-1001,"is_forum":true},
				"forum_topic_created":{"name":"技术"}
			}
		}]
	}`))

	var gotOut platform.Replier
	var gotIn platform.Inbound
	bot.handleCallback(context.Background(), &tgbotapi.CallbackQuery{
		ID:   "cb-edit",
		From: &tgbotapi.User{ID: 7},
		Message: &tgbotapi.Message{
			MessageID: 99,
			Chat:      &tgbotapi.Chat{ID: -1001, Type: "supergroup", Title: "核心工作群"},
		},
		Data: "/task goal 1 t abcdef12 1",
	}, func(_ context.Context, in platform.Inbound, out platform.Replier) {
		gotIn = in
		gotOut = out
	})
	if gotIn.ChatTitle != "核心工作群" || !gotIn.DirectBotCallback {
		t.Fatalf("unexpected callback inbound: %#v", gotIn)
	}
	editor, ok := gotOut.(platform.ButtonEditor)
	if !ok {
		t.Fatalf("expected callbackReply to implement platform.ButtonEditor, got %T", gotOut)
	}
	if err := editor.EditWithButtons(context.Background(), "-1001", "更新面板", [][]platform.Button{
		{{Label: "✅ TG 私聊", Command: "/task goal 1 t 12345678 1"}},
	}); err != nil {
		t.Fatalf("EditWithButtons: %v", err)
	}
	// Passing nil rows clears inline_keyboard cleanly.
	if err := editor.EditWithButtons(context.Background(), "-1001", "已完成", nil); err != nil {
		t.Fatalf("EditWithButtons(clear): %v", err)
	}

	last := calls[len(calls)-1]
	if last.method != "editMessageText" || last.form["reply_markup"] != `{"inline_keyboard":[]}` {
		t.Fatalf("expected cleared inline_keyboard on done, got %#v", last)
	}

	chs, err := bot.ListChannels(context.Background(), []string{"-1001", "*"})
	if err != nil {
		t.Fatalf("ListChannels: %v", err)
	}
	if len(chs) != 2 {
		t.Fatalf("expected group + topic in ListChannels, got %#v", chs)
	}
	if chs[0].ChatTitle != "核心工作群" || chs[1].TopicName != "技术" || chs[1].ThreadID != "42" {
		t.Fatalf("unexpected ListChannels entries: %#v", chs)
	}
}
