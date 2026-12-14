package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/store"
)

const (
	goalLiveDiscoverTimeout = 8 * time.Second
	goalSinglePageMax       = 8
	goalMultiPageSize       = 6
)

type goalOption struct {
	Goal     store.TaskGoal
	Token    string
	Label    string
	Short    string
	Keywords []string
}

func goalToken(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:4])
}

func effectiveTaskGoals(t store.Task) []store.TaskGoal {
	if len(t.TargetGoals) > 0 {
		return store.NormalizeTaskGoals(t.TargetGoals)
	}
	if chatID := strings.TrimSpace(t.TargetChatID); chatID != "" {
		plat := effectiveTaskPlatform(t)
		if plat == "" {
			return nil
		}
		return []store.TaskGoal{{
			Kind:     "channel",
			Platform: plat,
			ChatID:   chatID,
			ThreadID: strings.TrimSpace(t.TargetThreadID),
			Label:    strings.TrimSpace(t.TargetLabel),
		}}
	}
	if plat := strings.ToLower(strings.TrimSpace(t.TargetPlatform)); plat != "" {
		return []store.TaskGoal{{
			Kind:     "dm",
			Platform: plat,
		}}
	}
	return nil
}

func formatGoalLabel(g store.TaskGoal) string {
	if g.Kind == "dm" || strings.TrimSpace(g.ChatID) == "" {
		return fullPlatformName(g.Platform) + " 私聊"
	}
	plat := fullPlatformName(g.Platform)
	label := strings.TrimLeft(strings.TrimSpace(g.Label), "#＃")
	switch {
	case label != "" && g.ThreadID != "":
		if strings.Contains(label, "· #") || strings.Contains(label, "/ #") || strings.HasPrefix(label, "#") {
			return fmt.Sprintf("%s · %s", plat, label)
		}
		return fmt.Sprintf("%s · #%s", plat, label)
	case label != "":
		return fmt.Sprintf("%s · %s", plat, label)
	case g.ThreadID != "":
		return fmt.Sprintf("%s · 话题#%s", plat, g.ThreadID)
	default:
		return fmt.Sprintf("%s · 群聊 %s", plat, g.ChatID)
	}
}

func formatGoalShortButton(g store.TaskGoal) string {
	if g.Kind == "dm" || strings.TrimSpace(g.ChatID) == "" {
		return "💬 " + shortPlatformName(g.Platform) + " 私聊"
	}
	plat := shortPlatformName(g.Platform)
	label := strings.TrimLeft(strings.TrimSpace(g.Label), "#＃")
	if idx := strings.LastIndex(label, " / #"); idx >= 0 {
		if topicPart := strings.TrimSpace(label[idx+len(" / #"):]); topicPart != "" {
			label = "#" + topicPart
		}
	}
	if label == "" {
		if g.ThreadID != "" {
			label = "话题#" + g.ThreadID
		} else {
			label = g.ChatID
		}
	}
	return "📢 " + plat + "·" + label
}

func isFallbackChannelLabel(label, chatID, threadID string) bool {
	trimmed := strings.TrimSpace(label)
	if trimmed == "" {
		return true
	}
	cid := strings.TrimSpace(chatID)
	tid := strings.TrimSpace(threadID)
	if cid != "" && (trimmed == cid || trimmed == "群聊 "+cid || trimmed == "群聊"+cid) {
		return true
	}
	if tid != "" && (trimmed == tid || trimmed == "话题#"+tid || trimmed == "话题"+tid || trimmed == "#"+tid || strings.HasSuffix(trimmed, "/ #话题"+tid)) {
		return true
	}
	return false
}

func shouldReplaceGoalLabel(existingLabel, incomingLabel, chatID, threadID string) bool {
	incoming := strings.TrimSpace(incomingLabel)
	if isFallbackChannelLabel(incoming, chatID, threadID) {
		return false
	}
	existing := strings.TrimSpace(existingLabel)
	if isFallbackChannelLabel(existing, chatID, threadID) {
		return true
	}
	existingHasScope := strings.Contains(existing, " / #")
	incomingHasScope := strings.Contains(incoming, " / #")
	if incomingHasScope != existingHasScope {
		return incomingHasScope
	}
	return len([]rune(incoming)) > len([]rune(existing))
}

func upgradeGoalLabelsFromOptions(goals []store.TaskGoal, opts []goalOption) ([]store.TaskGoal, bool) {
	if len(goals) == 0 || len(opts) == 0 {
		return goals, false
	}
	byKey := make(map[string]string, len(opts))
	for _, opt := range opts {
		if opt.Goal.Kind == "channel" && !isFallbackChannelLabel(opt.Goal.Label, opt.Goal.ChatID, opt.Goal.ThreadID) {
			byKey[opt.Goal.Key()] = opt.Goal.Label
		}
	}
	out := append([]store.TaskGoal(nil), goals...)
	changed := false
	for i := range out {
		g := &out[i]
		if g.Kind != "channel" {
			continue
		}
		if realLabel, ok := byKey[g.Key()]; ok && shouldReplaceGoalLabel(g.Label, realLabel, g.ChatID, g.ThreadID) {
			g.Label = realLabel
			changed = true
		}
	}
	return out, changed
}

func (s *Service) enrichStoredTaskGoals(ctx context.Context, goals []store.TaskGoal) []store.TaskGoal {
	if len(goals) == 0 || s.Store == nil {
		return goals
	}
	needsEnrich := false
	for _, g := range goals {
		if g.Kind == "channel" && isFallbackChannelLabel(g.Label, g.ChatID, g.ThreadID) {
			needsEnrich = true
			break
		}
	}
	if !needsEnrich {
		return goals
	}
	byKey := make(map[string]string)
	if known, err := s.Store.KnownChannels(ctx, ""); err == nil {
		for _, ch := range known {
			label := buildChannelLabel(ch.ChatTitle, ch.TopicName, ch.ChatID, ch.ThreadID)
			if isFallbackChannelLabel(label, ch.ChatID, ch.ThreadID) {
				continue
			}
			key := (store.TaskGoal{Kind: "channel", Platform: ch.Platform, ChatID: ch.ChatID, ThreadID: ch.ThreadID}).Key()
			if shouldReplaceGoalLabel(byKey[key], label, ch.ChatID, ch.ThreadID) {
				byKey[key] = label
			}
		}
	}
	if dests, err := s.Store.Destinations(ctx); err == nil {
		for _, d := range dests {
			if isFallbackChannelLabel(d.DisplayName, d.ChatID, d.ThreadID) {
				continue
			}
			key := (store.TaskGoal{Kind: "channel", Platform: d.Platform, ChatID: d.ChatID, ThreadID: d.ThreadID}).Key()
			if shouldReplaceGoalLabel(byKey[key], d.DisplayName, d.ChatID, d.ThreadID) {
				byKey[key] = d.DisplayName
			}
		}
	}
	out := append([]store.TaskGoal(nil), goals...)
	for i := range out {
		g := &out[i]
		if g.Kind != "channel" {
			continue
		}
		if realLabel, ok := byKey[g.Key()]; ok && shouldReplaceGoalLabel(g.Label, realLabel, g.ChatID, g.ThreadID) {
			g.Label = realLabel
		}
	}
	return out
}

func describeGoalsList(goals []store.TaskGoal) string {
	norm := store.NormalizeTaskGoals(goals)
	if len(norm) == 0 {
		return "全平台私聊"
	}
	parts := make([]string, 0, len(norm))
	for _, g := range norm {
		parts = append(parts, formatGoalLabel(g))
	}
	return strings.Join(parts, "、")
}

func isTaskGoalSubcommand(arg string) bool {
	first, _, _ := cutFirstField(arg)
	switch strings.ToLower(first) {
	case "goal", "goals":
		return true
	default:
		return false
	}
}

func isInPlaceButtonCommand(text string) bool {
	cmd, arg, ok := parseCommand(text)
	if !ok || (cmd != "/task" && cmd != "/tasks") {
		return false
	}
	sub, rest, hasRest := cutFirstField(arg)
	if !hasRest || (strings.ToLower(sub) != "goal" && strings.ToLower(sub) != "goals") {
		return false
	}
	_, actionRest, hasAction := cutFirstField(rest)
	if !hasAction {
		return false
	}
	act, _, _ := cutFirstField(actionRest)
	switch strings.ToLower(act) {
	case "t", "p", "all", "ref", "done":
		return true
	default:
		return false
	}
}

func (s *Service) configuredPlatformsOrder() []string {
	order := []string{platform.Telegram, platform.Discord, platform.Slack, platform.Feishu, platform.DingTalk}
	seen := make(map[string]bool, len(order))
	var out []string
	for _, p := range order {
		if s.Senders[p] != nil {
			seen[p] = true
			out = append(out, p)
		}
	}
	var extras []string
	for p := range s.Senders {
		if p != "" && s.Senders[p] != nil && !seen[p] {
			extras = append(extras, p)
		}
	}
	sort.Strings(extras)
	return append(out, extras...)
}

func buildChannelLabel(chatTitle, topicName, chatID, threadID string) string {
	chatTitle = strings.TrimSpace(chatTitle)
	topicName = strings.TrimLeft(strings.TrimSpace(topicName), "#＃")
	switch {
	case chatTitle != "" && topicName != "" && !strings.EqualFold(chatTitle, topicName):
		return chatTitle + " / #" + topicName
	case topicName != "":
		return topicName
	case chatTitle != "" && threadID != "":
		return chatTitle + " / #话题" + threadID
	case chatTitle != "":
		return chatTitle
	case threadID != "":
		return "话题#" + threadID
	default:
		return "群聊 " + chatID
	}
}

func (s *Service) allowedGroupIDsForPlatform(ctx context.Context, plat string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for id := range s.AllowedGroups[plat] {
		add(id)
	}
	if s.GroupBus != nil {
		if known, err := s.GroupBus.KnownChatIDs(ctx); err == nil {
			for _, id := range known[plat] {
				add(id)
			}
		}
	}
	if s.Store != nil {
		if chs, err := s.Store.KnownChannels(ctx, plat); err == nil {
			for _, ch := range chs {
				add(ch.ChatID)
			}
		}
		if dests, err := s.Store.Destinations(ctx); err == nil {
			for _, d := range dests {
				if d.Platform == plat {
					add(d.ChatID)
				}
			}
		}
	}
	return out
}

func (s *Service) discoverTaskGoalOptions(ctx context.Context, current []store.TaskGoal, refreshLive bool) []goalOption {
	optionsByKey := make(map[string]goalOption)
	hasNamedChannel := make(map[string]bool)
	var dmOrder []string
	var chOrder []string

	addOption := func(g store.TaskGoal, extraKeywords ...string) {
		norm := store.NormalizeTaskGoals([]store.TaskGoal{g})
		if len(norm) == 0 {
			return
		}
		g = norm[0]
		if g.Kind == "channel" && !isFallbackChannelLabel(g.Label, g.ChatID, g.ThreadID) {
			hasNamedChannel[g.Platform] = true
		}
		key := g.Key()
		existing, exists := optionsByKey[key]
		if !exists {
			opt := goalOption{
				Goal:  g,
				Token: goalToken(key),
				Label: formatGoalLabel(g),
				Short: formatGoalShortButton(g),
			}
			for _, kw := range extraKeywords {
				kw = strings.TrimSpace(kw)
				if kw != "" {
					opt.Keywords = append(opt.Keywords, kw)
				}
			}
			optionsByKey[key] = opt
			if g.Kind == "dm" {
				dmOrder = append(dmOrder, key)
			} else {
				chOrder = append(chOrder, key)
			}
			return
		}
		if shouldReplaceGoalLabel(existing.Goal.Label, g.Label, g.ChatID, g.ThreadID) {
			existing.Goal.Label = strings.TrimSpace(g.Label)
			existing.Label = formatGoalLabel(existing.Goal)
			existing.Short = formatGoalShortButton(existing.Goal)
			if existing.Goal.Kind == "channel" && !isFallbackChannelLabel(existing.Goal.Label, existing.Goal.ChatID, existing.Goal.ThreadID) {
				hasNamedChannel[existing.Goal.Platform] = true
			}
		}
		for _, kw := range extraKeywords {
			kw = strings.TrimSpace(kw)
			if kw != "" {
				existing.Keywords = append(existing.Keywords, kw)
			}
		}
		optionsByKey[key] = existing
	}

	// 1. Auto-include DMs for every configured platform (and any platform present in current).
	for _, plat := range s.configuredPlatformsOrder() {
		addOption(store.TaskGoal{Kind: "dm", Platform: plat}, plat, shortPlatformName(plat), fullPlatformName(plat), plat+":dm")
	}

	// 2. Optionally query live Platform ChannelLister APIs (Discord/Slack/Feishu/TG getChat+topics).
	liveListed := make(map[string]bool)
	if refreshLive {
		for _, plat := range s.configuredPlatformsOrder() {
			lister, ok := s.Senders[plat].(platform.ChannelLister)
			if !ok {
				continue
			}
			lCtx, cancel := context.WithTimeout(ctx, goalLiveDiscoverTimeout)
			allowed := s.allowedGroupIDsForPlatform(lCtx, plat)
			items, err := lister.ListChannels(lCtx, allowed)
			cancel()
			if err != nil {
				slog.Warn("list channels for /task goal failed", "platform", plat, "err", safeErr(err))
				continue
			}
			if len(items) > 0 {
				liveListed[plat] = true
			}
			for _, item := range items {
				p := strings.ToLower(strings.TrimSpace(item.Platform))
				if p == "" {
					p = plat
				}
				chatID := strings.TrimSpace(item.ChatID)
				threadID := strings.TrimSpace(item.ThreadID)
				if chatID == "" {
					continue
				}
				if s.Store != nil {
					_ = s.Store.PutKnownChannel(ctx, store.KnownChannel{
						Platform:     p,
						ChatID:       chatID,
						ThreadID:     threadID,
						ChatTitle:    item.ChatTitle,
						TopicName:    item.TopicName,
						ParentChatID: item.ParentChatID,
					})
				}
				label := buildChannelLabel(item.ChatTitle, item.TopicName, chatID, threadID)
				addOption(store.TaskGoal{
					Kind:     "channel",
					Platform: p,
					ChatID:   chatID,
					ThreadID: threadID,
					Label:    label,
				}, item.ChatTitle, item.TopicName, label, chatID)
			}
		}
	}

	// 3. Load persisted discovered channels from SQLite known_channels.
	if s.Store != nil {
		if known, err := s.Store.KnownChannels(ctx, ""); err == nil {
			discordHasNamedKnown := liveListed[platform.Discord] || hasNamedChannel[platform.Discord]
			if !discordHasNamedKnown {
				for _, ch := range known {
					if ch.Platform == platform.Discord && (strings.TrimSpace(ch.ChatTitle) != "" || strings.TrimSpace(ch.TopicName) != "") {
						discordHasNamedKnown = true
						break
					}
				}
			}
			for _, ch := range known {
				if ch.Platform == platform.Discord && strings.TrimSpace(ch.ChatTitle) == "" && strings.TrimSpace(ch.TopicName) == "" && discordHasNamedKnown {
					continue
				}
				label := buildChannelLabel(ch.ChatTitle, ch.TopicName, ch.ChatID, ch.ThreadID)
				addOption(store.TaskGoal{
					Kind:     "channel",
					Platform: ch.Platform,
					ChatID:   ch.ChatID,
					ThreadID: ch.ThreadID,
					Label:    label,
				}, ch.ChatTitle, ch.TopicName, label, ch.ChatID)
			}
		}
		// 4. Merge manually/auto-registered destinations (destinations take priority on display alias).
		if dests, err := s.Store.Destinations(ctx); err == nil {
			for _, d := range dests {
				addOption(store.TaskGoal{
					Kind:     "channel",
					Platform: d.Platform,
					ChatID:   d.ChatID,
					ThreadID: d.ThreadID,
					Label:    d.DisplayName,
				}, d.DisplayName, d.Alias, d.ChatID)
			}
		}
	}

	// 5. Fallback entries from static AllowedGroups and GroupBus when not yet seen in known_channels.
	for plat, groups := range s.AllowedGroups {
		if len(s.Senders) > 0 && s.Senders[plat] == nil {
			continue
		}
		// Discord DISCORD_ALLOWED_GROUP_IDS may hold Guild IDs or category IDs rather than sendable channels;
		// when live ListChannels or named channels are already known for Discord, skip unverified raw IDs across
		// both initial discovery and non-live pagination/toggle callbacks.
		if plat == platform.Discord && (liveListed[plat] || hasNamedChannel[plat]) {
			continue
		}
		for rawID := range groups {
			id := strings.TrimSpace(rawID)
			if id == "" || id == "*" {
				continue
			}
			base, threadID := platform.SplitScopedChatID(id)
			addOption(store.TaskGoal{
				Kind:     "channel",
				Platform: plat,
				ChatID:   base,
				ThreadID: threadID,
				Label:    buildChannelLabel("", "", base, threadID),
			}, base)
		}
	}
	if s.GroupBus != nil {
		if known, err := s.GroupBus.KnownChatIDs(ctx); err == nil {
			for plat, ids := range known {
				if len(s.Senders) > 0 && s.Senders[plat] == nil {
					continue
				}
				if plat == platform.Discord && (liveListed[plat] || hasNamedChannel[plat]) {
					continue
				}
				for _, rawID := range ids {
					base, threadID := platform.SplitScopedChatID(rawID)
					if base == "" {
						continue
					}
					addOption(store.TaskGoal{
						Kind:     "channel",
						Platform: plat,
						ChatID:   base,
						ThreadID: threadID,
						Label:    buildChannelLabel("", "", base, threadID),
					}, base)
				}
			}
		}
	}

	// 6. Ensure all currently selected goals remain visible and toggleable.
	for _, g := range current {
		addOption(g, g.Label, g.ChatID)
	}

	sort.Slice(chOrder, func(i, j int) bool {
		a := optionsByKey[chOrder[i]]
		b := optionsByKey[chOrder[j]]
		if a.Goal.Platform != b.Goal.Platform {
			return a.Goal.Platform < b.Goal.Platform
		}
		if a.Label != b.Label {
			return a.Label < b.Label
		}
		if a.Goal.ChatID != b.Goal.ChatID {
			return a.Goal.ChatID < b.Goal.ChatID
		}
		return a.Goal.ThreadID < b.Goal.ThreadID
	})

	out := make([]goalOption, 0, len(dmOrder)+len(chOrder))
	for _, key := range dmOrder {
		out = append(out, optionsByKey[key])
	}
	for _, key := range chOrder {
		out = append(out, optionsByKey[key])
	}
	return out
}

func (s *Service) taskGoalCommand(ctx context.Context, in platform.Inbound, arg string) (string, [][]platform.Button, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return s.renderTaskGoalOverview(ctx)
	}
	scopeTok, rest, hasRest := cutFirstField(arg)
	isDefaultScope := false
	var taskID int64
	var task store.Task

	switch strings.ToLower(strings.TrimPrefix(scopeTok, "#")) {
	case "default", "def", "默认":
		isDefaultScope = true
	default:
		id, err := strconv.ParseInt(strings.TrimPrefix(scopeTok, "#"), 10, 64)
		if err != nil || id <= 0 {
			return "用法：\n- `/task goal`：选择要配置的任务或设置全局默认目标\n- `/task goal <编号>`：打开多选目标面板（可多选私聊与群聊/话题）\n- `/task goal default`：设置新建任务的默认多选目标\n- `/task goal <编号> <名称1,名称2,...>`：直接按名称或序号设置多个目标", nil, nil
		}
		t, ok, err := s.Store.TaskByID(ctx, id)
		if err != nil {
			return "", nil, err
		}
		if !ok {
			return fmt.Sprintf("没有 #%d 这个定时任务，可发 /task list 查看。", id), nil, nil
		}
		taskID = id
		task = t
	}

	var current []store.TaskGoal
	if isDefaultScope {
		var err error
		current, err = s.Store.DefaultTaskGoals(ctx)
		if err != nil {
			return "", nil, err
		}
	} else {
		current = effectiveTaskGoals(task)
	}

	scopeCmd := "default"
	if !isDefaultScope {
		scopeCmd = strconv.FormatInt(taskID, 10)
	}

	if !hasRest {
		opts := s.discoverTaskGoalOptions(ctx, current, true)
		if upgraded, changed := upgradeGoalLabelsFromOptions(current, opts); changed {
			current = upgraded
			if !isDefaultScope || s.isAdminInbound(in) {
				_ = s.saveTaskGoalsScope(ctx, isDefaultScope, taskID, current)
			}
		}
		text, btns := s.renderTaskGoalPanel(in, isDefaultScope, task, scopeCmd, current, opts, 1, "")
		return text, btns, nil
	}

	actTok, actTail, hasActTail := cutFirstField(rest)
	lowerAct := strings.ToLower(actTok)

	switch lowerAct {
	case "p":
		page := 1
		if hasActTail {
			if p, err := strconv.Atoi(strings.TrimSpace(actTail)); err == nil && p > 0 {
				page = p
			}
		}
		opts := s.discoverTaskGoalOptions(ctx, current, false)
		if upgraded, changed := upgradeGoalLabelsFromOptions(current, opts); changed {
			current = upgraded
			if !isDefaultScope || s.isAdminInbound(in) {
				_ = s.saveTaskGoalsScope(ctx, isDefaultScope, taskID, current)
			}
		}
		text, btns := s.renderTaskGoalPanel(in, isDefaultScope, task, scopeCmd, current, opts, page, "")
		return text, btns, nil

	case "ref":
		page := 1
		if hasActTail {
			if p, err := strconv.Atoi(strings.TrimSpace(actTail)); err == nil && p > 0 {
				page = p
			}
		}
		opts := s.discoverTaskGoalOptions(ctx, current, true)
		if upgraded, changed := upgradeGoalLabelsFromOptions(current, opts); changed {
			current = upgraded
			if !isDefaultScope || s.isAdminInbound(in) {
				_ = s.saveTaskGoalsScope(ctx, isDefaultScope, taskID, current)
			}
		}
		text, btns := s.renderTaskGoalPanel(in, isDefaultScope, task, scopeCmd, current, opts, page, "已刷新可用私聊与群/频道列表。")
		return text, btns, nil

	case "done":
		opts := s.discoverTaskGoalOptions(ctx, current, false)
		if upgraded, changed := upgradeGoalLabelsFromOptions(current, opts); changed {
			current = upgraded
			if !isDefaultScope || s.isAdminInbound(in) {
				_ = s.saveTaskGoalsScope(ctx, isDefaultScope, taskID, current)
			}
		}
		return renderTaskGoalDone(isDefaultScope, task, current), nil, nil

	case "all":
		if isDefaultScope && !s.isAdminInbound(in) {
			return "仅管理员可修改默认推送目标。", nil, nil
		}
		page := 1
		if hasActTail {
			if p, err := strconv.Atoi(strings.TrimSpace(actTail)); err == nil && p > 0 {
				page = p
			}
		}
		if err := s.saveTaskGoalsScope(ctx, isDefaultScope, taskID, nil); err != nil {
			return "", nil, err
		}
		opts := s.discoverTaskGoalOptions(ctx, nil, false)
		text, btns := s.renderTaskGoalPanel(in, isDefaultScope, task, scopeCmd, nil, opts, page, "已恢复为 🌐 全平台私聊推送。")
		return text, btns, nil

	case "t":
		if isDefaultScope && !s.isAdminInbound(in) {
			return "仅管理员可修改默认推送目标。", nil, nil
		}
		tok, pageStr, _ := cutFirstField(actTail)
		page := 1
		if p, err := strconv.Atoi(strings.TrimSpace(pageStr)); err == nil && p > 0 {
			page = p
		}
		opts := s.discoverTaskGoalOptions(ctx, current, false)
		var matched *goalOption
		for i := range opts {
			if opts[i].Token == tok {
				matched = &opts[i]
				break
			}
		}
		if matched == nil {
			opts = s.discoverTaskGoalOptions(ctx, current, true)
			for i := range opts {
				if opts[i].Token == tok {
					matched = &opts[i]
					break
				}
			}
		}
		if matched == nil {
			text, btns := s.renderTaskGoalPanel(in, isDefaultScope, task, scopeCmd, current, opts, page, "⚠️ 该选项已失效，请重新选择。")
			return text, btns, nil
		}
		updated, added := toggleGoalInList(current, matched.Goal)
		updated, _ = upgradeGoalLabelsFromOptions(updated, opts)
		if err := s.saveTaskGoalsScope(ctx, isDefaultScope, taskID, updated); err != nil {
			return "", nil, err
		}
		note := fmt.Sprintf("已取消：%s", matched.Label)
		if added {
			note = fmt.Sprintf("已勾选：%s", matched.Label)
		}
		if len(updated) == 0 {
			note += "（未勾选任何目标，已自动恢复为全平台私聊）"
		}
		text, btns := s.renderTaskGoalPanel(in, isDefaultScope, task, scopeCmd, updated, opts, page, note)
		return text, btns, nil
	}

	// Text-mode multi-select: e.g. `/task goal 1 tg,技术,Amazon` or `/task goal 1 1,3`
	if isDefaultScope && !s.isAdminInbound(in) {
		return "仅管理员可修改默认推送目标。", nil, nil
	}
	opts := s.discoverTaskGoalOptions(ctx, current, true)
	selected, errMsg := s.resolveTextGoalSpecs(ctx, in, rest, opts)
	if errMsg != "" {
		return errMsg, nil, nil
	}
	if err := s.saveTaskGoalsScope(ctx, isDefaultScope, taskID, selected); err != nil {
		return "", nil, err
	}
	opts = s.discoverTaskGoalOptions(ctx, selected, false)
	text, btns := s.renderTaskGoalPanel(in, isDefaultScope, task, scopeCmd, selected, opts, 1, "已更新推送目标。")
	return text, btns, nil
}

func (s *Service) renderTaskGoalOverview(ctx context.Context) (string, [][]platform.Button, error) {
	defaults, err := s.Store.DefaultTaskGoals(ctx)
	if err != nil {
		return "", nil, err
	}
	defaults = s.enrichStoredTaskGoals(ctx, defaults)
	tasks, err := s.Store.AllTasks(ctx)
	if err != nil {
		return "", nil, err
	}
	var b strings.Builder
	b.WriteString("🎯 定时任务推送目标（支持私聊与群聊/话题多选）：\n")
	fmt.Fprintf(&b, "• 新建任务默认目标：%s\n", describeGoalsList(defaults))
	if len(tasks) == 0 {
		b.WriteString("\n当前没有定时任务。可先点击下方按钮设置默认目标，或用 `/task goal default` 配置。")
		return b.String(), [][]platform.Button{{
			{Label: "⚙️ 设置默认推送目标", Command: "/task goal default", Style: platform.ButtonPrimary},
		}}, nil
	}
	b.WriteString("\n请选择要设置目标的任务：\n")
	for _, t := range tasks {
		tView := t
		if goals := effectiveTaskGoals(t); len(goals) > 0 {
			tView.TargetGoals = s.enrichStoredTaskGoals(ctx, goals)
		}
		fmt.Fprintf(&b, "• #%d %s → %s\n", t.ID, t.Summary, describeTaskDestination(tView))
	}
	rows := [][]platform.Button{{
		{Label: "⚙️ 设置默认推送目标", Command: "/task goal default", Style: platform.ButtonPrimary},
	}}
	var curRow []platform.Button
	const maxTaskRows = 4
	for _, t := range tasks {
		if len(rows) >= 1+maxTaskRows {
			break
		}
		curRow = append(curRow, platform.Button{
			Label:   shortButtonTitle(fmt.Sprintf("🎯 #%d %s", t.ID, t.Summary), 18),
			Command: fmt.Sprintf("/task goal %d", t.ID),
			Style:   platform.ButtonSecondary,
		})
		if len(curRow) == 2 {
			rows = append(rows, curRow)
			curRow = nil
		}
	}
	if len(curRow) > 0 && len(rows) < 1+maxTaskRows {
		rows = append(rows, curRow)
	}
	return strings.TrimSpace(b.String()), rows, nil
}

func (s *Service) saveTaskGoalsScope(ctx context.Context, isDefault bool, taskID int64, goals []store.TaskGoal) error {
	if isDefault {
		return s.Store.SetDefaultTaskGoals(ctx, goals)
	}
	_, err := s.Store.SetTaskGoals(ctx, taskID, goals)
	return err
}

func toggleGoalInList(current []store.TaskGoal, target store.TaskGoal) ([]store.TaskGoal, bool) {
	key := target.Key()
	var out []store.TaskGoal
	removed := false
	for _, g := range current {
		if g.Key() == key {
			removed = true
			continue
		}
		out = append(out, g)
	}
	if removed {
		return store.NormalizeTaskGoals(out), false
	}
	out = append(out, target)
	return store.NormalizeTaskGoals(out), true
}

func renderTaskGoalDone(isDefault bool, task store.Task, current []store.TaskGoal) string {
	if isDefault {
		return fmt.Sprintf("✅ 已保存新建任务默认推送目标：%s。", describeGoalsList(current))
	}
	return fmt.Sprintf("✅ 已保存 #%d（%s）推送目标：%s。", task.ID, task.Summary, describeGoalsList(current))
}

func goalPageBounds(total, page int) (start, end, curPage, totalPages int) {
	if total <= 0 {
		return 0, 0, 1, 1
	}
	if total <= goalSinglePageMax {
		return 0, total, 1, 1
	}
	totalPages = (total + goalMultiPageSize - 1) / goalMultiPageSize
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	start = (page - 1) * goalMultiPageSize
	end = start + goalMultiPageSize
	if end > total {
		end = total
	}
	return start, end, page, totalPages
}

func (s *Service) renderTaskGoalPanel(in platform.Inbound, isDefault bool, task store.Task, scopeCmd string, current []store.TaskGoal, opts []goalOption, page int, notice string) (string, [][]platform.Button) {
	selectedMap := make(map[string]bool, len(current))
	for _, g := range current {
		selectedMap[g.Key()] = true
	}
	var b strings.Builder
	if isDefault {
		b.WriteString("🎯 设置新建任务默认推送目标（多选）\n")
	} else {
		fmt.Fprintf(&b, "🎯 设置任务 #%d 推送目标（多选）：%s\n", task.ID, task.Summary)
	}
	fmt.Fprintf(&b, "当前生效：%s\n", describeGoalsList(current))
	if notice != "" {
		fmt.Fprintf(&b, "💡 %s\n", notice)
	}
	if len(opts) == 0 {
		b.WriteString("\n暂未发现可用频道。")
		return b.String(), [][]platform.Button{{
			{Label: "🔄 刷新列表", Command: fmt.Sprintf("/task goal %s ref 1", scopeCmd), Style: platform.ButtonSecondary},
			{Label: "✅ 完成", Command: fmt.Sprintf("/task goal %s done", scopeCmd), Style: platform.ButtonPrimary},
		}}
	}

	start, end, curPage, totalPages := goalPageBounds(len(opts), page)
	b.WriteString("\n点击下方按钮可多选切换（或发送 `/task goal " + scopeCmd + " 1,2` 按序号批量选择）：\n")
	hasTGGroupOrTopic := false
	for _, opt := range opts {
		if opt.Goal.Platform == platform.Telegram && opt.Goal.Kind == "channel" {
			hasTGGroupOrTopic = true
			break
		}
	}
	for idx := start; idx < end; idx++ {
		opt := opts[idx]
		mark := "⬜"
		if selectedMap[opt.Goal.Key()] {
			mark = "✅"
		}
		fmt.Fprintf(&b, "%d. %s %s\n", idx+1, mark, opt.Label)
	}
	if totalPages > 1 {
		fmt.Fprintf(&b, "（第 %d/%d 页，共 %d 个可选频道）\n", curPage, totalPages, len(opts))
	}
	if !hasTGGroupOrTopic && (s.Senders[platform.Telegram] != nil || in.Platform == platform.Telegram) {
		b.WriteString("提示：Telegram 群/话题受限于 Bot API，在对应群或话题中发送任意消息后会自动出现在此处。\n")
	}

	var rows [][]platform.Button
	var curRow []platform.Button
	for idx := start; idx < end; idx++ {
		opt := opts[idx]
		isSel := selectedMap[opt.Goal.Key()]
		prefix := "⬜ "
		style := platform.ButtonSecondary
		if isSel {
			prefix = "✅ "
			style = platform.ButtonSuccess
		}
		btn := platform.Button{
			Label:   prefix + shortButtonTitle(opt.Short, 28),
			Command: fmt.Sprintf("/task goal %s t %s %d", scopeCmd, opt.Token, curPage),
			Style:   style,
		}
		curRow = append(curRow, btn)
		if len(curRow) == 2 {
			rows = append(rows, curRow)
			curRow = nil
		}
	}
	if len(curRow) > 0 {
		rows = append(rows, curRow)
	}
	if totalPages > 1 {
		var navRow []platform.Button
		if curPage > 1 {
			navRow = append(navRow, platform.Button{
				Label:   fmt.Sprintf("⬅️ 上一页 (%d/%d)", curPage-1, totalPages),
				Command: fmt.Sprintf("/task goal %s p %d", scopeCmd, curPage-1),
				Style:   platform.ButtonPrimary,
			})
		}
		if curPage < totalPages {
			navRow = append(navRow, platform.Button{
				Label:   fmt.Sprintf("下一页 (%d/%d) ➡️", curPage+1, totalPages),
				Command: fmt.Sprintf("/task goal %s p %d", scopeCmd, curPage+1),
				Style:   platform.ButtonPrimary,
			})
		}
		if len(navRow) > 0 {
			rows = append(rows, navRow)
		}
	}
	allLabel := "🌐 全平台私聊"
	allStyle := platform.ButtonSecondary
	if len(current) == 0 {
		allLabel = "✓ 🌐 全平台私聊"
		allStyle = platform.ButtonSuccess
	}
	rows = append(rows, []platform.Button{
		{Label: allLabel, Command: fmt.Sprintf("/task goal %s all %d", scopeCmd, curPage), Style: allStyle},
		{Label: "🔄 刷新", Command: fmt.Sprintf("/task goal %s ref %d", scopeCmd, curPage), Style: platform.ButtonSecondary},
		{Label: "✅ 完成", Command: fmt.Sprintf("/task goal %s done", scopeCmd), Style: platform.ButtonPrimary},
	})
	return strings.TrimSpace(b.String()), rows
}

func splitGoalSpecs(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || r == '、' || r == ';' || r == '；' || unicode.IsSpace(r)
	})
}

func (s *Service) resolveTextGoalSpecs(ctx context.Context, in platform.Inbound, raw string, opts []goalOption) ([]store.TaskGoal, string) {
	tokens := splitGoalSpecs(raw)
	if len(tokens) == 0 {
		return nil, "请提供至少一个目标名称或序号（或用 `all` 恢复全平台私聊）。"
	}
	var out []store.TaskGoal
	for _, tok := range tokens {
		clean := strings.TrimLeft(strings.TrimSpace(tok), "#＃")
		if clean == "" {
			continue
		}
		lower := strings.ToLower(clean)
		switch lower {
		case "all", "both", "全平台", "全平台私聊", "全部", "双端", "双平台":
			if len(tokens) == 1 {
				return nil, ""
			}
			for _, p := range s.configuredPlatformsOrder() {
				out = append(out, store.TaskGoal{Kind: "dm", Platform: p})
			}
			continue
		case "here", "current", "this", "当前", "当前话题", "本话题", "这个话题", "当前群", "本群", "当前频道", "这里":
			if !in.IsGroup && strings.TrimSpace(in.ThreadID) == "" {
				out = append(out, store.TaskGoal{Kind: "dm", Platform: in.Platform})
				continue
			}
			dest, errMsg := s.resolveTaskDestinationSpec(ctx, in, "", "here")
			if errMsg != "" {
				return nil, errMsg
			}
			out = append(out, store.TaskGoal{
				Kind:     "channel",
				Platform: dest.platform,
				ChatID:   dest.chatID,
				ThreadID: dest.threadID,
				Label:    dest.label,
			})
			continue
		case "dm", "private", "私聊", "私信":
			out = append(out, store.TaskGoal{Kind: "dm", Platform: in.Platform})
			continue
		}
		if idx, err := strconv.Atoi(clean); err == nil && idx >= 1 && idx <= len(opts) {
			out = append(out, opts[idx-1].Goal)
			continue
		}
		// Platform DM shorthand: "tg", "tg:dm", "discord", etc., only when no destination bears that exact alias.
		if plat, ok := parseTaskTargetPlatform(strings.TrimSuffix(lower, ":dm")); ok && plat != "" {
			hasAlias := false
			if s.Store != nil && !strings.HasSuffix(lower, ":dm") {
				if found, fErr := s.Store.FindDestinations(ctx, "", clean); fErr == nil && len(found) > 0 {
					hasAlias = true
				}
			}
			if !hasAlias {
				if msg := s.checkTargetPlatform(plat); msg != "" {
					return nil, msg
				}
				out = append(out, store.TaskGoal{Kind: "dm", Platform: plat})
				continue
			}
		}
		if matched, ok := matchGoalOptionByText(clean, opts); ok {
			out = append(out, matched.Goal)
			continue
		}
		dest, errMsg := s.resolveTaskDestinationSpec(ctx, in, "", clean)
		if errMsg != "" {
			return nil, errMsg
		}
		out = append(out, store.TaskGoal{
			Kind:     "channel",
			Platform: dest.platform,
			ChatID:   dest.chatID,
			ThreadID: dest.threadID,
			Label:    dest.label,
		})
	}
	return store.NormalizeTaskGoals(out), ""
}

func matchGoalOptionByText(query string, opts []goalOption) (goalOption, bool) {
	q := strings.ToLower(strings.TrimLeft(strings.TrimSpace(query), "#＃"))
	if q == "" {
		return goalOption{}, false
	}
	var platHint string
	if prefix, after, ok := strings.Cut(q, ":"); ok {
		if p, valid := parseTaskTargetPlatform(prefix); valid && p != "" && strings.TrimSpace(after) != "" {
			platHint = p
			q = strings.TrimLeft(strings.TrimSpace(after), "#＃")
		}
	}
	// Exact match pass first, then substring match.
	for _, opt := range opts {
		if platHint != "" && opt.Goal.Platform != platHint {
			continue
		}
		if strings.ToLower(opt.Goal.Label) == q || strings.ToLower(opt.Goal.ChatID) == q {
			return opt, true
		}
		for _, kw := range opt.Keywords {
			if strings.ToLower(kw) == q {
				return opt, true
			}
		}
	}
	for _, opt := range opts {
		if platHint != "" && opt.Goal.Platform != platHint {
			continue
		}
		if strings.Contains(strings.ToLower(opt.Label), q) {
			return opt, true
		}
		for _, kw := range opt.Keywords {
			if strings.Contains(strings.ToLower(kw), q) {
				return opt, true
			}
		}
	}
	return goalOption{}, false
}
