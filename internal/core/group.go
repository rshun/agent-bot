package core

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/rshun/agent-bot/internal/actions"
	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/group"
	"github.com/rshun/agent-bot/internal/platform"
)

const groupUsageText = `多 Agent 群聊指令用法（合规人工点名模式）：
/group
    查看本群互通状态、在线 Agent 列表与跨引擎上下文策略
/group on / /group off
    开启或暂停本群的多 Agent 点名互通
/group mode mention
    人工点名模式（仅当本人显式 @指定Bot 时，被点名的 AI 回复一次；禁止自动轮询与 AI 互相唤醒）
/group max <1..12>
    设置单条人类消息同时 @ 多个 AI 时的最大响应数（默认 4）`

func (s *Service) myAgentID() string {
	if name := strings.ToLower(strings.TrimSpace(s.engineName())); name != "" {
		return name
	}
	return "agent"
}

func (s *Service) myDisplayName() string {
	if ne, ok := s.Engine.(engine.NamedEngine); ok && strings.TrimSpace(ne.DisplayName()) != "" {
		return strings.TrimSpace(ne.DisplayName())
	}
	switch s.myAgentID() {
	case "grok":
		return "Grok"
	case "codex":
		return "Codex"
	case "antigravity":
		return "Antigravity"
	case "opencode":
		return "OpenCode"
	default:
		return "Agent"
	}
}

func (s *Service) myPeerInfo(plat string) group.PeerInfo {
	p := group.PeerInfo{
		AgentID:     s.myAgentID(),
		DisplayName: s.myDisplayName(),
	}
	if prof, ok := s.BotProfiles[plat]; ok {
		if prof.AgentID != "" {
			p.AgentID = prof.AgentID
		}
		if prof.DisplayName != "" {
			p.DisplayName = prof.DisplayName
		}
		p.BotUsername = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(prof.BotUsername)), "@")
		p.BotUserID = strings.TrimSpace(prof.BotUserID)
	}
	return p
}

func (s *Service) defaultGroupMode() string {
	return group.ModeMention
}

func (s *Service) canSharePeerAgentOutputs() bool {
	if s.GroupTrainingOptOut {
		return true
	}
	switch s.myAgentID() {
	case "opencode":
		return true
	case "codex":
		return strings.TrimSpace(os.Getenv("OPENAI_API_KEY")) != ""
	case "antigravity":
		return strings.TrimSpace(os.Getenv("GEMINI_API_KEY")) != "" || strings.TrimSpace(os.Getenv("GOOGLE_API_KEY")) != ""
	case "grok":
		return strings.TrimSpace(os.Getenv("XAI_API_KEY")) != "" || strings.TrimSpace(os.Getenv("GROK_API_KEY")) != ""
	default:
		return false
	}
}

func (s *Service) defaultGroupMaxTurns() int {
	if s.GroupMaxTurns > 0 {
		return s.GroupMaxTurns
	}
	return group.DefaultMaxTurns
}

func (s *Service) isPreAllowedGroup(plat, chatID string) bool {
	if s.AllowedGroups == nil {
		return false
	}
	allowed := s.AllowedGroups[plat]
	if len(allowed) == 0 {
		return false
	}
	if _, ok := allowed[chatID]; ok {
		return true
	}
	if base, _ := platform.SplitScopedChatID(chatID); base != "" && base != chatID {
		if _, ok := allowed[base]; ok {
			return true
		}
	}
	return false
}

func (s *Service) isPreAllowedGroupFor(in platform.Inbound) bool {
	if s.isPreAllowedGroup(in.Platform, in.ChatID) {
		return true
	}
	if p := strings.TrimSpace(in.ParentChatID); p != "" && s.isPreAllowedGroup(in.Platform, p) {
		return true
	}
	return false
}

func (s *Service) isAllowedGroupOwner(plat, userID string) bool {
	userID = strings.TrimSpace(userID)
	if userID == "" || s.AllowedUsers == nil {
		return false
	}
	allowed := s.AllowedUsers[plat]
	if len(allowed) == 0 {
		return false
	}
	_, ok := allowed[userID]
	return ok
}

func (s *Service) isGroupAdmin(in platform.Inbound) bool {
	if !s.isAllowedGroupOwner(in.Platform, in.UserID) {
		return false
	}
	if admins := s.AdminUsers[in.Platform]; len(admins) > 0 {
		_, isAdmin := admins[strings.TrimSpace(in.UserID)]
		return isAdmin
	}
	return true
}

func canParseGroupCommand(in platform.Inbound) bool {
	if len(in.Images) > 0 || len(in.Voices) > 0 {
		return false
	}
	if len(in.Files) == 0 {
		return true
	}
	cmd, _, _, ok := parseScopedCommand(in.Text)
	return ok && cmd == "/import"
}

func parseScopedCommand(text string) (cmd, targetBot, arg string, ok bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") {
		return "", "", "", false
	}
	fields := strings.SplitN(trimmed, " ", 2)
	head := fields[0]
	if i := strings.IndexByte(head, '@'); i >= 0 {
		targetBot = strings.ToLower(strings.TrimSpace(head[i+1:]))
		head = head[:i]
	}
	cmd = strings.ToLower(strings.TrimSpace(head))
	if cmd == "" || cmd == "/" {
		return "", "", "", false
	}
	if len(fields) == 2 {
		arg = strings.TrimSpace(fields[1])
	}
	return cmd, targetBot, arg, true
}

func (s *Service) commandTargetsAnotherBot(plat, targetBot string) bool {
	if targetBot == "" {
		return false
	}
	me := s.myPeerInfo(plat)
	if me.BotUsername != "" {
		return !strings.EqualFold(targetBot, me.BotUsername)
	}
	return !strings.EqualFold(targetBot, me.AgentID)
}

func (s *Service) claimSharedGroupCommand(ctx context.Context, in platform.Inbound, targetBot string) bool {
	if s.GroupBus == nil || in.DirectBotCallback || targetBot != "" || in.MessageID == "" {
		return true
	}
	won, err := s.GroupBus.ClaimCommandOnce(ctx, in.Platform, in.ChatID, in.MessageID, s.myAgentID())
	if err != nil {
		return true
	}
	return won
}

func (s *Service) localGroupEnabled(ctx context.Context, plat, chatID string) bool {
	return s.localGroupEnabledWithParent(ctx, plat, chatID, "")
}

func (s *Service) localGroupEnabledWithParent(ctx context.Context, plat, chatID, parentChatID string) bool {
	if s.Store != nil {
		if v, ok, err := s.Store.Setting(ctx, "group_enabled:"+plat+":"+chatID); err == nil && ok {
			return v == "on"
		}
		if base, _ := platform.SplitScopedChatID(chatID); base != "" && base != chatID {
			if v, ok, err := s.Store.Setting(ctx, "group_enabled:"+plat+":"+base); err == nil && ok {
				return v == "on"
			}
		}
		if p := strings.TrimSpace(parentChatID); p != "" && p != chatID {
			if v, ok, err := s.Store.Setting(ctx, "group_enabled:"+plat+":"+p); err == nil && ok {
				return v == "on"
			}
		}
	}
	if s.isPreAllowedGroup(plat, chatID) {
		return true
	}
	if p := strings.TrimSpace(parentChatID); p != "" && s.isPreAllowedGroup(plat, p) {
		return true
	}
	return false
}

func (s *Service) setLocalGroupEnabled(ctx context.Context, plat, chatID string, enabled bool) error {
	if s.Store == nil {
		return nil
	}
	val := "off"
	if enabled {
		val = "on"
	}
	return s.Store.PutSetting(ctx, "group_enabled:"+plat+":"+chatID, val)
}

// handleGroup processes all inbound messages and callbacks originating from Telegram groups or Discord guild channels.
func (s *Service) handleGroup(ctx context.Context, in platform.Inbound, out platform.Replier) {
	// Never reply "没有权限" inside group chats; silently ignore non-owner users.
	if !s.isAllowedGroupOwner(in.Platform, in.UserID) {
		return
	}
	if s.Store != nil && in.ChatID != "" {
		baseID := in.PhysicalChatID()
		if baseID != "" && baseID != in.ChatID {
			_ = s.Store.RegisterGroupChats(ctx, in.Platform, in.ChatID, baseID)
		} else {
			_ = s.Store.RegisterGroupChats(ctx, in.Platform, in.ChatID)
		}
		s.autoRegisterInboundDestination(ctx, in)
	}
	if s.upgrading.Load() {
		return
	}
	if !in.TextMessage {
		return
	}
	text := strings.TrimSpace(in.Text)
	if text == "" && len(in.Images) == 0 && len(in.Files) == 0 && len(in.Voices) == 0 {
		return
	}
	in.Text = text
	if s.tryHandleApprovalInbound(ctx, in, out) {
		return
	}

	if s.GroupBus != nil {
		_ = s.GroupBus.RegisterPeer(ctx, in.Platform, in.ChatID, s.myPeerInfo(in.Platform))
	}

	// Single-bot fallback when GROUP_BUS_DIR is not configured.
	if s.GroupBus == nil {
		s.handleGroupWithoutBus(ctx, in, out)
		return
	}

	defaultEnabled := s.isPreAllowedGroupFor(in) || in.Platform == platform.Desktop
	if !defaultEnabled {
		parentID := in.PhysicalChatID()
		if parentID == in.ChatID && strings.TrimSpace(in.ParentChatID) != "" {
			parentID = strings.TrimSpace(in.ParentChatID)
		}
		if parentID != "" && parentID != in.ChatID {
			if parentRoom, pErr := s.GroupBus.EnsureRoom(ctx, in.Platform, parentID, false, s.defaultGroupMode(), s.defaultGroupMaxTurns()); pErr == nil && parentRoom.Enabled {
				defaultEnabled = true
			}
		}
	}

	// Inline button callbacks owned by this bot execute locally without broadcasting to peer bots.
	if in.DirectBotCallback {
		if cmd, targetBot, arg, isCmd := parseScopedCommand(in.Text); isCmd && cmd == "/group" {
			room, err := s.GroupBus.EnsureRoom(ctx, in.Platform, in.ChatID, defaultEnabled, s.defaultGroupMode(), s.defaultGroupMaxTurns())
			if err != nil {
				slog.Error("ensure group room failed", "chat", in.ChatID, "err", err)
				return
			}
			s.handleGroupAdminCommand(ctx, in, out, targetBot, arg, room)
			return
		}
		s.enqueuePrivateOrDirectCommand(ctx, in, out)
		return
	}

	room, err := s.GroupBus.EnsureRoom(ctx, in.Platform, in.ChatID, defaultEnabled, s.defaultGroupMode(), s.defaultGroupMaxTurns())
	if err != nil {
		slog.Error("ensure group room failed", "chat", in.ChatID, "err", err)
		return
	}

	if canParseGroupCommand(in) {
		if cmd, targetBot, arg, isCmd := parseScopedCommand(in.Text); isCmd {
			if s.commandTargetsAnotherBot(in.Platform, targetBot) {
				return
			}
			if cmd == "/group" {
				s.handleGroupAdminCommand(ctx, in, out, targetBot, arg, room)
				return
			}
			if destArg, isSync := extractSharedGroupDestMutationArg(cmd, arg); isSync {
				txt, dErr := s.destCommand(ctx, in, destArg)
				if dErr == nil && s.claimSharedGroupCommand(ctx, in, targetBot) {
					s.send(ctx, out, in.ChatID, txt)
				}
				return
			}
			if cmd == "/dest" || ((cmd == "/task" || cmd == "/tasks") && (isTaskDestSubcommand(arg) || isTaskGoalSubcommand(arg))) {
				if !s.claimSharedGroupCommand(ctx, in, targetBot) {
					return
				}
				s.enqueuePrivateOrDirectCommand(ctx, in, out)
				return
			}
			if !room.Enabled {
				return
			}
			switch cmd {
			case "/stop", "/cancel":
				s.cancelActiveGroupTurn(in.Platform, in.ChatID)
				_, hadWork, _ := s.GroupBus.StopRoom(ctx, in.Platform, in.ChatID)
				if s.claimSharedGroupCommand(ctx, in, targetBot) {
					if hadWork {
						s.send(ctx, out, in.ChatID, "⏹ 已停止当前群组讨论。")
					} else {
						s.send(ctx, out, in.ChatID, "当前群组没有正在进行的讨论。")
					}
				}
				return
			case "/reset", "/new":
				s.clearSessionApprovals(in.Platform, in.ChatID)
				if s.Store != nil {
					_ = s.Store.ClearSession(ctx, in.Platform, in.ChatID)
				}
				if s.claimSharedGroupCommand(ctx, in, targetBot) {
					_ = s.GroupBus.ResetRoomHistory(ctx, in.Platform, in.ChatID)
					s.send(ctx, out, in.ChatID, "🧹 已清空本群所有 Agent 的上下文，开启新话题。")
				}
				return
			case "/discuss":
				if s.claimSharedGroupCommand(ctx, in, targetBot) {
					s.send(ctx, out, in.ChatID, "⚠️ 自动全员圆桌轮询（/discuss）已停用（合规要求）；请在群内直接 @指定Bot 点名对应 AI 发言。")
				}
				return
			case "/voice":
				// Synchronize voice mode across all peer bots in this group when un-targeted.
				txt, btns, vErr := s.voiceCommand(ctx, in, arg)
				if vErr == nil && s.claimSharedGroupCommand(ctx, in, targetBot) {
					s.replyTextOrButtons(ctx, out, in.ChatID, txt, btns)
				}
				return
			case "/tutor":
				txt, btns, tErr := s.tutorCommand(ctx, in, arg)
				if tErr == nil && s.claimSharedGroupCommand(ctx, in, targetBot) {
					s.replyTextOrButtons(ctx, out, in.ChatID, txt, btns)
				}
				return
			default:
				// Instance-specific commands (/status, /model, /usage, /quota, etc.):
				// execute directly if targeted via @bot or button callback, otherwise let one representative answer.
				if !s.claimSharedGroupCommand(ctx, in, targetBot) {
					return
				}
				s.enqueuePrivateOrDirectCommand(ctx, in, out)
				return
			}
		}
	}

	if !room.Enabled {
		return
	}
	if isStopInbound(in, true) && len(in.Voices) == 0 && len(in.Images) == 0 && len(in.Files) == 0 {
		if _, _, ok := parseCommand(in.Text); !ok {
			s.cancelActiveGroupTurn(in.Platform, in.ChatID)
			_, _, _ = s.GroupBus.StopRoom(ctx, in.Platform, in.ChatID)
			if s.claimSharedGroupCommand(ctx, in, "") {
				s.send(ctx, out, in.ChatID, "⏹ 已停止当前群组讨论。")
			}
			return
		}
	}

	go s.ingestGroupUserMessage(context.WithoutCancel(ctx), in, out, false)
}

func (s *Service) handleGroupWithoutBus(ctx context.Context, in platform.Inbound, out platform.Replier) {
	if canParseGroupCommand(in) {
		if cmd, targetBot, arg, isCmd := parseScopedCommand(in.Text); isCmd {
			if s.commandTargetsAnotherBot(in.Platform, targetBot) {
				return
			}
			if cmd == "/group" {
				if !s.isGroupAdmin(in) {
					return
				}
				sub := strings.ToLower(strings.TrimSpace(arg))
				switch sub {
				case "on", "enable":
					_ = s.setLocalGroupEnabled(ctx, in.Platform, in.ChatID, true)
					s.send(ctx, out, in.ChatID, "🟢 已开启本群单实例响应（提示：如需多 Agent 跨进程互聊，请在配置中设置共享目录 GROUP_BUS_DIR）。")
				case "off", "disable":
					_ = s.setLocalGroupEnabled(ctx, in.Platform, in.ChatID, false)
					s.send(ctx, out, in.ChatID, "🔴 已暂停本群响应。")
				default:
					en := s.localGroupEnabled(ctx, in.Platform, in.ChatID)
					s.send(ctx, out, in.ChatID, fmt.Sprintf("群组状态：%s（当前未配置 GROUP_BUS_DIR 共享群组总线，仅单 Bot 独立响应；发 /group on 或 /group off 切换）", onOffText(en)))
				}
				return
			}
			if cmd == "/dest" || ((cmd == "/task" || cmd == "/tasks") && (isTaskDestSubcommand(arg) || isTaskGoalSubcommand(arg))) {
				s.enqueuePrivateOrDirectCommand(ctx, in, out)
				return
			}
		}
	}
	if !s.localGroupEnabledWithParent(ctx, in.Platform, in.ChatID, in.ParentChatID) && in.Platform != platform.Desktop {
		return
	}
	s.enqueuePrivateOrDirectCommand(ctx, in, out)
}

func (s *Service) enqueuePrivateOrDirectCommand(ctx context.Context, in platform.Inbound, out platform.Replier) {
	limitImages(&in)
	limitFiles(&in)
	if oversize(in.Images) {
		s.send(ctx, out, in.ChatID, imageTooLargeText)
		return
	}
	if oversizeFiles(in.Files) || oversizeFiles(in.Voices) {
		s.send(ctx, out, in.ChatID, fileTooLargeText)
		return
	}
	lane := s.lane(in.Platform, in.ChatID)
	ahead, epoch, ok := lane.reserve(s.limit())
	if !ok {
		return
	}
	if ahead > 0 && !in.IsGroup {
		s.send(ctx, out, in.ChatID, fmt.Sprintf("已排队，前面还有 %d 条。", ahead))
	}
	lane.enqueue(item{ctx: ctx, in: in, out: out, epoch: epoch})
}

func (s *Service) handleGroupAdminCommand(ctx context.Context, in platform.Inbound, out platform.Replier, targetBot, arg string, room group.RoomState) {
	if !s.isGroupAdmin(in) {
		return
	}
	// Give sibling bot instances a brief moment to register their peer presence on the same message before rendering the status card.
	time.Sleep(80 * time.Millisecond)
	if !s.claimSharedGroupCommand(ctx, in, targetBot) {
		return
	}

	fields := strings.Fields(arg)
	sub := ""
	if len(fields) > 0 {
		sub = strings.ToLower(fields[0])
	}

	var (
		st     = room
		err    error
		header string
	)
	switch sub {
	case "", "status", "info":
		st, err = s.GroupBus.EnsureRoom(ctx, in.Platform, in.ChatID, room.Enabled, room.Mode, room.MaxTurns)
	case "on", "enable", "start":
		st, err = s.GroupBus.SetRoomEnabled(ctx, in.Platform, in.ChatID, true, s.defaultGroupMode(), s.defaultGroupMaxTurns())
		header = "🟢 已开启本群多 Agent 互聊！"
	case "off", "disable", "pause":
		s.cancelActiveGroupTurn(in.Platform, in.ChatID)
		st, err = s.GroupBus.SetRoomEnabled(ctx, in.Platform, in.ChatID, false, s.defaultGroupMode(), s.defaultGroupMaxTurns())
		header = "🔴 已暂停本群多 Agent 互聊。"
	case "mode":
		if len(fields) < 2 {
			s.replyTextOrButtons(ctx, out, in.ChatID, "用法：/group mode mention（合规模式下仅支持人工 @点名触发）", groupControlButtons(st.Enabled, st.Mode, st.MaxTurns))
			return
		}
		m := strings.ToLower(fields[1])
		if m != "mention" && m != "at" {
			s.replyTextOrButtons(ctx, out, in.ChatID, "⚠️ 自动圆桌轮询（roundtable）已停用（合规要求）；当前仅支持 mention（人工 @点名触发）。", groupControlButtons(st.Enabled, st.Mode, st.MaxTurns))
			return
		}
		st, err = s.GroupBus.SetRoomMode(ctx, in.Platform, in.ChatID, group.ModeMention, s.defaultGroupMaxTurns())
		header = "✅ 已确认群聊为人工 @点名触发模式。"
	case "max", "turns":
		if len(fields) < 2 {
			s.replyTextOrButtons(ctx, out, in.ChatID, "用法：/group max <1..12>", groupControlButtons(st.Enabled, st.Mode, st.MaxTurns))
			return
		}
		n, nErr := strconv.Atoi(fields[1])
		if nErr != nil || n < group.MinMaxTurns || n > group.MaxMaxTurns {
			s.replyTextOrButtons(ctx, out, in.ChatID, fmt.Sprintf("单次同消息点名响应上限须为 %d～%d 之间的整数。", group.MinMaxTurns, group.MaxMaxTurns), groupControlButtons(st.Enabled, st.Mode, st.MaxTurns))
			return
		}
		st, err = s.GroupBus.SetRoomMaxTurns(ctx, in.Platform, in.ChatID, n)
		header = fmt.Sprintf("✅ 已将单次多点名响应上限设为 %d。", st.MaxTurns)
	case "continue", "more":
		s.replyTextOrButtons(ctx, out, in.ChatID, "⚠️ 自动续轮接力已停用（合规要求）；请直接发消息 @指定Bot 指定下一位发言的 AI。", groupControlButtons(st.Enabled, st.Mode, st.MaxTurns))
		return
	case "help":
		s.replyTextOrButtons(ctx, out, in.ChatID, groupUsageText, groupControlButtons(st.Enabled, st.Mode, st.MaxTurns))
		return
	default:
		s.replyTextOrButtons(ctx, out, in.ChatID, groupUsageText, groupControlButtons(st.Enabled, st.Mode, st.MaxTurns))
		return
	}

	if err != nil {
		slog.Error("group command failed", "chat", in.ChatID, "err", err)
		s.send(ctx, out, in.ChatID, "更新群组配置失败，请检查 GROUP_BUS_DIR 目录读写权限。")
		return
	}

	peers, _ := s.GroupBus.RoomPeers(ctx, in.Platform, in.ChatID)
	card := formatGroupStatusCard(header, in.ChatID, st, peers, s.voiceMode(ctx, in.Platform, in.ChatID), s.canSharePeerAgentOutputs())
	s.replyTextOrButtons(ctx, out, in.ChatID, card, groupControlButtons(st.Enabled, st.Mode, st.MaxTurns))
}

func formatGroupStatusCard(header, chatID string, st group.RoomState, peers []group.PeerInfo, voiceMode string, sharePeers bool) string {
	var b strings.Builder
	if header != "" {
		b.WriteString(header + "\n\n")
	}
	b.WriteString("👥 多 Agent 群聊控制台\n")
	fmt.Fprintf(&b, "- 群组 ID：%s\n", chatID)
	fmt.Fprintf(&b, "- 互通状态：%s\n", onOffText(st.Enabled))
	b.WriteString("- 互动模式：人工 @点名触发（mention：仅响应本人 @指定Bot，无自动轮询或 AI 互唤醒）\n")
	shareDesc := "隔离保护（仅同步本人提问与引用；配置商业 API Key 或 GROUP_TRAINING_OPT_OUT=true 开启跨引擎回复同步）"
	if sharePeers {
		shareDesc = "已开启（商业 API Key 或已确认关闭训练回流）"
	}
	fmt.Fprintf(&b, "- 跨引擎上下文：%s\n", shareDesc)
	fmt.Fprintf(&b, "- 本群语音：%s\n", voiceModeLabel(voiceMode))
	if len(peers) == 0 {
		b.WriteString("- 在群 Agent：暂未检测到（在群内发任意消息自动发现）")
	} else {
		var names []string
		for _, p := range peers {
			label := p.DisplayName
			if label == "" {
				label = p.AgentID
			}
			if p.BotUsername != "" {
				label += " (@" + p.BotUsername + ")"
			}
			names = append(names, label)
		}
		fmt.Fprintf(&b, "- 在群 Agent（%d）：%s", len(peers), strings.Join(names, "、"))
	}
	return b.String()
}

func (s *Service) replyTextOrButtons(ctx context.Context, out platform.Replier, chatID, text string, buttons [][]platform.Button) {
	if len(buttons) > 0 {
		if br, ok := out.(platform.ButtonReplier); ok {
			s.sendWithButtons(ctx, br, out, chatID, text, buttons)
			return
		}
	}
	s.send(ctx, out, chatID, text)
}

type cachedGroupMedia struct {
	extMsgID string
	images   []engine.Image
	uploaded []uploadedFile
	readDirs []string
	hadVoice bool
}

func (s *Service) cacheGroupMedia(plat, chatID string, media cachedGroupMedia) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.groupMedia == nil {
		s.groupMedia = map[string]cachedGroupMedia{}
	}
	s.groupMedia[plat+"\x00"+chatID] = media
}

func (s *Service) loadCachedGroupMedia(plat, chatID string, delta []group.Message) cachedGroupMedia {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.groupMedia == nil {
		return cachedGroupMedia{}
	}
	cm, ok := s.groupMedia[plat+"\x00"+chatID]
	if !ok || cm.extMsgID == "" {
		return cachedGroupMedia{}
	}
	for _, m := range delta {
		if m.SenderType == "user" && m.ExtMsgID == cm.extMsgID {
			return cm
		}
	}
	return cachedGroupMedia{}
}

func (s *Service) ingestGroupUserMessage(ctx context.Context, in platform.Inbound, out platform.Replier, forceDiscuss bool) {
	limitImages(&in)
	limitFiles(&in)
	if oversize(in.Images) || oversizeFiles(in.Files) || oversizeFiles(in.Voices) {
		if s.claimSharedGroupCommand(ctx, in, "") {
			s.send(ctx, out, in.ChatID, fileTooLargeText)
		}
		return
	}

	var (
		content  = strings.TrimSpace(in.Text)
		hadVoice = len(in.Voices) > 0
		readDirs []string
	)

	if hadVoice {
		vp := s.prepareInboundVoices(ctx, in)
		if vp.unhandled {
			// Another bot instance in this group may have STT configured; wake coordinator after a short beat.
			time.AfterFunc(500*time.Millisecond, s.wakeGroup)
			return
		}
		if vp.failure != "" {
			if s.claimSharedGroupCommand(ctx, in, "") {
				s.send(ctx, out, in.ChatID, vp.failure)
			}
			return
		}
		if len(vp.transcripts) > 0 {
			spoken := strings.Join(vp.transcripts, "\n")
			if content != "" {
				content = spoken + "\n" + content
			} else {
				content = spoken
			}
		} else if len(vp.audioFiles) > 0 {
			readDirs = append(readDirs, vp.readDirs...)
			if content == "" {
				content = fmt.Sprintf("（语音消息，音频文件：%s）", vp.audioFiles[0].Path)
			}
		}
	}

	uploaded, fileFailure := s.saveUploads(ctx, in)
	if fileFailure != "" {
		return
	}
	images, imgFailure := s.loadImages(ctx, in)
	if imgFailure != "" {
		return
	}
	if len(images) > 0 && content == "" {
		content = imagePrompt("", len(images))
	}
	if len(uploaded) > 0 {
		content = formatUploadedFilesPrompt(content, uploaded, true)
	}
	if in.ReplyToText != "" {
		content = withReplyQuote(content, in.ReplyToText)
	}
	if strings.TrimSpace(content) == "" {
		return
	}

	if len(images) > 0 || len(uploaded) > 0 || len(readDirs) > 0 || hadVoice {
		s.cacheGroupMedia(in.Platform, in.ChatID, cachedGroupMedia{
			extMsgID: in.MessageID,
			images:   images,
			uploaded: uploaded,
			readDirs: readDirs,
			hadVoice: hadVoice,
		})
	}

	_, inserted, err := s.GroupBus.RecordUserMessage(ctx, in.Platform, in.ChatID, in.MessageID, in.UserID, in.SenderName, content, in.Mentions, forceDiscuss)
	if err != nil {
		slog.Error("record group user message failed", "chat", in.ChatID, "err", err)
		return
	}
	if inserted {
		if receipt, ok := out.(platform.Receipt); ok {
			_ = receipt.MarkReceived(ctx, in)
		}
	}
	s.wakeGroup()
}

func (s *Service) wakeGroup() {
	s.mu.Lock()
	ch := s.groupWake
	s.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *Service) setActiveGroupCancel(plat, chatID string, cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.groupCancels == nil {
		s.groupCancels = map[string]context.CancelFunc{}
	}
	key := plat + "\x00" + chatID
	if cancel == nil {
		delete(s.groupCancels, key)
	} else {
		s.groupCancels[key] = cancel
	}
}

func (s *Service) cancelActiveGroupTurn(plat, chatID string) {
	s.mu.Lock()
	var cancel context.CancelFunc
	if s.groupCancels != nil {
		cancel = s.groupCancels[plat+"\x00"+chatID]
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// StartGroupCoordinator launches background peer heartbeats and the multi-agent turn-taking loop
// when Service.GroupBus is configured. It returns immediately; goroutines exit when ctx is cancelled.
func (s *Service) StartGroupCoordinator(ctx context.Context) {
	s.syncKnownGroupChats(ctx)
	if s.GroupBus == nil {
		return
	}
	s.mu.Lock()
	if s.groupWake == nil {
		s.groupWake = make(chan struct{}, 1)
	}
	wake := s.groupWake
	s.mu.Unlock()

	for plat := range s.Senders {
		_ = s.GroupBus.Heartbeat(ctx, plat, s.myPeerInfo(plat))
		for grpID := range s.AllowedGroups[plat] {
			_, _ = s.GroupBus.EnsureRoom(ctx, plat, grpID, true, s.defaultGroupMode(), s.defaultGroupMaxTurns())
			_ = s.GroupBus.RegisterPeer(ctx, plat, grpID, s.myPeerInfo(plat))
		}
	}

	go func() {
		hb := time.NewTicker(25 * time.Second)
		defer hb.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-hb.C:
				for plat := range s.Senders {
					_ = s.GroupBus.Heartbeat(ctx, plat, s.myPeerInfo(plat))
				}
			}
		}
	}()

	go func() {
		poll := time.NewTicker(350 * time.Millisecond)
		defer poll.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			case <-poll.C:
			}
			s.stepGroupRooms(ctx)
		}
	}()
}

func (s *Service) stepGroupRooms(ctx context.Context) {
	if s.GroupBus == nil || s.upgrading.Load() {
		return
	}
	rooms, err := s.GroupBus.ListEnabledRooms(ctx)
	if err != nil || len(rooms) == 0 {
		return
	}
	agentID := s.myAgentID()
	for _, rm := range rooms {
		if ctx.Err() != nil {
			return
		}
		out := s.Senders[rm.Platform]
		if out == nil {
			continue
		}
		allowed := s.AllowedUsers[rm.Platform]
		if len(allowed) == 0 {
			continue
		}
		claimed, err := s.GroupBus.TryAcquireTurn(ctx, rm.Platform, rm.ChatID, agentID, allowed, group.DefaultLeaseDuration)
		if err != nil || claimed == nil {
			continue
		}
		s.runClaimedGroupTurn(ctx, out, claimed)
		// Trigger another check right away in case another room or next speaker is queued.
		s.wakeGroup()
	}
}

func (s *Service) hasVerifiedOwnerTrigger(plat string, delta []group.Message, triggerUID string) bool {
	triggerUID = strings.TrimSpace(triggerUID)
	if !s.isAllowedGroupOwner(plat, triggerUID) {
		return false
	}
	hasTriggerMsg := false
	for _, m := range delta {
		if m.SenderType != "user" {
			continue
		}
		if !s.isAllowedGroupOwner(plat, m.SenderID) {
			return false
		}
		if strings.TrimSpace(m.SenderID) == triggerUID {
			hasTriggerMsg = true
		}
	}
	return hasTriggerMsg
}

func (s *Service) runClaimedGroupTurn(parentCtx context.Context, out platform.Replier, claimed *group.ClaimedTurn) {
	plat := claimed.Room.Platform
	chatID := claimed.Room.ChatID
	agentID := s.myAgentID()
	me := s.myPeerInfo(plat)

	// Compliance & zero-trust execution gate: re-verify that the shared-bus turn was triggered
	// strictly by THIS bot instance's bound owner before invoking the backend CLI.
	triggerUID := strings.TrimSpace(claimed.TriggerUserID)
	if !s.hasVerifiedOwnerTrigger(plat, claimed.Delta, triggerUID) {
		slog.Warn("rejecting claimed group turn: owner identity re-verification failed",
			"agent", agentID, "platform", plat, "chat", chatID, "trigger_user", triggerUID)
		_, _, _ = s.GroupBus.CompleteTurn(parentCtx, plat, chatID, agentID, claimed.LeaseToken, claimed.LatestID, me.DisplayName, "", nil)
		return
	}

	if s.Store != nil && chatID != "" {
		_ = s.Store.RegisterGroupChats(parentCtx, plat, chatID)
	}

	turnCtx, cancel := context.WithCancel(parentCtx)
	s.setActiveGroupCancel(plat, chatID, cancel)
	defer func() {
		s.setActiveGroupCancel(plat, chatID, nil)
		cancel()
	}()

	// Watch stop_epoch every second and renew the lease every 15s while the CLI turn runs.
	initialEpoch := claimed.Room.StopEpoch
	go func() {
		tick := time.NewTicker(1 * time.Second)
		defer tick.Stop()
		ticks := 0
		for {
			select {
			case <-turnCtx.Done():
				return
			case <-tick.C:
				ticks++
				dur := group.DefaultLeaseDuration
				epoch, ok, err := s.GroupBus.RenewLease(parentCtx, plat, chatID, agentID, claimed.LeaseToken, dur)
				if err == nil && (!ok || epoch != initialEpoch) {
					cancel()
					return
				}
				_ = ticks
			}
		}
	}()

	mediaCtx := s.loadCachedGroupMedia(plat, chatID, claimed.Delta)
	prompt := formatGroupTurnPrompt(me, claimed, s.AllowedUsers[plat], s.canSharePeerAgentOutputs())
	prompt = withTutorGuidance(prompt, s.voiceMode(turnCtx, plat, chatID))

	syntheticIn := platform.Inbound{
		Platform:    plat,
		ChatID:      chatID,
		UserID:      triggerUID,
		IsGroup:     true,
		Text:        prompt,
		TextMessage: true,
	}
	it := item{ctx: turnCtx, baseCtx: parentCtx, in: syntheticIn, out: out}
	view := s.startProgress(turnCtx, it)

	res, err := s.chatTurnWithExtra(turnCtx, syntheticIn, out, mediaCtx.images, nil, mediaCtx.readDirs, view.onTool(turnCtx), false)
	if turnCtx.Err() != nil && parentCtx.Err() == nil {
		if view != nil {
			_ = view.Delete(parentCtx)
		}
		_, _, _ = s.GroupBus.CompleteTurn(parentCtx, plat, chatID, agentID, claimed.LeaseToken, claimed.LatestID, me.DisplayName, "", nil)
		return
	}
	if err != nil {
		slog.Error("group agent turn failed", "agent", agentID, "chat", chatID, "err", err)
		if view != nil {
			_ = view.Delete(parentCtx)
		}
		_, _, _ = s.GroupBus.CompleteTurn(parentCtx, plat, chatID, agentID, claimed.LeaseToken, claimed.LatestID, me.DisplayName, "", nil)
		return
	}

	rawText := strings.TrimSpace(res.text)
	silent := rawText == "" || rawText == noReply
	if silent {
		if view != nil {
			_ = view.Delete(parentCtx)
		}
		_, _, _ = s.GroupBus.CompleteTurn(parentCtx, plat, chatID, agentID, claimed.LeaseToken, claimed.LatestID, me.DisplayName, "", nil)
		return
	}

	replyText := cleanAgentSelfPrefix(rawText, me)
	_, updatedRoom, cErr := s.GroupBus.CompleteTurn(parentCtx, plat, chatID, agentID, claimed.LeaseToken, claimed.LatestID, me.DisplayName, replyText, nil)
	if cErr != nil {
		slog.Error("complete group turn failed", "agent", agentID, "chat", chatID, "err", cErr)
	}

	files := s.maybeAppendVoiceReply(parentCtx, syntheticIn, out, replyText, false, mediaCtx.hadVoice, res.files)
	defer s.flushFiles(parentCtx, out, chatID, "", files)
	_ = updatedRoom

	if view != nil {
		_ = view.Finish(parentCtx, replyText)
		return
	}
	s.send(parentCtx, out, chatID, replyText)
}

func formatGroupTurnPrompt(me group.PeerInfo, claimed *group.ClaimedTurn, allowedOwners map[string]struct{}, allowPeerOutputs bool) string {
	var peerLabels []string
	for _, p := range claimed.Peers {
		if strings.EqualFold(p.AgentID, me.AgentID) {
			continue
		}
		lbl := p.DisplayName
		if lbl == "" {
			lbl = p.AgentID
		}
		if p.BotUsername != "" {
			lbl += " (@" + p.BotUsername + ")"
		} else {
			lbl += " (@" + p.AgentID + ")"
		}
		peerLabels = append(peerLabels, lbl)
	}
	peersLine := "暂无其他同伴在线"
	if len(peerLabels) > 0 {
		peersLine = strings.Join(peerLabels, "、")
	}

	myLabel := me.DisplayName
	if me.BotUsername != "" {
		myLabel += " (@" + me.BotUsername + ")"
	}

	var b strings.Builder
	b.WriteString("[多 Agent 群聊上下文同步]\n")
	fmt.Fprintf(&b, "- 你的身份：%s\n", myLabel)
	fmt.Fprintf(&b, "- 同群其他 Agent：%s\n", peersLine)
	b.WriteString("- 发言准则：\n")
	b.WriteString("  1. 请直接用你自己的视角回答用户的点名提问，不要在开头给自己加「[" + me.DisplayName + "]:」前缀，也绝不要替其他 Agent 编造台词。\n")
	b.WriteString("  2. 聚焦提供准确、有增量的技术视角、事实核查或建议。\n")
	b.WriteString("  3. 本群采用纯人工点名机制，请不要在回复中 @ 其他 Agent（AI 之间的 @ 不会触发自动接力）。\n\n")
	b.WriteString("[最新群聊消息记录]\n")
	for _, m := range claimed.Delta {
		if m.SenderType == "user" {
			uid := strings.TrimSpace(m.SenderID)
			if uid == "" || len(allowedOwners) == 0 {
				continue
			}
			if _, ok := allowedOwners[uid]; !ok {
				continue
			}
		}
		if m.SenderType == "agent" && !allowPeerOutputs && !strings.EqualFold(m.SenderID, me.AgentID) {
			continue
		}
		role := m.SenderName
		if m.SenderType == "user" {
			role += " (用户)"
		}
		fmt.Fprintf(&b, "[%s]: %s\n\n", role, strings.TrimSpace(m.Content))
	}
	b.WriteString("[记录结束，现在由用户点名请你发言]")
	return b.String()
}

func cleanAgentSelfPrefix(text string, me group.PeerInfo) string {
	trimmed := strings.TrimSpace(text)
	for _, name := range []string{me.DisplayName, me.AgentID} {
		if name == "" {
			continue
		}
		for _, pfx := range []string{
			"[" + name + "]:",
			"[" + name + "]：",
			"**[" + name + "]**:",
			"**" + name + "**:",
		} {
			if len(trimmed) >= len(pfx) && strings.EqualFold(trimmed[:len(pfx)], pfx) {
				return strings.TrimSpace(trimmed[len(pfx):])
			}
		}
	}
	return trimmed
}

var _ = actions.File{}

// withProjectContext prepends bound project workspace metadata and write-permission boundaries
// for desktop chats so every requirement under a project inherits the shared project context.
func (s *Service) withProjectContext(ctx context.Context, plat, chatID, prompt string) string {
	if plat != platform.Desktop || s.Store == nil || strings.TrimSpace(chatID) == "" {
		return prompt
	}
	cc, ok, err := s.Store.ChatContext(ctx, plat, chatID)
	if err != nil || !ok {
		return prompt
	}
	rw, _ := s.writeDirsForChat(ctx, plat, chatID)
	if cc.ProjectName == "" && cc.WorkDir == "" && cc.Background == "" && len(rw) == 0 {
		return prompt
	}
	var b strings.Builder
	b.WriteString("[项目工作区上下文]\n")
	if cc.ProjectName != "" {
		fmt.Fprintf(&b, "- 项目名称：%s\n", cc.ProjectName)
	}
	if cc.ProjectID != "" {
		fmt.Fprintf(&b, "- 项目 ID：%s\n", cc.ProjectID)
	}
	if cc.WorkDir != "" {
		fmt.Fprintf(&b, "- 绑定工作目录：%s\n", cc.WorkDir)
	}
	if len(rw) > 0 {
		fmt.Fprintf(&b, "- 允许写入目录边界：%s（禁止向边界外写入）\n", strings.Join(rw, "、"))
	} else {
		b.WriteString("- 允许写入目录边界：当前未授予任何可写目录（仅只读分析）\n")
	}
	if cc.Background != "" {
		fmt.Fprintf(&b, "- 项目背景说明：\n%s\n", cc.Background)
	}
	b.WriteString("[项目工作区上下文结束]\n\n")
	b.WriteString(prompt)
	return b.String()
}

// CancelChat interrupts an active turn or queued messages for one chat (private or group)
// and reports whether any running or queued work was cancelled.
func (s *Service) CancelChat(ctx context.Context, plat, chatID string, isGroup bool) (hadWork bool) {
	if isGroup {
		s.cancelActiveGroupTurn(plat, chatID)
		if s.GroupBus != nil {
			_, busHad, _ := s.GroupBus.StopRoom(ctx, plat, chatID)
			hadWork = busHad
		}
	}
	ln := s.existingLane(plat, chatID)
	if ln != nil {
		running, queued := ln.stop()
		if running || queued > 0 {
			hadWork = true
		}
	}
	return hadWork
}

func (s *Service) existingLane(platformName, chatID string) *lane {
	key := platformName + "\x00" + chatID
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lanes == nil {
		return nil
	}
	return s.lanes[key]
}

// ConfigureDesktopGroupRoom updates this bot's membership and shared room settings for a desktop group chat.
func (s *Service) ConfigureDesktopGroupRoom(ctx context.Context, chatID string, isMember bool, enabled *bool, mode string, maxTurns int) (group.RoomState, error) {
	if s.GroupBus == nil {
		if enabled != nil {
			_ = s.setLocalGroupEnabled(ctx, platform.Desktop, chatID, *enabled)
		}
		return group.RoomState{
			Platform: platform.Desktop,
			ChatID:   chatID,
			Enabled:  enabled == nil || *enabled,
			Mode:     mode,
			MaxTurns: maxTurns,
		}, nil
	}
	defEn := true
	if enabled != nil {
		defEn = *enabled
	}
	defMode := s.defaultGroupMode()
	if strings.TrimSpace(mode) != "" {
		defMode = mode
	}
	defMax := s.defaultGroupMaxTurns()
	if maxTurns > 0 {
		defMax = maxTurns
	}
	st, err := s.GroupBus.EnsureRoom(ctx, platform.Desktop, chatID, defEn, defMode, defMax)
	if err != nil {
		return group.RoomState{}, err
	}
	if isMember {
		_ = s.GroupBus.RegisterPeer(ctx, platform.Desktop, chatID, s.myPeerInfo(platform.Desktop))
	} else {
		_ = s.GroupBus.UnregisterPeer(ctx, platform.Desktop, chatID, s.myAgentID())
	}
	if enabled != nil && st.Enabled != *enabled {
		if !*enabled {
			s.cancelActiveGroupTurn(platform.Desktop, chatID)
		}
		st, err = s.GroupBus.SetRoomEnabled(ctx, platform.Desktop, chatID, *enabled, defMode, defMax)
		if err != nil {
			return group.RoomState{}, err
		}
	}
	if strings.TrimSpace(mode) != "" {
		st, err = s.GroupBus.SetRoomMode(ctx, platform.Desktop, chatID, mode, defMax)
		if err != nil {
			return group.RoomState{}, err
		}
	}
	if maxTurns >= group.MinMaxTurns && maxTurns <= group.MaxMaxTurns {
		st, err = s.GroupBus.SetRoomMaxTurns(ctx, platform.Desktop, chatID, maxTurns)
		if err != nil {
			return group.RoomState{}, err
		}
	}
	return st, nil
}
