package discord

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/rshun/agent-bot/internal/platform"
)

const chunkLimit = 2000

// Bot receives Discord direct messages and the same text commands as Telegram.
type Bot struct {
	session     *discordgo.Session
	userID      string
	username    string
	allowGroups bool

	ctx     context.Context
	handler func(context.Context, platform.Inbound, platform.Replier)
}

func New(token string) (*Bot, error) {
	return NewWithOptions(token, false)
}

func NewWithOptions(token string, allowGroups bool) (*Bot, error) {
	token = strings.TrimSpace(token)
	token = strings.TrimPrefix(token, "Bot ")
	session, err := discordgo.New("Bot " + token)
	if err != nil {
		return nil, err
	}
	// Direct messages include their text without the privileged message-content intent.
	// Guild channels require IntentGuildMessages | IntentMessageContent when group mode is enabled.
	intents := discordgo.IntentDirectMessages
	if allowGroups {
		intents |= discordgo.IntentGuildMessages | discordgo.IntentMessageContent
	}
	session.Identify.Intents = intents
	user, err := session.User("@me")
	if err != nil {
		return nil, err
	}
	return &Bot{session: session, userID: user.ID, username: user.Username, allowGroups: allowGroups}, nil
}

func (b *Bot) Username() string {
	return b.username
}

func (b *Bot) UserID() string {
	return b.userID
}

// Run opens the gateway until ctx is cancelled. handler should return quickly.
func (b *Bot) Run(ctx context.Context, handler func(context.Context, platform.Inbound, platform.Replier)) error {
	b.ctx = ctx
	b.handler = handler
	if err := b.registerCommands(); err != nil {
		return err
	}
	b.session.AddHandler(b.onMessage)
	b.session.AddHandler(b.onInteraction)
	if err := b.session.Open(); err != nil {
		return err
	}
	defer b.session.Close()
	<-ctx.Done()
	return nil
}

func (b *Bot) registerCommands() error {
	_, err := b.session.ApplicationCommandBulkOverwrite(b.userID, "", []*discordgo.ApplicationCommand{
		{Name: "help", Description: "查看说明"},
		{Name: "status", Description: "查看运行状态与 MCP 概览"},
		{Name: "stop", Description: "立即停止当前正在执行的任务"},
		{Name: "continue", Description: "继续执行上一轮未完成或超时的任务"},
		{
			Name:        "bg",
			Description: "后台异步运行长耗时任务（不阻塞聊天，跑完自动推送）",
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionString, Name: "args", Description: "任务指令，或 list / stop <编号> / continue <编号>", Required: false},
			},
		},
		{Name: "usage", Description: "查看订阅额度与最近一轮 Token 消耗"},
		{Name: "quota", Description: "查看账号窗口剩余额度"},
		{Name: "reset", Description: "清空这个聊天的上下文（长期记忆保留）"},
		{
			Name:        "new",
			Description: "归档当前会话并开启新话题",
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionString, Name: "title", Description: "归档备注标题（可选）", Required: false},
			},
		},
		{
			Name:        "sessions",
			Description: "查看或切换历史会话",
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionSubCommand, Name: "list", Description: "查看最近会话列表"},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "switch",
					Description: "切回指定编号的历史会话",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionInteger, Name: "id", Description: "会话编号", Required: true},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "del",
					Description: "删除指定编号的归档会话",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionInteger, Name: "id", Description: "会话编号", Required: true},
					},
				},
			},
		},
		{
			Name:        "mcp",
			Description: "查看、诊断或增删改 MCP 服务",
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionSubCommand, Name: "list", Description: "查看已配置的 MCP 服务"},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "doctor",
					Description: "检查 MCP 握手连通状态",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionString, Name: "name", Description: "单个服务名称（留空则检查全部）", Required: false},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "add",
					Description: "新增或更新 MCP 服务",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionString, Name: "args", Description: "例如：sentry https://mcp.sentry.dev/mcp 或 fetch -- uvx mcp-server-fetch", Required: true},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "enable",
					Description: "启用某个 MCP 服务",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionString, Name: "name", Description: "服务名称", Required: true},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "disable",
					Description: "停用某个 MCP 服务",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionString, Name: "name", Description: "服务名称", Required: true},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "del",
					Description: "删除某个 MCP 服务",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionString, Name: "name", Description: "服务名称", Required: true},
					},
				},
			},
		},
		{
			Name:        "model",
			Description: "查看或切换这个聊天使用的模型",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "name",
					Description: "要切换的模型名",
					Required:    false,
				},
			},
		},
		{
			Name:        "dir",
			Description: "查看或管理助手可以读写的目录",
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionSubCommand, Name: "list", Description: "查看开放的目录"},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "add",
					Description: "开放一个目录",
					Options: []*discordgo.ApplicationCommandOption{
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "mode",
							Description: "权限",
							Required:    true,
							Choices: []*discordgo.ApplicationCommandOptionChoice{
								{Name: "只读", Value: "ro"},
								{Name: "可读写", Value: "rw"},
							},
						},
						{Type: discordgo.ApplicationCommandOptionString, Name: "path", Description: "绝对路径", Required: true},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "del",
					Description: "移除一个目录",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionString, Name: "path", Description: "绝对路径", Required: true},
					},
				},
			},
		},
		{
			Name:        "task",
			Description: "管理定时任务",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "add",
					Description: "用一句话创建定时任务",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionString, Name: "text", Description: "例如：每天早上九点总结科技新闻", Required: true},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "platform",
							Description: "推送平台（不选则默认全平台推送）",
							Required:    false,
							Choices: []*discordgo.ApplicationCommandOptionChoice{
								{Name: "全平台（默认）", Value: "all"},
								{Name: "仅 Telegram", Value: "tg"},
								{Name: "仅 Discord", Value: "dc"},
							},
						},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "goal",
					Description: "多选设置定时任务或默认推送目标（私聊/群聊/频道）",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionString, Name: "args", Description: "例如：1 或 default 或 1 tg,技术", Required: false},
					},
				},
				{Type: discordgo.ApplicationCommandOptionSubCommand, Name: "list", Description: "查看定时任务"},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "platform",
					Description: "设置定时任务仅推送单个平台或全平台推送",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionInteger, Name: "id", Description: "任务编号", Required: true},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "target",
							Description: "推送范围",
							Required:    true,
							Choices: []*discordgo.ApplicationCommandOptionChoice{
								{Name: "全平台", Value: "all"},
								{Name: "仅 Telegram", Value: "tg"},
								{Name: "仅 Discord", Value: "dc"},
							},
						},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "run",
					Description: "立即试跑定时任务",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionInteger, Name: "id", Description: "任务编号", Required: true},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "pause",
					Description: "暂停定时任务",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionInteger, Name: "id", Description: "任务编号", Required: true},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "resume",
					Description: "恢复定时任务",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionInteger, Name: "id", Description: "任务编号", Required: true},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "del",
					Description: "删除定时任务",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionInteger, Name: "id", Description: "任务编号", Required: true},
					},
				},
			},
		},
		{
			Name:        "shell",
			Description: "查看或开关服务器命令执行权限",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "mode",
					Description: "开启或关闭命令执行",
					Required:    false,
					Choices: []*discordgo.ApplicationCommandOptionChoice{
						{Name: "开启", Value: "on"},
						{Name: "关闭", Value: "off"},
					},
				},
			},
		},
		{
			Name:        "memory",
			Description: "管理永久保留的长期记忆（/reset 后仍保留）",
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionSubCommand, Name: "list", Description: "查看长期记忆"},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "add",
					Description: "添加一条长期记忆",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionString, Name: "text", Description: "例如：每次应答前面都要加上xxx", Required: true},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "del",
					Description: "删除一条长期记忆",
					Options: []*discordgo.ApplicationCommandOption{
						{Type: discordgo.ApplicationCommandOptionInteger, Name: "id", Description: "记忆编号", Required: true},
					},
				},
				{Type: discordgo.ApplicationCommandOptionSubCommand, Name: "clear", Description: "清空所有长期记忆"},
			},
		},
		{
			Name:        "voice",
			Description: "查看或切换双向语音对讲与口语外教模式",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "mode",
					Description: "语音回复模式",
					Required:    false,
					Choices: []*discordgo.ApplicationCommandOptionChoice{
						{Name: "自动（发语音双回，默认）", Value: "auto"},
						{Name: "常开对讲（每轮附语音）", Value: "on"},
						{Name: "口语外教（纠错+示范语音）", Value: "tutor"},
						{Name: "关闭语音回复", Value: "off"},
					},
				},
			},
		},
		{
			Name:        "tutor",
			Description: "开关随身英语口语外教模式",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "mode",
					Description: "开启或关闭",
					Required:    false,
					Choices: []*discordgo.ApplicationCommandOptionChoice{
						{Name: "开启口语外教", Value: "on"},
						{Name: "恢复默认", Value: "off"},
					},
				},
			},
		},
		{
			Name:        "group",
			Description: "查看或管理多 Agent 群聊与接力轮数",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "args",
					Description: "例如：on / off / mode roundtable / mode mention / max 6 / continue 3",
					Required:    false,
				},
			},
		},
		{
			Name:        "discuss",
			Description: "在群组中发起多 Agent 圆桌讨论",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "topic",
					Description: "讨论议题",
					Required:    true,
				},
			},
		},
		{
			Name:        "upgrade",
			Description: "检查或升级 agent-bot 与底层 CLI",
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionSubCommand, Name: "check", Description: "检查 agent-bot 与底层 CLI 新版本并打开确认面板"},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "run",
					Description: "立即执行升级",
					Options: []*discordgo.ApplicationCommandOption{
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "target",
							Description: "升级目标（默认全部）",
							Required:    false,
							Choices: []*discordgo.ApplicationCommandOptionChoice{
								{Name: "全部（底层 CLI + agent-bot）", Value: "all"},
								{Name: "仅 agent-bot", Value: "bot"},
								{Name: "仅底层 CLI", Value: "cli"},
							},
						},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "auto",
					Description: "查看或开关每日定时自动升级",
					Options: []*discordgo.ApplicationCommandOption{
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "mode",
							Description: "开启或关闭",
							Required:    false,
							Choices: []*discordgo.ApplicationCommandOptionChoice{
								{Name: "开启", Value: "on"},
								{Name: "关闭", Value: "off"},
							},
						},
					},
				},
			},
		},
	})
	return err
}

func (b *Bot) onMessage(_ *discordgo.Session, m *discordgo.MessageCreate) {
	in, ok := messageInboundWithOptions(m, b.userID, b.allowGroups)
	if !ok || b.handler == nil {
		return
	}
	b.enrichThreadMeta(&in)
	b.handler(b.context(), in, &messageReply{Bot: b, messageID: in.MessageID})
}

func (b *Bot) enrichThreadMeta(in *platform.Inbound) {
	if b == nil || b.session == nil || in == nil || !in.IsGroup || in.ChatID == "" {
		return
	}
	var ch *discordgo.Channel
	if b.session.State != nil {
		ch, _ = b.session.State.Channel(in.ChatID)
	}
	if ch == nil {
		ch, _ = b.session.Channel(in.ChatID, discordgo.WithContext(b.context()))
	}
	if ch == nil {
		return
	}
	if ch.IsThread() {
		in.ParentChatID = strings.TrimSpace(ch.ParentID)
		in.TopicName = strings.TrimSpace(ch.Name)
		if ch.ParentID != "" {
			if parent, ok := b.lookupDiscordChannel(b.context(), ch.ParentID); ok && strings.TrimSpace(parent.Name) != "" {
				in.ChatTitle = strings.TrimSpace(parent.Name)
			}
		}
	} else if strings.TrimSpace(ch.Name) != "" {
		in.TopicName = strings.TrimSpace(ch.Name)
	}
	if in.ChatTitle == "" && ch.GuildID != "" {
		if g := b.lookupDiscordGuild(b.context(), ch.GuildID); g != nil && strings.TrimSpace(g.Name) != "" {
			in.ChatTitle = strings.TrimSpace(g.Name)
		}
	}
}

func (b *Bot) lookupDiscordChannel(ctx context.Context, channelID string) (*discordgo.Channel, bool) {
	if b == nil || b.session == nil || channelID == "" {
		return nil, false
	}
	if ctx == nil {
		ctx = b.context()
	}
	if b.session.State != nil {
		if ch, err := b.session.State.Channel(channelID); err == nil && ch != nil {
			return ch, true
		}
	}
	ch, err := b.session.Channel(channelID, discordgo.WithContext(ctx))
	if err != nil || ch == nil {
		return nil, false
	}
	return ch, true
}

func (b *Bot) lookupDiscordGuild(ctx context.Context, guildID string) *discordgo.Guild {
	if b == nil || b.session == nil || guildID == "" {
		return nil
	}
	if ctx == nil {
		ctx = b.context()
	}
	if b.session.State != nil {
		if g, err := b.session.State.Guild(guildID); err == nil && g != nil {
			return g
		}
	}
	g, err := b.session.Guild(guildID, discordgo.WithContext(ctx))
	if err != nil {
		return nil
	}
	return g
}

func isSendableDiscordChannelType(t discordgo.ChannelType) bool {
	switch t {
	case discordgo.ChannelTypeGuildText,
		discordgo.ChannelTypeGuildNews,
		discordgo.ChannelTypeGuildNewsThread,
		discordgo.ChannelTypeGuildPublicThread,
		discordgo.ChannelTypeGuildPrivateThread:
		return true
	default:
		return false
	}
}

// ListChannels enumerates authorized Discord guild channels and active threads.
func (b *Bot) ListChannels(ctx context.Context, allowedGroupIDs []string) ([]platform.ChannelInfo, error) {
	if b == nil || b.session == nil {
		return nil, nil
	}
	if !b.allowGroups && len(allowedGroupIDs) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = b.context()
	}
	allowAll := false
	allowedSet := make(map[string]bool)
	var explicitIDs []string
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
		if !allowedSet[base] {
			allowedSet[base] = true
			explicitIDs = append(explicitIDs, base)
		}
	}
	seen := make(map[string]bool)
	var out []platform.ChannelInfo
	guildTitles := make(map[string]string)
	knownGuildIDs := make(map[string]bool)
	channelNames := make(map[string]string)
	addChannel := func(ch *discordgo.Channel, guildName string) {
		if ch == nil || ch.ID == "" {
			return
		}
		if name := strings.TrimSpace(ch.Name); name != "" {
			channelNames[ch.ID] = name
		}
		if !isSendableDiscordChannelType(ch.Type) {
			return
		}
		if !allowAll && len(allowedSet) > 0 && !allowedSet[ch.ID] && !allowedSet[ch.ParentID] && !allowedSet[ch.GuildID] {
			return
		}
		if seen[ch.ID] {
			return
		}
		seen[ch.ID] = true
		chatTitle := strings.TrimSpace(guildName)
		if chatTitle == "" && ch.GuildID != "" {
			if cached, ok := guildTitles[ch.GuildID]; ok {
				chatTitle = cached
			} else if g := b.lookupDiscordGuild(ctx, ch.GuildID); g != nil {
				chatTitle = strings.TrimSpace(g.Name)
				guildTitles[ch.GuildID] = chatTitle
			}
		}
		var parentID string
		if ch.IsThread() {
			parentID = strings.TrimSpace(ch.ParentID)
			if parentID != "" {
				parentName := strings.TrimSpace(channelNames[parentID])
				if parentName == "" {
					if parent, ok := b.lookupDiscordChannel(ctx, parentID); ok {
						parentName = strings.TrimSpace(parent.Name)
						if parentName != "" {
							channelNames[parentID] = parentName
						}
					}
				}
				if parentName != "" {
					if chatTitle != "" {
						chatTitle = chatTitle + " / #" + parentName
					} else {
						chatTitle = "#" + parentName
					}
				}
			}
		}
		out = append(out, platform.ChannelInfo{
			Platform:     platform.Discord,
			ChatID:       ch.ID,
			ChatTitle:    chatTitle,
			TopicName:    strings.TrimSpace(ch.Name),
			ParentChatID: parentID,
		})
	}
	guilds, err := b.session.UserGuilds(50, "", "", false, discordgo.WithContext(ctx))
	if err == nil {
		for _, ug := range guilds {
			if ctx.Err() != nil {
				break
			}
			if ug == nil || ug.ID == "" {
				continue
			}
			knownGuildIDs[ug.ID] = true
			guildTitles[ug.ID] = strings.TrimSpace(ug.Name)
			if chs, cErr := b.session.GuildChannels(ug.ID, discordgo.WithContext(ctx)); cErr == nil {
				for _, ch := range chs {
					if ch != nil && ch.ID != "" && strings.TrimSpace(ch.Name) != "" {
						channelNames[ch.ID] = strings.TrimSpace(ch.Name)
					}
				}
				for _, ch := range chs {
					addChannel(ch, ug.Name)
				}
			}
			if threads, tErr := b.session.GuildThreadsActive(ug.ID, discordgo.WithContext(ctx)); tErr == nil && threads != nil {
				for _, th := range threads.Threads {
					addChannel(th, ug.Name)
				}
			}
		}
	}
	for _, id := range explicitIDs {
		if ctx.Err() != nil {
			break
		}
		if seen[id] || knownGuildIDs[id] {
			continue
		}
		if ch, cErr := b.session.Channel(id, discordgo.WithContext(ctx)); cErr == nil && ch != nil {
			addChannel(ch, "")
		}
	}
	return out, nil
}

func (b *Bot) onInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i == nil {
		return
	}
	if i.Type == discordgo.InteractionMessageComponent {
		b.onComponentInteraction(s, i)
		return
	}
	if i.Type != discordgo.InteractionApplicationCommand {
		return
	}
	isGroup := i.GuildID != ""
	if isGroup && !b.allowGroups {
		_ = s.InteractionRespond(i.Interaction, privateOnlyResponse())
		return
	}
	user := interactionUser(i)
	if user == nil || user.Bot || user.ID == "" || user.ID == b.userID || b.handler == nil {
		return
	}
	in := platform.Inbound{
		Platform:          platform.Discord,
		ChatID:            i.ChannelID,
		UserID:            user.ID,
		SenderName:        interactionSenderName(i, user),
		IsGroup:           isGroup,
		DirectBotCallback: true,
		Text:              commandText(i.ApplicationCommandData()),
		TextMessage:       true,
	}
	b.enrichThreadMeta(&in)
	var flags discordgo.MessageFlags
	if !isGroup {
		flags = discordgo.MessageFlagsEphemeral
	}
	// Discord requires acknowledgement before queued commands start running.
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: flags},
	}); err != nil {
		slog.Warn("discord interaction acknowledgement failed")
		return
	}
	b.handler(b.context(), in, &interactionReply{
		bot:         b,
		chatID:      i.ChannelID,
		session:     s,
		interaction: i.Interaction,
		ephemeral:   !isGroup,
	})
}

func (b *Bot) context() context.Context {
	if b.ctx != nil {
		return b.ctx
	}
	return context.Background()
}

func (b *Bot) Send(ctx context.Context, chatID, text string) error {
	return b.send(ctx, chatID, text, "")
}

// OpenDM opens or retrieves a direct-message channel ID for a Discord user ID.
func (b *Bot) OpenDM(ctx context.Context, userID string) (string, error) {
	ch, err := b.session.UserChannelCreate(userID, discordgo.WithContext(ctx))
	if err != nil {
		return "", err
	}
	return ch.ID, nil
}

// IsDMChannel reports whether channelID is a 1-on-1 direct-message channel on Discord.
func (b *Bot) IsDMChannel(ctx context.Context, channelID string) (bool, error) {
	ch, err := b.session.Channel(channelID, discordgo.WithContext(ctx))
	if err != nil {
		var restErr *discordgo.RESTError
		if errors.As(err, &restErr) && restErr.Response != nil &&
			(restErr.Response.StatusCode == http.StatusForbidden || restErr.Response.StatusCode == http.StatusNotFound) {
			return false, nil
		}
		return false, err
	}
	return ch != nil && ch.Type == discordgo.ChannelTypeDM, nil
}

// messageReply keeps the triggering message with its queued reply.
type messageReply struct {
	*Bot
	messageID string
}

func (r *messageReply) Send(ctx context.Context, chatID, text string) error {
	return r.Bot.send(ctx, chatID, text, r.messageID)
}

func (b *Bot) send(ctx context.Context, chatID, text, messageID string) error {
	for _, chunk := range platform.Split(text, chunkLimit) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := b.sendOne(ctx, chatID, chunk, messageID); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bot) MarkReceived(ctx context.Context, in platform.Inbound) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.session.ChannelTyping(in.ChatID, discordgo.WithContext(ctx))
}

// interactionReply replaces the deferred response with the first result.
// Additional chunks are sent as follow-ups. When an interaction outlives Discord's
// 15-minute webhook token window, delivery seamlessly degrades to standard channel/DM messages.
type interactionReply struct {
	bot         *Bot
	chatID      string
	session     *discordgo.Session
	interaction *discordgo.Interaction
	responded   bool
	ephemeral   bool
}

func (r *interactionReply) fallbackChatID(chatID string) string {
	if c := strings.TrimSpace(chatID); c != "" {
		return c
	}
	return strings.TrimSpace(r.chatID)
}

func (r *interactionReply) AsyncReplier() platform.Replier {
	if r != nil && r.bot != nil {
		return r.bot
	}
	return r
}

func isExpiredInteractionErr(err error) bool {
	if err == nil {
		return false
	}
	var restErr *discordgo.RESTError
	if errors.As(err, &restErr) {
		if restErr.Response != nil && restErr.Response.StatusCode == http.StatusUnauthorized {
			return true
		}
		if restErr.Message != nil {
			switch restErr.Message.Code {
			case 50027, 10015, 10062:
				return true
			}
		}
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "invalid webhook token") ||
		strings.Contains(lower, "unknown webhook") ||
		strings.Contains(lower, "unknown interaction")
}

func (r *interactionReply) FileLimit() int64 {
	if r != nil && r.bot != nil {
		return r.bot.FileLimit()
	}
	return 10 << 20
}

func (r *interactionReply) SendFile(ctx context.Context, chatID, replyTo string, f platform.OutFile) error {
	if r == nil || r.bot == nil {
		return errors.New("discord bot unavailable for file delivery")
	}
	return r.bot.SendFile(ctx, r.fallbackChatID(chatID), replyTo, f)
}

func (r *interactionReply) Send(ctx context.Context, chatID, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	targetChat := r.fallbackChatID(chatID)
	chunks := platform.Split(text, chunkLimit)
	if !r.responded {
		_, err := r.session.InteractionResponseEdit(r.interaction, &discordgo.WebhookEdit{
			Content:         &chunks[0],
			AllowedMentions: nobody(),
		}, discordgo.WithContext(ctx))
		r.responded = err == nil
		if err != nil {
			if isExpiredInteractionErr(err) && r.bot != nil && targetChat != "" {
				return r.bot.send(ctx, targetChat, text, "")
			}
			return err
		}
		chunks = chunks[1:]
	}
	for idx, chunk := range chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		flags := discordgo.MessageFlagsSuppressEmbeds
		if r.ephemeral {
			flags |= discordgo.MessageFlagsEphemeral
		}
		_, err := r.session.FollowupMessageCreate(r.interaction, true, &discordgo.WebhookParams{
			Content:         chunk,
			Flags:           flags,
			AllowedMentions: nobody(),
		})
		if err != nil {
			if isExpiredInteractionErr(err) && r.bot != nil && targetChat != "" {
				return r.bot.send(ctx, targetChat, strings.Join(chunks[idx:], "\n"), "")
			}
			return err
		}
	}
	return nil
}

func privateOnlyResponse() *discordgo.InteractionResponse {
	return &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: "只处理私聊。",
			Flags:   discordgo.MessageFlagsEphemeral | discordgo.MessageFlagsSuppressEmbeds,
		},
	}
}

func nobody() *discordgo.MessageAllowedMentions {
	return &discordgo.MessageAllowedMentions{}
}

func interactionUser(i *discordgo.InteractionCreate) *discordgo.User {
	if i.User != nil {
		return i.User
	}
	if i.Member != nil {
		return i.Member.User
	}
	return nil
}

func interactionSenderName(i *discordgo.InteractionCreate, u *discordgo.User) string {
	if i != nil && i.Member != nil && strings.TrimSpace(i.Member.Nick) != "" {
		return strings.TrimSpace(i.Member.Nick)
	}
	return discordUserDisplayName(u)
}

func discordUserDisplayName(u *discordgo.User) string {
	if u == nil {
		return ""
	}
	if strings.TrimSpace(u.GlobalName) != "" {
		return strings.TrimSpace(u.GlobalName)
	}
	return strings.TrimSpace(u.Username)
}

func commandText(data discordgo.ApplicationCommandInteractionData) string {
	switch data.Name {
	case "model":
		for _, opt := range data.Options {
			if opt.Name != "name" {
				continue
			}
			name := strings.TrimSpace(opt.StringValue())
			if name != "" {
				return "/model " + name
			}
		}
		return "/model"
	case "shell", "voice", "tutor":
		for _, opt := range data.Options {
			if opt.Name == "mode" {
				if mode := strings.TrimSpace(opt.StringValue()); mode != "" {
					return "/" + data.Name + " " + mode
				}
			}
		}
		return "/" + data.Name
	case "group", "bg":
		for _, opt := range data.Options {
			if opt.Name == "args" {
				if args := strings.TrimSpace(opt.StringValue()); args != "" {
					return "/" + data.Name + " " + args
				}
			}
		}
		return "/" + data.Name
	case "discuss":
		for _, opt := range data.Options {
			if opt.Name == "topic" {
				if topic := strings.TrimSpace(opt.StringValue()); topic != "" {
					return "/discuss " + topic
				}
			}
		}
		return "/discuss"
	case "new":
		for _, opt := range data.Options {
			if opt.Name == "title" {
				if title := strings.TrimSpace(opt.StringValue()); title != "" {
					return "/new " + title
				}
			}
		}
		return "/new"
	case "dir", "task", "memory", "sessions", "mcp", "upgrade":
		return subcommandText(data)
	default:
		if data.Name == "" {
			return "/"
		}
		return "/" + data.Name
	}
}

// subcommandText maps /dir, /task, /memory, /sessions, and /mcp subcommands to the text commands the core understands.
func subcommandText(data discordgo.ApplicationCommandInteractionData) string {
	base := "/" + data.Name
	if len(data.Options) == 0 {
		return base
	}
	sub := data.Options[0]
	values := map[string]string{}
	for _, opt := range sub.Options {
		switch opt.Type {
		case discordgo.ApplicationCommandOptionInteger:
			values[opt.Name] = strconv.FormatInt(opt.IntValue(), 10)
		case discordgo.ApplicationCommandOptionString:
			values[opt.Name] = strings.TrimSpace(opt.StringValue())
		}
	}
	switch {
	case data.Name == "dir" && sub.Name == "add":
		return strings.Join([]string{base, "add", values["mode"], values["path"]}, " ")
	case sub.Name == "del" && data.Name == "dir":
		return base + " del " + values["path"]
	case sub.Name == "del" && data.Name == "mcp":
		return base + " del " + values["name"]
	case sub.Name == "del":
		return base + " del " + values["id"]
	case data.Name == "sessions" && sub.Name == "switch":
		return base + " " + values["id"]
	case data.Name == "mcp" && sub.Name == "doctor":
		if values["name"] != "" {
			return base + " doctor " + values["name"]
		}
		return base + " doctor"
	case data.Name == "mcp" && sub.Name == "add":
		return base + " add " + values["args"]
	case data.Name == "mcp" && (sub.Name == "enable" || sub.Name == "disable"):
		return base + " " + sub.Name + " " + values["name"]
	case data.Name == "task" && sub.Name == "add":
		if values["platform"] != "" {
			return base + " -p " + values["platform"] + " " + values["text"]
		}
		return base + " " + values["text"]
	case data.Name == "task" && sub.Name == "goal":
		if values["args"] != "" {
			return base + " goal " + values["args"]
		}
		return base + " goal"
	case data.Name == "task" && sub.Name == "platform":
		return base + " platform " + values["id"] + " " + values["target"]
	case data.Name == "task" && (sub.Name == "run" || sub.Name == "pause" || sub.Name == "resume" || sub.Name == "skip"):
		return base + " " + sub.Name + " " + values["id"]
	case data.Name == "memory" && sub.Name == "add":
		return base + " add " + values["text"]
	case (data.Name == "task" || data.Name == "memory" || data.Name == "sessions" || data.Name == "mcp") && sub.Name == "list":
		return base + " list"
	case data.Name == "memory" && sub.Name == "clear":
		return base + " clear"
	case data.Name == "upgrade" && sub.Name == "check":
		return base + " check"
	case data.Name == "upgrade" && sub.Name == "run":
		if values["target"] != "" {
			return base + " run " + values["target"]
		}
		return base + " run all"
	case data.Name == "upgrade" && sub.Name == "auto":
		if values["mode"] != "" {
			return base + " auto " + values["mode"]
		}
		return base + " auto"
	default:
		return base
	}
}

func messageInbound(m *discordgo.MessageCreate, selfID string) (platform.Inbound, bool) {
	return messageInboundWithOptions(m, selfID, false)
}

func messageInboundWithOptions(m *discordgo.MessageCreate, selfID string, allowGroups bool) (platform.Inbound, bool) {
	if m == nil || m.Message == nil || m.Author == nil {
		return platform.Inbound{}, false
	}
	if m.Author.Bot || m.Author.ID == "" || m.Author.ID == selfID || m.WebhookID != "" {
		return platform.Inbound{}, false
	}
	isGroup := m.GuildID != ""
	if isGroup && !allowGroups {
		return platform.Inbound{}, false
	}
	switch m.Type {
	case discordgo.MessageTypeDefault, discordgo.MessageTypeReply:
	default:
		return platform.Inbound{}, false
	}
	text := strings.TrimSpace(m.Content)
	isVoiceFlag := m.Flags&discordgo.MessageFlagsIsVoiceMessage != 0
	images, files, voices, skipped := splitAttachmentsWithVoice(m.Attachments, isVoiceFlag)
	other := len(m.StickerItems) > 0 || m.Poll != nil
	media := len(m.Attachments) > 0 || other
	if text == "" && !media {
		return platform.Inbound{}, false
	}
	var replyText string
	var mentions []string
	seenMention := make(map[string]bool)
	addMention := func(s string) {
		s = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "@")
		if s != "" && !seenMention[s] {
			seenMention[s] = true
			mentions = append(mentions, s)
		}
	}
	for _, u := range m.Mentions {
		if u != nil {
			addMention(u.Username)
			addMention(u.ID)
		}
	}
	if m.ReferencedMessage != nil {
		replyText = strings.TrimSpace(m.ReferencedMessage.Content)
		if m.ReferencedMessage.Author != nil && m.ReferencedMessage.Author.Bot {
			addMention(m.ReferencedMessage.Author.Username)
			addMention(m.ReferencedMessage.Author.ID)
		}
	}
	senderName := discordUserDisplayName(m.Author)
	if m.Member != nil && strings.TrimSpace(m.Member.Nick) != "" {
		senderName = strings.TrimSpace(m.Member.Nick)
	}
	return platform.Inbound{
		Platform:    platform.Discord,
		ChatID:      m.ChannelID,
		MessageID:   m.ID,
		UserID:      m.Author.ID,
		SenderName:  senderName,
		IsGroup:     isGroup,
		Mentions:    mentions,
		Text:        text,
		ReplyToText: replyText,
		TextMessage: len(images) > 0 || len(files) > 0 || len(voices) > 0 || (text != "" && !media),
		Images:      images,
		Files:       files,
		Voices:      voices,
		Skipped:     skipped || other,
	}, true
}
