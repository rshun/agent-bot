package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/rshun/agent-bot/internal/platform"
)

const chunkLimit = 4000

// Bot receives private Telegram text messages and sends replies.
type Bot struct {
	api    *tgbotapi.BotAPI
	topics *topicTracker
}

func New(token string) (*Bot, error) {
	topics := newTopicTracker()
	client := &safeHTTPClient{
		base:   &http.Client{},
		token:  token,
		topics: topics,
	}
	api, err := tgbotapi.NewBotAPIWithClient(token, tgbotapi.APIEndpoint, client)
	if err != nil {
		return nil, sanitizeErr(err, token)
	}
	api.Debug = false
	return &Bot{api: api, topics: topics}, nil
}

func (b *Bot) Username() string {
	if b == nil || b.api == nil {
		return ""
	}
	return b.api.Self.UserName
}

func (b *Bot) UserID() string {
	if b == nil || b.api == nil || b.api.Self.ID == 0 {
		return ""
	}
	return fmt.Sprintf("%d", b.api.Self.ID)
}

// Run polls until ctx is cancelled. handler should return quickly.
func (b *Bot) Run(ctx context.Context, handler func(context.Context, platform.Inbound, platform.Replier)) error {
	if err := b.registerCommands(); err != nil {
		slog.Warn("telegram register commands failed", "err", sanitizeErr(err, b.api.Token))
	}
	updates := tgbotapi.NewUpdate(0)
	updates.Timeout = 30
	updates.AllowedUpdates = []string{"message", "callback_query"}
	stream := b.api.GetUpdatesChan(updates)
	go func() {
		<-ctx.Done()
		b.api.StopReceivingUpdates()
	}()
	group := newAlbums(ctx, handler)
	defer group.stop()
	for update := range stream {
		if update.CallbackQuery != nil {
			b.handleCallback(ctx, update.CallbackQuery, handler)
			continue
		}
		msg := update.Message
		if msg == nil || msg.From == nil || msg.From.IsBot || msg.Chat == nil {
			continue
		}
		if !isSupportedChatType(msg.Chat.Type) {
			continue
		}
		in := b.inbound(msg)
		if msg.MediaGroupID != "" {
			// Album parts carry the caption on one message only; keep it for the merge even
			// when that part is not a picture.
			in.Text = strings.TrimSpace(msg.Caption)
		}
		group.add(in, msg.MediaGroupID, &messageReply{Bot: b, messageID: msg.MessageID, threadID: in.ThreadID})
	}
	return ctx.Err()
}

func (b *Bot) Send(ctx context.Context, chatID, text string) error {
	return b.sendInThread(ctx, chatID, "", text, 0)
}

// ListChannels inspects known group chats via Telegram getChat and merges any tracked forum topics.
func (b *Bot) ListChannels(ctx context.Context, allowedGroupIDs []string) ([]platform.ChannelInfo, error) {
	if b == nil || b.api == nil {
		return nil, nil
	}
	topics := b.topics.snapshot()
	chatSeen := make(map[string]bool)
	var chatIDs []string
	addChat := func(raw string) {
		base, _ := platform.SplitScopedChatID(raw)
		base = strings.TrimSpace(base)
		if base == "" || base == "*" || chatSeen[base] {
			return
		}
		chatSeen[base] = true
		chatIDs = append(chatIDs, base)
	}
	for _, id := range allowedGroupIDs {
		addChat(id)
	}
	for _, tp := range topics {
		addChat(tp.chatID)
	}
	titles := make(map[string]string, len(chatIDs))
	var out []platform.ChannelInfo
	for _, id := range chatIDs {
		if ctx.Err() != nil {
			break
		}
		resp, err := b.api.MakeRequest("getChat", tgbotapi.Params{"chat_id": id})
		if err != nil {
			continue
		}
		var chat struct {
			Title string `json:"title"`
			Type  string `json:"type"`
		}
		if json.Unmarshal(resp.Result, &chat) != nil {
			continue
		}
		if chat.Type != "" && chat.Type != "group" && chat.Type != "supergroup" {
			continue
		}
		title := strings.TrimSpace(chat.Title)
		titles[id] = title
		out = append(out, platform.ChannelInfo{
			Platform:  platform.Telegram,
			ChatID:    id,
			ChatTitle: title,
		})
	}
	for _, tp := range topics {
		out = append(out, platform.ChannelInfo{
			Platform:  platform.Telegram,
			ChatID:    tp.chatID,
			ThreadID:  tp.threadID,
			ChatTitle: titles[tp.chatID],
			TopicName: tp.topicName,
		})
	}
	return out, nil
}

// messageReply keeps the triggering message with its queued reply.
type messageReply struct {
	*Bot
	messageID int
	threadID  string
}

func (r *messageReply) Send(ctx context.Context, chatID, text string) error {
	return r.Bot.sendInThread(ctx, chatID, r.threadID, text, r.messageID)
}

func (r *messageReply) SendFile(ctx context.Context, chatID, replyTo string, f platform.OutFile) error {
	return r.Bot.sendFileInThread(ctx, chatID, r.threadID, replyTo, f)
}

func (b *Bot) send(ctx context.Context, chatID, text string, messageID int) error {
	return b.sendInThread(ctx, chatID, "", text, messageID)
}

func (b *Bot) sendInThread(ctx context.Context, chatID, threadID, text string, messageID int) error {
	for _, chunk := range platform.Split(text, chunkLimit) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := b.sendOneMarkupInThread(chatID, threadID, chunk, messageID, ""); err != nil {
			return err
		}
	}
	return nil
}

// MarkReceived adds a lightweight 👀 receipt reaction on incoming messages.
func (b *Bot) MarkReceived(ctx context.Context, in platform.Inbound) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if in.MessageID == "" {
		return nil
	}
	baseChatID, _ := platform.SplitScopedChatID(in.ChatID)
	_, err := b.api.MakeRequest("setMessageReaction", tgbotapi.Params{
		"chat_id":    baseChatID,
		"message_id": in.MessageID,
		"reaction":   `[{"type":"emoji","emoji":"👀"}]`,
		"is_big":     "false",
	})
	return err
}

func (b *Bot) registerCommands() error {
	// Best-effort clear any legacy scoped or language-specific command menus (e.g. from @BotFather
	// or a prior bot framework) that would otherwise shadow the default command list in Telegram UI.
	for _, scopeJSON := range []string{
		"",
		`{"type":"all_private_chats"}`,
		`{"type":"all_group_chats"}`,
		`{"type":"all_chat_administrators"}`,
	} {
		for _, lang := range []string{"", "zh", "en"} {
			if scopeJSON == "" && lang == "" {
				continue
			}
			params := tgbotapi.Params{}
			if scopeJSON != "" {
				params["scope"] = scopeJSON
			}
			if lang != "" {
				params["language_code"] = lang
			}
			_, _ = b.api.MakeRequest("deleteMyCommands", params)
		}
	}

	cfg := tgbotapi.NewSetMyCommands(
		tgbotapi.BotCommand{Command: "status", Description: "查看运行状态与 MCP 概览"},
		tgbotapi.BotCommand{Command: "bg", Description: "后台异步运行长耗时任务（跑完自动推送）"},
		tgbotapi.BotCommand{Command: "continue", Description: "继续上一轮未完成或超时的任务"},
		tgbotapi.BotCommand{Command: "stop", Description: "停止当前正在执行的任务"},
		tgbotapi.BotCommand{Command: "new", Description: "归档当前会话并开启新话题"},
		tgbotapi.BotCommand{Command: "sessions", Description: "查看或切换历史会话"},
		tgbotapi.BotCommand{Command: "mcp", Description: "查看、诊断或增删改 MCP 服务"},
		tgbotapi.BotCommand{Command: "memory", Description: "查看或管理永久长期记忆"},
		tgbotapi.BotCommand{Command: "voice", Description: "切换语音对讲与口语外教模式"},
		tgbotapi.BotCommand{Command: "tutor", Description: "开关随身英语口语外教模式"},
		tgbotapi.BotCommand{Command: "group", Description: "管理多 Agent 群聊与接力轮数"},
		tgbotapi.BotCommand{Command: "discuss", Description: "发起多 Agent 圆桌讨论"},
		tgbotapi.BotCommand{Command: "task", Description: "查看或管理定时任务"},
		tgbotapi.BotCommand{Command: "dest", Description: "登记或查看群/话题推送目的地"},
		tgbotapi.BotCommand{Command: "model", Description: "查看或切换模型（支持 all 与 fallback）"},
		tgbotapi.BotCommand{Command: "project", Description: "登记或一键切换项目工作区"},
		tgbotapi.BotCommand{Command: "preset", Description: "切换角色预设（评审/架构/极简/精译/自定义）"},
		tgbotapi.BotCommand{Command: "usage", Description: "查看订阅额度与最近一轮 Token 消耗"},
		tgbotapi.BotCommand{Command: "quota", Description: "查看账号窗口剩余额度"},
		tgbotapi.BotCommand{Command: "dir", Description: "查看或管理可写目录"},
		tgbotapi.BotCommand{Command: "shell", Description: "查看或开关命令执行权限"},
		tgbotapi.BotCommand{Command: "export", Description: "导出当前或历史会话为 Markdown"},
		tgbotapi.BotCommand{Command: "import", Description: "导入同引擎导出的会话 Markdown"},
		tgbotapi.BotCommand{Command: "audit", Description: "查看或导出写文件与命令执行审计记录"},
		tgbotapi.BotCommand{Command: "upgrade", Description: "检查或升级 agent-bot 与底层 CLI"},
		tgbotapi.BotCommand{Command: "reset", Description: "清空当前会话上下文（保留长期记忆）"},
		tgbotapi.BotCommand{Command: "help", Description: "查看使用说明"},
	)
	_, err := b.api.Request(cfg)
	return err
}

func isSupportedChatType(chatType string) bool {
	switch chatType {
	case "private", "group", "supergroup":
		return true
	default:
		return false
	}
}
