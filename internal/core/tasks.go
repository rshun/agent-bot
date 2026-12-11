package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/rshun/agent-bot/internal/actions"
	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/media"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/schedule"
	"github.com/rshun/agent-bot/internal/store"
)

const taskUsage = `用法：
/task 每天早上九点总结科技新闻
    用一句话创建定时任务（默认全平台私聊推送；可加 -p tg|dc|slack|feishu|dingtalk 仅推单平台，或加 -d <话题名|here> 推到指定群/话题，也可直接说「发到技术话题」「发到 Amazon 话题」）
/task cron [-p 平台] [-d 话题名|here] 30 9 1 * * 汇总上月账单
    直接用标准 5 段 Cron 表达式创建定时任务
/task 取消明天的定时任务 / 暂停定时任务 / 把任务1改发到技术话题
    用自然语言跳过下次、暂停、恢复、删除、改时间或切换推送平台/话题位置
/task list
    查看定时任务与每条任务的推送目的地
/task run 编号
    立即试跑一次定时任务
/task dest 编号 <话题名|here|dm|all>
    单独设置某条定时任务推送到指定话题（如 Amazon、技术）、当前话题（here）或恢复私聊（dm / all）
/task dest bind <名称>  （或 /dest bind <名称>）
    在某个群或话题内将当前位置登记为命名目的地（Telegram 话题群也会自动识别话题名）
/task dest list
    查看已登记的全部群/话题推送目的地
/task platform 编号 <tg|dc|slack|feishu|dingtalk|all>
    设置任务仅推送单平台私聊或恢复全平台私聊推送（all）
/task pause 编号 / /task resume 编号 / /task skip 编号
    暂停、恢复或跳过下次定时任务
/task del 编号
    删除定时任务
/task script [-p 平台] [-d 话题名|here] 59 7 * * 1-5 /home/codex/bin/job.py 工作日早餐下单
    创建脚本任务：到点直接运行本机脚本（不调用 Codex、不占会话），脚本须放在 SCRIPT_DIRS 目录内
/task bind 编号 /home/codex/bin/job.py
    把已有定时任务改为运行脚本（保留原时间）；/task unbind 编号 恢复为 Codex 指令任务`

const notUnderstood = "没看懂时间，请换个说法。"

var errNotTask = errors.New("not a task request")

// missedGrace separates a run the scheduler is about to pick up from one missed while the bot was down.
const missedGrace = time.Minute

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) location() *time.Location {
	if s.Location != nil {
		return s.Location
	}
	return time.Local
}

func (s *Service) taskLimit() int {
	if s.TaskLimit < 1 {
		return 20
	}
	return s.TaskLimit
}

func (s *Service) minInterval() time.Duration {
	if s.TaskMinInterval <= 0 {
		return time.Hour
	}
	return s.TaskMinInterval
}

func (s *Service) taskCommand(ctx context.Context, in platform.Inbound, out platform.Replier, arg string, onTool func(engine.ToolUse)) (string, []actions.File, [][]platform.Button, error) {
	flags, cleanArg, flagErr := trimLeadingTaskFlags(arg)
	if flagErr != "" {
		return flagErr, nil, nil, nil
	}
	hasExplicitFlag := flags.hasPlat || flags.hasDest
	fields := strings.Fields(cleanArg)
	if !hasExplicitFlag && len(fields) > 1 && (fields[0] == "cron" || fields[0] == "script") {
		_, afterSub, _ := cutFirstField(cleanArg)
		subFlags, subRest, subErr := trimLeadingTaskFlags(afterSub)
		if subErr != "" {
			return subErr, nil, nil, nil
		}
		if subFlags.hasPlat || subFlags.hasDest {
			flags = subFlags
			hasExplicitFlag = true
			fields = append([]string{fields[0]}, strings.Fields(subRest)...)
		}
	}
	switch {
	case len(fields) == 0:
		return taskUsage, nil, nil, nil
	case !hasExplicitFlag && len(fields) == 1 && fields[0] == "list":
		reply, btns, err := s.taskList(ctx, in)
		return reply, nil, btns, err
	case !hasExplicitFlag && (fields[0] == "dest" || fields[0] == "destination" || fields[0] == "topic"):
		_, restDest, _ := cutFirstField(cleanArg)
		reply, err := s.destCommand(ctx, in, restDest)
		return reply, nil, nil, err
	case !hasExplicitFlag && (fields[0] == "run" || fields[0] == "pause" || fields[0] == "resume" || fields[0] == "skip") && len(fields) == 2:
		action := fields[0]
		id, err := strconv.ParseInt(strings.TrimPrefix(fields[1], "#"), 10, 64)
		if err != nil {
			reply, files, createErr := s.taskCreateWithFlags(ctx, in, out, cleanArg, taskFlags{}, onTool)
			return reply, files, nil, createErr
		}
		existing, err := s.Store.AllTasks(ctx)
		if err != nil {
			return "", nil, nil, err
		}
		reply, files, manageErr := s.taskManage(ctx, in, out, existing, schedule.Parsed{Action: action, TaskID: id}, s.now(), onTool)
		return reply, files, nil, manageErr
	case !hasExplicitFlag && fields[0] == "del" && len(fields) == 2:
		id, err := strconv.ParseInt(strings.TrimPrefix(fields[1], "#"), 10, 64)
		if err != nil {
			reply, files, createErr := s.taskCreateWithFlags(ctx, in, out, cleanArg, taskFlags{}, onTool)
			return reply, files, nil, createErr
		}
		removed, err := s.Store.DeleteTaskByID(ctx, id)
		if err != nil {
			return "", nil, nil, err
		}
		if !removed {
			return "没有这个任务。", nil, nil, nil
		}
		warn := s.syncScheduler(ctx)
		return fmt.Sprintf("已删除 #%d。", id) + warn, nil, nil, nil
	case !hasExplicitFlag && (fields[0] == "del" || fields[0] == "pause" || fields[0] == "resume" || fields[0] == "skip") && len(fields) == 1:
		return taskUsage, nil, nil, nil
	case !hasExplicitFlag && (fields[0] == "platform" || fields[0] == "target") && (len(fields) == 2 || len(fields) == 3):
		rawTarget := ""
		if len(fields) == 3 {
			rawTarget = fields[2]
		}
		reply, err := s.taskSetPlatform(ctx, fields[1], rawTarget)
		return reply, nil, nil, err
	case !hasExplicitFlag && (fields[0] == "platform" || fields[0] == "target"):
		return "用法：`/task platform <编号> <tg|dc|slack|feishu|dingtalk|all>`（或用 `/task dest <编号> <话题名|here|dm>` 指定具体群/话题推送位置）", nil, nil, nil
	case fields[0] == "cron" && len(fields) >= 7:
		reply, err := s.taskCreateRawCronWithFlags(ctx, in, fields[1:6], strings.Join(fields[6:], " "), flags)
		return reply, nil, nil, err
	case fields[0] == "cron":
		return "用法：`/task cron [-p 平台] [-d 话题名|here] <分> <时> <日> <月> <周> <指令内容>`（例如：`/task cron -d 技术 30 9 1 * * 汇总上月账单`）", nil, nil, nil
	case fields[0] == "script" && len(fields) >= 7:
		reply, err := s.taskCreateScriptWithFlags(ctx, in, fields[1:6], fields[6], strings.Join(fields[7:], " "), flags)
		return reply, nil, nil, err
	case fields[0] == "script":
		return "用法：`/task script [-p 平台] [-d 话题名|here] <分> <时> <日> <月> <周> <脚本绝对路径> [说明]`（例如：`/task script -d Amazon 59 7 * * 1-5 /home/codex/bin/auto_breakfast.py 工作日早餐下单`）", nil, nil, nil
	case !hasExplicitFlag && fields[0] == "bind" && len(fields) == 3:
		reply, err := s.taskBindScript(ctx, fields[1], fields[2])
		return reply, nil, nil, err
	case !hasExplicitFlag && fields[0] == "unbind" && len(fields) == 2:
		reply, err := s.taskBindScript(ctx, fields[1], "")
		return reply, nil, nil, err
	case !hasExplicitFlag && (fields[0] == "bind" || fields[0] == "unbind"):
		return "用法：`/task bind <编号> <脚本绝对路径>` 或 `/task unbind <编号>`", nil, nil, nil
	default:
		reply, files, err := s.taskCreateWithFlags(ctx, in, out, cleanArg, flags, onTool)
		if errors.Is(err, errNotTask) {
			return notUnderstood, nil, nil, nil
		}
		return reply, files, nil, err
	}
}

func (s *Service) taskList(ctx context.Context, _ platform.Inbound) (string, [][]platform.Button, error) {
	tasks, err := s.Store.AllTasks(ctx)
	if err != nil {
		return "", nil, err
	}
	if len(tasks) == 0 {
		return "当前没有定时任务。", nil, nil
	}
	var b strings.Builder
	b.WriteString("定时任务（默认全平台私聊推送，可按任务单独指定平台或群/话题位置）：\n")
	for _, t := range tasks {
		mark, tail := formatTaskListDestination(t)
		if t.Paused {
			fmt.Fprintf(&b, "#%d%s %s（已暂停）%s\n", t.ID, mark, t.Summary, tail)
			continue
		}
		fmt.Fprintf(&b, "#%d%s %s（下次 %s）%s\n", t.ID, mark, t.Summary, t.NextRun.In(s.location()).Format("01-02 15:04"), tail)
	}
	return strings.TrimSpace(b.String()), taskListButtons(tasks), nil
}

func (s *Service) taskCreateWithProgress(ctx context.Context, in platform.Inbound, out platform.Replier, text, forcedPlat string, hasForcedPlat bool, onTool func(engine.ToolUse)) (string, []actions.File, error) {
	return s.taskCreateWithFlags(ctx, in, out, text, taskFlags{
		targetPlat: forcedPlat,
		hasPlat:    hasForcedPlat,
	}, onTool)
}

func (s *Service) taskCreateWithFlags(ctx context.Context, in platform.Inbound, out platform.Replier, text string, flags taskFlags, onTool func(engine.ToolUse)) (string, []actions.File, error) {
	existing, err := s.Store.AllTasks(ctx)
	if err != nil {
		return "", nil, err
	}
	if len(existing) >= s.taskLimit() && !looksLikeTaskManage(text) {
		return fmt.Sprintf("这个聊天最多 %d 个定时任务，先用 /task del 删掉一些。", s.taskLimit()), nil, nil
	}
	chat, err := s.Store.Chat(ctx, in.Platform, in.ChatID)
	if err != nil {
		return "", nil, err
	}
	sessionID, err := newUUID()
	if err != nil {
		return "", nil, err
	}
	now := s.now()
	existingSpecs := make([]schedule.ExistingTask, len(existing))
	for i, t := range existing {
		existingSpecs[i] = schedule.ExistingTask{
			ID:             t.ID,
			Summary:        t.Summary,
			Prompt:         t.Prompt,
			TargetPlatform: t.TargetPlatform,
			TargetLabel:    t.TargetLabel,
			NextRun:        t.NextRun,
			Paused:         t.Paused,
		}
	}
	var knownDestLabels []string
	if s.Store != nil {
		if dests, dErr := s.Store.Destinations(ctx); dErr == nil {
			for _, d := range dests {
				knownDestLabels = append(knownDestLabels, fmt.Sprintf("%s (%s)", d.DisplayName, d.Platform))
			}
		}
	}
	curTopic := s.currentInboundTopicLabel(ctx, in)
	candidates := s.planModelCandidates(ctx, chat.Model)
	parseModel := chat.Model
	if len(candidates) > 0 {
		parseModel = candidates[0]
	}
	// Parsing runs in a throwaway session so it never touches the chat's context.
	parseOpts := engine.ReplyOptions{
		SessionID:  sessionID,
		NewSession: true,
		Model:      parseModel,
		Prompt:     schedule.PromptWithDestinations(in.Platform, curTopic, knownDestLabels, text, now, s.location(), existingSpecs...),
		JSONSchema: schedule.Schema,
	}
	triedParse := map[string]bool{strings.ToLower(parseOpts.Model): true}
	result, err := s.Engine.Reply(ctx, parseOpts)
	if err != nil && isModelUnavailableError(err) {
		if nextModel, ok := s.tryHealChatModel(ctx, in.Platform, in.ChatID, parseOpts.Model); ok {
			parseOpts.Model = nextModel
			triedParse[strings.ToLower(nextModel)] = true
			result, err = s.Engine.Reply(ctx, parseOpts)
		}
	}
	for err != nil && isRateLimitOrQuotaError(err) {
		s.markModelCooldown(parseOpts.Model)
		nextCand := ""
		for _, c := range candidates {
			if !triedParse[strings.ToLower(c)] {
				nextCand = c
				break
			}
		}
		if nextCand == "" {
			break
		}
		triedParse[strings.ToLower(nextCand)] = true
		parseOpts.Model = nextCand
		result, err = s.Engine.Reply(ctx, parseOpts)
	}
	if err != nil {
		return "", nil, err
	}
	parsed, err := schedule.Decode(result.Structured, result.Text)
	if err != nil {
		slog.Warn("schedule decode failed", "err", err)
		return notUnderstood, nil, nil
	}
	if parsed.Action == "none" {
		return "", nil, errNotTask
	}
	if parsed.Error != "" {
		return notUnderstood + "（" + parsed.Error + "）", nil, nil
	}
	if flags.hasPlat {
		if flags.targetPlat == "" {
			parsed.TargetPlatform = "all"
		} else {
			parsed.TargetPlatform = flags.targetPlat
		}
	}
	if flags.hasDest {
		parsed.TargetDestination = flags.targetDest
	}
	switch parsed.Action {
	case "skip", "pause", "resume", "delete", "run", "update":
		return s.taskManage(ctx, in, out, existing, parsed, now, onTool)
	}
	if len(existing) >= s.taskLimit() {
		return fmt.Sprintf("这个聊天最多 %d 个定时任务，先用 /task del 删掉一些。", s.taskLimit()), nil, nil
	}
	if strings.TrimSpace(parsed.Prompt) == "" {
		return notUnderstood + "（没有说要做什么）", nil, nil
	}
	if err := parsed.Validate(now, s.location(), s.minInterval()); err != nil {
		return notUnderstood + "（" + err.Error() + "）", nil, nil
	}
	next, ok := parsed.Next(now, s.location())
	if !ok {
		return notUnderstood + "（这个时间已经过去了）", nil, nil
	}
	targetPlat := resolveParsedTargetPlatform(parsed.TargetPlatform, "")
	var targetChatID, targetThreadID, targetLabel string
	if strings.TrimSpace(parsed.TargetDestination) != "" && !strings.EqualFold(parsed.TargetDestination, "dm") {
		dest, errMsg := s.resolveTaskDestinationSpec(ctx, in, targetPlat, parsed.TargetDestination)
		if errMsg != "" {
			return errMsg, nil, nil
		}
		targetPlat = dest.platform
		targetChatID = dest.chatID
		targetThreadID = dest.threadID
		targetLabel = dest.label
	}
	if msg := s.checkTargetPlatform(targetPlat); msg != "" {
		return msg, nil, nil
	}
	spec, err := json.Marshal(parsed.Spec)
	if err != nil {
		return "", nil, err
	}
	summary := strings.TrimRight(strings.TrimSpace(parsed.Summary), "。.")
	if summary == "" {
		summary = parsed.Prompt
	}
	originChatID := in.PhysicalChatID()
	if targetChatID == "" {
		var dmErr error
		originChatID, dmErr = s.resolveTaskOriginChat(ctx, in)
		if dmErr != nil {
			return "⚠️ " + dmErr.Error(), nil, nil
		}
	}
	newTask := store.Task{
		Platform:       in.Platform,
		ChatID:         originChatID,
		UserID:         in.UserID,
		Spec:           string(spec),
		Prompt:         parsed.Prompt,
		Summary:        summary,
		NextRun:        next,
		TargetPlatform: targetPlat,
		TargetChatID:   targetChatID,
		TargetThreadID: targetThreadID,
		TargetLabel:    targetLabel,
	}
	id, err := s.Store.AddTask(ctx, newTask)
	if err != nil {
		return "", nil, err
	}
	warn := s.syncScheduler(ctx)
	return fmt.Sprintf("已创建 #%d：%s。下次执行：%s。%s", id, summary, next.In(s.location()).Format("01-02 15:04"), formatTaskDeliverySuffix(newTask)) + warn, nil, nil
}

func (s *Service) taskManage(ctx context.Context, in platform.Inbound, out platform.Replier, existing []store.Task, parsed schedule.Parsed, now time.Time, onTool func(engine.ToolUse)) (string, []actions.File, error) {
	if len(existing) == 0 {
		return "这个聊天没有定时任务。", nil, nil
	}
	targetID := parsed.TaskID
	if targetID == 0 && len(existing) == 1 {
		targetID = existing[0].ID
	}
	var target *store.Task
	for i := range existing {
		if existing[i].ID == targetID {
			target = &existing[i]
			break
		}
	}
	if target == nil {
		if targetID > 0 {
			return fmt.Sprintf("没有 #%d 这个定时任务，可发 /task list 查看。", targetID), nil, nil
		}
		return "请说明要操作哪个定时任务，或先发 /task list 查看。", nil, nil
	}
	switch parsed.Action {
	case "run":
		if target.Script != "" {
			return s.startScriptTrial(*target), nil, nil
		}
		targetPinnedElsewhere := target.TargetChatID != "" &&
			(effectiveTaskPlatform(*target) != in.Platform || platform.FormatScopedChatID(target.TargetChatID, target.TargetThreadID) != in.ChatID)
		if targetPinnedElsewhere || (target.TargetChatID == "" && target.TargetPlatform != "" && target.TargetPlatform != in.Platform) {
			primary, ok := s.primaryTaskTarget(ctx, *target)
			if !ok {
				return fmt.Sprintf("⚠️ 无法推送到 %s（未配置对应机器人或未找到接收会话）。", describeTaskDestination(*target)), nil, nil
			}
			runIn := platform.Inbound{
				Platform:    primary.Platform,
				ChatID:      primary.ChatID,
				UserID:      target.UserID,
				Text:        target.Prompt,
				TextMessage: true,
			}
			reply, files, silent := s.runTaskWithProgress(ctx, runIn, primary.Sender, *target, onTool)
			if silent {
				return taskHeader(*target) + "\n\n本次试跑执行正常，无结果产出（正式定时触发时将静默跳过推送）。", nil, nil
			}
			s.deliverTask(ctx, *target, primary.Platform, primary.ChatID, primary.Sender, reply, files)
			return fmt.Sprintf("已试跑 #%d（%s），结果已仅推送至 %s。", target.ID, target.Summary, describeTaskDestination(*target)), nil, nil
		}
		runIn := platform.Inbound{
			Platform:    in.Platform,
			ChatID:      in.ChatID,
			UserID:      in.UserID,
			MessageID:   in.MessageID,
			Text:        target.Prompt,
			TextMessage: true,
		}
		reply, files, silent := s.runTaskWithProgress(ctx, runIn, out, *target, onTool)
		if silent {
			return taskHeader(*target) + "\n\n本次试跑执行正常，无结果产出（正式定时触发时将静默跳过推送）。", nil, nil
		}
		s.mirrorTaskToPeers(ctx, *target, in.Platform, reply, files)
		return reply, files, nil
	case "update":
		newTargetPlat := resolveParsedTargetPlatform(parsed.TargetPlatform, target.TargetPlatform)
		newChatID := target.TargetChatID
		newThreadID := target.TargetThreadID
		newLabel := target.TargetLabel
		destChanged := false
		if strings.TrimSpace(parsed.TargetDestination) != "" {
			if strings.EqualFold(parsed.TargetDestination, "dm") {
				newChatID, newThreadID, newLabel = "", "", ""
				if parsed.TargetPlatform == "" {
					newTargetPlat = target.TargetPlatform
				}
				destChanged = true
			} else {
				hintPlat := ""
				if parsed.TargetPlatform != "" && parsed.TargetPlatform != "all" {
					hintPlat = newTargetPlat
				}
				dest, errMsg := s.resolveTaskDestinationSpec(ctx, in, hintPlat, parsed.TargetDestination)
				if errMsg != "" {
					return errMsg, nil, nil
				}
				newTargetPlat = dest.platform
				newChatID = dest.chatID
				newThreadID = dest.threadID
				newLabel = dest.label
				destChanged = true
			}
		} else if parsed.TargetPlatform != "" {
			newChatID, newThreadID, newLabel = "", "", ""
			destChanged = true
		}
		if msg := s.checkTargetPlatform(newTargetPlat); msg != "" {
			return msg, nil, nil
		}
		updatedPreview := *target
		updatedPreview.TargetPlatform = newTargetPlat
		updatedPreview.TargetChatID = newChatID
		updatedPreview.TargetThreadID = newThreadID
		updatedPreview.TargetLabel = newLabel

		if parsed.Kind == "" && (parsed.TargetPlatform != "" || destChanged) && strings.TrimSpace(parsed.Prompt) == "" {
			if _, err := s.Store.SetTaskDestination(ctx, target.ID, newTargetPlat, newChatID, newThreadID, newLabel); err != nil {
				return "", nil, err
			}
			if newChatID != "" {
				return fmt.Sprintf("已设置 #%d（%s）仅推送至 %s。", target.ID, target.Summary, describeTaskDestination(updatedPreview)), nil, nil
			}
			if newTargetPlat == "" {
				return fmt.Sprintf("已设置 #%d（%s）为全平台推送。", target.ID, target.Summary), nil, nil
			}
			return fmt.Sprintf("已设置 #%d（%s）仅推送 %s。", target.ID, target.Summary, fullPlatformName(newTargetPlat)), nil, nil
		}
		specStr := target.Spec
		next := target.NextRun
		if parsed.Kind != "" {
			if err := parsed.Validate(now, s.location(), s.minInterval()); err != nil {
				return notUnderstood + "（" + err.Error() + "）", nil, nil
			}
			var ok bool
			next, ok = parsed.Next(now, s.location())
			if !ok {
				return notUnderstood + "（这个时间已经过去了）", nil, nil
			}
			specBytes, err := json.Marshal(parsed.Spec)
			if err != nil {
				return "", nil, err
			}
			specStr = string(specBytes)
		} else if strings.TrimSpace(parsed.Prompt) == "" {
			return notUnderstood + "（不支持这种时间规则）", nil, nil
		}
		prompt := strings.TrimSpace(parsed.Prompt)
		if prompt == "" {
			prompt = target.Prompt
		}
		summary := strings.TrimRight(strings.TrimSpace(parsed.Summary), "。.")
		if summary == "" {
			summary = target.Summary
		}
		if err := s.Store.UpdateTask(ctx, target.ID, specStr, prompt, summary, next); err != nil {
			return "", nil, err
		}
		if newTargetPlat != target.TargetPlatform || newChatID != target.TargetChatID || newThreadID != target.TargetThreadID || newLabel != target.TargetLabel {
			if _, err := s.Store.SetTaskDestination(ctx, target.ID, newTargetPlat, newChatID, newThreadID, newLabel); err != nil {
				return "", nil, err
			}
		}
		warn := s.syncScheduler(ctx)
		return fmt.Sprintf("已更新 #%d：%s。下次执行：%s。%s", target.ID, summary, next.In(s.location()).Format("01-02 15:04"), formatTaskDeliverySuffix(updatedPreview)) + warn, nil, nil
	case "delete":
		if _, err := s.Store.DeleteTaskByID(ctx, target.ID); err != nil {
			return "", nil, err
		}
		warn := s.syncScheduler(ctx)
		return fmt.Sprintf("已删除 #%d：%s。", target.ID, target.Summary) + warn, nil, nil
	case "pause":
		if target.Paused {
			return fmt.Sprintf("#%d（%s）已经处于暂停状态。", target.ID, target.Summary), nil, nil
		}
		if err := s.Store.SetTaskPaused(ctx, target.ID, true, target.NextRun); err != nil {
			return "", nil, err
		}
		warn := s.syncScheduler(ctx)
		return fmt.Sprintf("已暂停 #%d：%s。", target.ID, target.Summary) + warn, nil, nil
	case "resume":
		next, ok := taskNext(*target, now, s.location())
		if !ok {
			return fmt.Sprintf("#%d（%s）没有未来的执行时间，无法恢复。", target.ID, target.Summary), nil, nil
		}
		if err := s.Store.SetTaskPaused(ctx, target.ID, false, next); err != nil {
			return "", nil, err
		}
		warn := s.syncScheduler(ctx)
		return fmt.Sprintf("已恢复 #%d：%s。下次执行：%s。", target.ID, target.Summary, next.In(s.location()).Format("01-02 15:04")) + warn, nil, nil
	case "skip":
		base := target.NextRun
		if base.Before(now) {
			base = now
		}
		oldNext := target.NextRun.In(s.location()).Format("01-02 15:04")
		next, ok := taskNext(*target, base, s.location())
		if !ok {
			if _, err := s.Store.DeleteTaskByID(ctx, target.ID); err != nil {
				return "", nil, err
			}
			warn := s.syncScheduler(ctx)
			return fmt.Sprintf("已取消 #%d（%s）原定 %s 的执行（无后续周期，任务已结束）。", target.ID, target.Summary, oldNext) + warn, nil, nil
		}
		if err := s.Store.SetNextRun(ctx, target.ID, next); err != nil {
			return "", nil, err
		}
		warn := s.syncScheduler(ctx)
		return fmt.Sprintf("已跳过 #%d（%s）原定 %s 的执行，下次执行顺延至：%s。", target.ID, target.Summary, oldNext, next.In(s.location()).Format("01-02 15:04")) + warn, nil, nil
	}
	return notUnderstood, nil, nil
}

func looksLikeTaskManage(text string) bool {
	lower := strings.ToLower(text)
	for _, kw := range []string{
		"暂停", "恢复", "继续", "跳过", "取消", "删", "停", "不执行", "不用",
		"试跑", "试运行", "测试运行",
		"马上执行", "立即执行", "立刻执行", "现在执行",
		"马上运行", "立即运行", "立刻运行", "现在运行",
		"执行", "运行", "跑一下", "跑一次", "测试",
		"改到", "改成", "改为", "修改", "调整", "推迟", "提前",
		"只推", "仅推", "只发", "仅发", "改发", "推到", "发到", "话题", "全平台", "双端", "双平台",
		"pause", "resume", "skip", "cancel", "del", "run",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// tryNaturalTask handles natural-language task creation, listing, running, updating,
// skipping, pausing, resuming and deletion in ordinary chat without requiring /task.
func (s *Service) tryNaturalTask(ctx context.Context, in platform.Inbound, out platform.Replier, onTool func(engine.ToolUse)) (string, []actions.File, [][]platform.Button, bool, error) {
	text := strings.TrimSpace(in.Text)
	if text == "" || isConversationalTaskInquiry(text) {
		return "", nil, nil, false, nil
	}
	existing, err := s.Store.AllTasks(ctx)
	if err != nil {
		return "", nil, nil, false, err
	}
	if looksLikeTaskList(text, len(existing) > 0) {
		reply, btns, err := s.taskList(ctx, in)
		return reply, nil, btns, true, err
	}
	if !looksLikeNaturalTask(text, existing) {
		return "", nil, nil, false, nil
	}
	reply, files, err := s.taskCreateWithProgress(ctx, in, out, text, "", false, onTool)
	if errors.Is(err, errNotTask) {
		return "", nil, nil, false, nil
	}
	if err != nil {
		return "", nil, nil, false, err
	}
	if strings.HasPrefix(reply, notUnderstood) && !isExplicitNaturalTaskCreateIntent(text) {
		return "", nil, nil, false, nil
	}
	return reply, files, nil, true, nil
}

func isConversationalTaskInquiry(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	for _, phrase := range []string{
		"是否已经实现", "是否已实现", "是否实现", "实现了吗", "有没有实现",
		"这个功能", "该功能", "支持吗", "是否支持", "能不能支持",
		"怎么用", "如何使用", "如何说明", "怎么设置", "如何设置", "怎么配置",
		"是什么", "什么意思", "什么原因", "为什么",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

func isExplicitNaturalTaskCreateIntent(text string) bool {
	for _, phrase := range []string{
		"创建定时任务", "新建定时任务", "添加定时任务", "设置定时任务", "定个定时任务", "加个定时任务",
	} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

func mentionsTaskExplicitly(text string) bool {
	return strings.Contains(text, "定时任务") || strings.Contains(text, "周期任务")
}

func mentionsTaskRef(text string, existing []store.Task) bool {
	if strings.Contains(text, "任务") {
		return true
	}
	for _, t := range existing {
		if strings.Contains(text, fmt.Sprintf("#%d", t.ID)) {
			return true
		}
	}
	return false
}

func looksLikeTaskList(text string, hasExisting bool) bool {
	if looksLikeTaskManage(text) {
		return false
	}
	if mentionsTaskExplicitly(text) {
		for _, kw := range []string{"查看", "看看", "看下", "看一下", "有哪些", "有什么", "列表", "list"} {
			if strings.Contains(strings.ToLower(text), kw) {
				return true
			}
		}
	}
	if hasExisting {
		for _, kw := range []string{"任务列表", "查看任务", "看看任务", "看下任务", "看一下任务", "有哪些任务", "有什么任务"} {
			if strings.Contains(text, kw) {
				return true
			}
		}
	}
	return false
}

func looksLikeNaturalTask(text string, existing []store.Task) bool {
	if mentionsTaskExplicitly(text) {
		return true
	}
	for _, kw := range []string{"每天", "每日", "每周", "每月", "每个月", "月初", "月底", "每个工作日", "工作日", "每隔", "每小时", "整点", "提醒我"} {
		if strings.Contains(text, kw) {
			return true
		}
	}
	if (strings.Contains(text, "按照") || strings.Contains(text, "根据")) && strings.Contains(text, "日期") {
		return true
	}
	if len(existing) > 0 {
		for _, kw := range []string{
			"取消明天", "明天不", "跳过下次", "跳过明天", "暂停", "恢复", "删除任务", "取消任务",
			"试跑", "试运行", "测试运行",
			"马上执行", "立即执行", "立刻执行", "现在执行",
			"马上运行", "立即运行", "立刻运行", "现在运行",
			"改到", "改成", "改为",
		} {
			if strings.Contains(text, kw) {
				return true
			}
		}
		if mentionsTaskRef(text, existing) && looksLikeTaskManage(text) {
			return true
		}
	}
	return false
}

// InitScheduler performs startup catch-up of tasks missed while offline and synchronizes
// all active tasks into the host OS's native scheduler (Linux crontab, macOS launchd,
// Windows Task Scheduler). Scheduled execution is triggered exclusively by the OS
// scheduler (`codex-bot run-task <id>`), never by an in-process timer.
func (s *Service) InitScheduler(ctx context.Context) {
	s.syncKnownGroupChats(ctx)
	s.catchUp(ctx)
	_ = s.syncScheduler(ctx)
}

// RunScheduler syncs tasks into the host OS scheduler and blocks until ctx is cancelled,
// without running any in-process polling timer.
func (s *Service) RunScheduler(ctx context.Context, _ time.Duration) {
	s.InitScheduler(ctx)
	<-ctx.Done()
}

func (s *Service) scheduler() schedule.Backend {
	if s.Scheduler != nil {
		return s.Scheduler
	}
	if s.Crontab != nil {
		return s.Crontab
	}
	return nil
}

func (s *Service) schedulerStatus() (string, error) {
	b := s.scheduler()
	s.mu.Lock()
	syncErr := s.lastSchedErr
	s.mu.Unlock()
	if b == nil {
		if s.SchedulerInitErr != nil {
			return "未就绪", s.SchedulerInitErr
		}
		return "未配置", nil
	}
	if syncErr != nil {
		return b.Name(), syncErr
	}
	return b.Name(), s.SchedulerInitErr
}

func (s *Service) syncScheduler(ctx context.Context) string {
	b := s.scheduler()
	if b == nil {
		if s.SchedulerInitErr != nil {
			return "\n⚠️ 系统调度器不可用（" + engine.RedactSensitive(s.SchedulerInitErr.Error()) + "），任务尚未注册到系统定时服务。"
		}
		return ""
	}
	tasks, err := s.Store.AllTasks(ctx)
	if err != nil {
		slog.Error("load tasks for os scheduler", "scheduler", b.Name(), "err", err)
		return ""
	}
	entries := make([]schedule.CronEntry, len(tasks))
	for i, t := range tasks {
		entries[i] = schedule.CronEntry{
			ID:      t.ID,
			Spec:    t.Spec,
			Summary: t.Summary,
			NextRun: t.NextRun,
			Paused:  t.Paused,
		}
	}
	syncErr := b.Sync(entries, s.location())
	s.mu.Lock()
	s.lastSchedErr = syncErr
	s.mu.Unlock()
	if syncErr != nil {
		slog.Error("sync os scheduler", "scheduler", b.Name(), "err", syncErr)
		return "\n⚠️ 同步到 " + b.Name() + " 失败：" + engine.RedactSensitive(syncErr.Error())
	}
	return ""
}

// RunTaskByID executes a single scheduled task triggered by the host OS scheduler (`codex-bot run-task <id>`).
func (s *Service) RunTaskByID(ctx context.Context, id int64) error {
	s.syncKnownGroupChats(ctx)
	t, ok, err := s.Store.TaskByID(ctx, id)
	if err != nil {
		return err
	}
	if !ok || t.Paused {
		return nil
	}
	var spec schedule.Spec
	if err := json.Unmarshal([]byte(t.Spec), &spec); err != nil {
		return fmt.Errorf("bad task spec %d: %w", t.ID, err)
	}
	now := s.now()
	if !spec.MatchesRun(now, t.NextRun, s.location()) {
		return nil
	}
	next, hasNext := spec.Next(now, s.location())
	claimed, err := s.Store.ClaimTaskRun(ctx, t.ID, t.NextRun, next, hasNext)
	if err != nil {
		return err
	}
	if !claimed {
		return nil
	}
	if t.Script != "" {
		// Script tasks report themselves on success (e.g. via `codex-bot send`); only failures are pushed.
		text, ok := s.runScriptTask(ctx, t)
		if ok {
			slog.Info("scheduled script task completed; notification suppressed", "task", t.ID)
		} else {
			s.deliverTask(ctx, t, "", "", nil, text, nil)
		}
		_ = s.syncScheduler(ctx)
		return nil
	}
	primary, ok := s.primaryTaskTarget(ctx, t)
	if !ok {
		_ = s.syncScheduler(ctx)
		return fmt.Errorf("no sender configured for task %d", t.ID)
	}
	in := platform.Inbound{Platform: primary.Platform, ChatID: primary.ChatID, UserID: t.UserID, Text: t.Prompt, TextMessage: true}
	text, files, silent := s.runTask(ctx, in, primary.Sender, t)
	if silent {
		slog.Info("scheduled task completed with no output; notification suppressed", "task", t.ID)
	} else {
		s.deliverTask(ctx, t, primary.Platform, primary.ChatID, primary.Sender, text, files)
	}
	_ = s.syncScheduler(ctx)
	return nil
}

// catchUp skips runs missed while the bot was down instead of running them late.
func (s *Service) catchUp(ctx context.Context) {
	now := s.now()
	tasks, err := s.Store.DueTasks(ctx, now.Add(-missedGrace))
	if err != nil {
		slog.Error("load missed tasks", "err", err)
		return
	}
	for _, t := range tasks {
		next, ok := taskNext(t, now, s.location())
		claimed, err := s.Store.ClaimTaskRun(ctx, t.ID, t.NextRun, next, ok)
		if err != nil {
			if ok {
				slog.Error("reschedule missed task", "task", t.ID, "err", err)
			} else {
				slog.Error("delete missed task", "task", t.ID, "err", err)
			}
			continue
		}
		if !claimed || ok {
			continue
		}
		msg := taskHeader(t) + "\n\n已错过执行时间（当时 bot 没有运行），任务已删除。"
		for _, target := range s.taskTargets(ctx, t) {
			s.send(ctx, target.Sender, target.ChatID, msg)
		}
	}
}

// runDue moves each due task to its next run, then queues it on its primary chat lane.
func (s *Service) runDue(ctx context.Context) {
	now := s.now()
	tasks, err := s.Store.DueTasks(ctx, now)
	if err != nil {
		slog.Error("load due tasks", "err", err)
		return
	}
	for _, t := range tasks {
		// Atomically claim and reschedule first so the next tick or a concurrent runner cannot double-run it.
		next, ok := taskNext(t, now, s.location())
		claimed, err := s.Store.ClaimTaskRun(ctx, t.ID, t.NextRun, next, ok)
		if err != nil {
			slog.Error("reschedule task", "task", t.ID, "err", err)
			continue
		}
		if !claimed {
			continue
		}
		primary, ok := s.primaryTaskTarget(ctx, t)
		if !ok {
			slog.Error("no sender for task", "task", t.ID, "platform", t.Platform)
			continue
		}
		ln := s.lane(primary.Platform, primary.ChatID)
		_, epoch, ok := ln.reserve(s.limit())
		if !ok {
			slog.Warn("chat queue full, skipped task run", "task", t.ID)
			continue
		}
		task := t
		ln.enqueue(item{
			ctx:   ctx,
			in:    platform.Inbound{Platform: primary.Platform, ChatID: primary.ChatID, UserID: t.UserID, Text: t.Prompt, TextMessage: true},
			out:   primary.Sender,
			epoch: epoch,
			task:  &task,
		})
	}
}

// runTask answers a task in a fresh session that is never saved as the chat's session.
// It returns the message to send, the files the run queued, and whether output was intentionally suppressed.
func (s *Service) runTask(ctx context.Context, in platform.Inbound, out platform.Replier, t store.Task) (string, []actions.File, bool) {
	return s.runTaskWithProgress(ctx, in, out, t, nil)
}

func isTaskSilentReply(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || trimmed == noReply {
		return true
	}
	trimmed = strings.TrimSpace(strings.Trim(trimmed, "`"))
	return trimmed == noReply
}

func (s *Service) runTaskWithProgress(ctx context.Context, in platform.Inbound, out platform.Replier, t store.Task, onTool func(engine.ToolUse)) (string, []actions.File, bool) {
	if t.Script != "" {
		text, ok := s.runScriptTask(ctx, t)
		if ok {
			return "", nil, true
		}
		return text, nil, false
	}
	header := taskHeader(t)
	chat, err := s.Store.Chat(ctx, t.Platform, t.ChatID)
	if err != nil {
		return header + "\n\n" + engine.UserFacingFor(err, s.engineName()), nil, false
	}
	sessionID, err := newUUID()
	if err != nil {
		return header + "\n\n" + engine.UserFacingFor(err, s.engineName()), nil, false
	}
	primaryTaskModel := chat.Model
	taskCandidates := s.planModelCandidates(ctx, primaryTaskModel)
	initialTaskModel := primaryTaskModel
	if len(taskCandidates) > 0 {
		initialTaskModel = taskCandidates[0]
	}
	var taskFallbackUsed string
	if !strings.EqualFold(initialTaskModel, primaryTaskModel) {
		taskFallbackUsed = initialTaskModel
	}
	var unsafeMedia atomic.Bool
	imageGen := s.canGenerateImages(out)
	opts := engine.ReplyOptions{
		SessionID:     sessionID,
		NewSession:    true,
		Model:         initialTaskModel,
		Prompt:        t.Prompt,
		WebSearch:     s.WebSearch,
		ImageGen:      imageGen,
		OnTool:        s.wrapAuditToolMonitor(ctx, in, func() string { return sessionID }, wrapToolSafetyMonitor(onTool, imageGen, &unsafeMedia)),
		Memories:      s.chatMemories(ctx, t.Platform, t.ChatID),
		ScheduledTask: true,
	}
	_ = s.newSessionOptions(ctx, &opts)
	s.applyTurnProjectAccess(ctx, t.Platform, t.ChatID, nil, &opts)
	turn, env, end := s.beginTurn(in, out, opts.FileTools || opts.ShellTools)
	defer end()
	opts = withTurn(opts, turn, env)
	triedTaskModels := map[string]bool{strings.ToLower(opts.Model): true}
	result, err := s.Engine.Reply(ctx, opts)
	if sandboxUnavailable(err) && opts.Sandbox != "" {
		opts.Sandbox = ""
		result, err = s.Engine.Reply(ctx, opts)
	}
	if err != nil && isModelUnavailableError(err) && strings.EqualFold(opts.Model, primaryTaskModel) {
		if nextModel, ok := s.tryHealChatModel(ctx, t.Platform, t.ChatID, opts.Model); ok {
			primaryTaskModel = nextModel
			opts.Model = nextModel
			taskFallbackUsed = ""
			triedTaskModels[strings.ToLower(nextModel)] = true
			result, err = s.Engine.Reply(ctx, opts)
			if sandboxUnavailable(err) && opts.Sandbox != "" {
				opts.Sandbox = ""
				result, err = s.Engine.Reply(ctx, opts)
			}
		}
	}
	for err != nil && isRateLimitOrQuotaError(err) {
		s.markModelCooldown(opts.Model)
		nextCand := ""
		for _, c := range taskCandidates {
			if !triedTaskModels[strings.ToLower(c)] {
				nextCand = c
				break
			}
		}
		if nextCand == "" {
			break
		}
		triedTaskModels[strings.ToLower(nextCand)] = true
		opts.Model = nextCand
		taskFallbackUsed = nextCand
		result, err = s.Engine.Reply(ctx, opts)
		if sandboxUnavailable(err) && opts.Sandbox != "" {
			opts.Sandbox = ""
			result, err = s.Engine.Reply(ctx, opts)
		}
	}
	if err == nil {
		s.clearModelCooldown(opts.Model)
	}
	if err != nil {
		slog.Error("task run failed", "task", t.ID, "err", err)
		return header + "\n\n" + engine.UserFacingFor(err, s.engineName()), nil, false
	}
	var files []actions.File
	if turn != nil {
		files = turn.Files()
	}
	text := result.Text
	if len(result.GeneratedImages) > 0 {
		text = cleanLocalImageRefs(text)
	}
	if unsafeMedia.Load() {
		return header + "\n\n" + media.ErrUnsafeMedia.Error(), nil, false
	}
	if len(result.GeneratedImages) > 0 {
		files = s.appendGeneratedImages(files, result.GeneratedImages, out)
	}
	if isTaskSilentReply(text) {
		if len(files) > 0 {
			return header + "\n\n" + mediaDeliveredFallback, files, false
		}
		return "", nil, true
	}
	if taskFallbackUsed != "" && !strings.EqualFold(taskFallbackUsed, primaryTaskModel) {
		text = strings.TrimSpace(text) + "\n\n" + formatModelFallbackNotice(primaryTaskModel, taskFallbackUsed)
	}
	return header + "\n\n" + text, files, false
}

func taskHeader(t store.Task) string {
	return fmt.Sprintf("⏰ 定时任务 #%d：%s", t.ID, t.Summary)
}

func taskNext(t store.Task, now time.Time, loc *time.Location) (time.Time, bool) {
	var spec schedule.Spec
	if err := json.Unmarshal([]byte(t.Spec), &spec); err != nil {
		slog.Error("bad task spec", "task", t.ID, "err", err)
		return time.Time{}, false
	}
	return spec.Next(now, loc)
}

func (s *Service) taskCreateRawCron(ctx context.Context, in platform.Inbound, cronFields []string, prompt, targetPlat string) (string, error) {
	return s.taskCreateRawCronWithFlags(ctx, in, cronFields, prompt, taskFlags{targetPlat: targetPlat, hasPlat: targetPlat != ""})
}

func (s *Service) taskCreateRawCronWithFlags(ctx context.Context, in platform.Inbound, cronFields []string, prompt string, flags taskFlags) (string, error) {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return "用法：`/task cron [-p 平台] [-d 话题名|here] <分> <时> <日> <月> <周> <指令内容>`", nil
	}
	return s.taskCreateCronWithFlags(ctx, in, cronFields, prompt, "", flags)
}

// taskCreateScript creates a cron task that runs a local script instead of a Codex prompt.
func (s *Service) taskCreateScript(ctx context.Context, in platform.Inbound, cronFields []string, rawPath, desc, targetPlat string) (string, error) {
	return s.taskCreateScriptWithFlags(ctx, in, cronFields, rawPath, desc, taskFlags{targetPlat: targetPlat, hasPlat: targetPlat != ""})
}

func (s *Service) taskCreateScriptWithFlags(ctx context.Context, in platform.Inbound, cronFields []string, rawPath, desc string, flags taskFlags) (string, error) {
	real, err := s.CheckScript(rawPath)
	if err != nil {
		return "⚠️ " + err.Error(), nil
	}
	desc = strings.TrimSpace(desc)
	if desc == "" {
		desc = "运行脚本 " + filepath.Base(real)
	}
	return s.taskCreateCronWithFlags(ctx, in, cronFields, desc, real, flags)
}

func (s *Service) taskCreateCron(ctx context.Context, in platform.Inbound, cronFields []string, prompt, script, targetPlat string) (string, error) {
	return s.taskCreateCronWithFlags(ctx, in, cronFields, prompt, script, taskFlags{targetPlat: targetPlat, hasPlat: targetPlat != ""})
}

func (s *Service) taskCreateCronWithFlags(ctx context.Context, in platform.Inbound, cronFields []string, prompt, script string, flags taskFlags) (string, error) {
	existing, err := s.Store.AllTasks(ctx)
	if err != nil {
		return "", err
	}
	if len(existing) >= s.taskLimit() {
		return fmt.Sprintf("这个聊天最多 %d 个定时任务，先用 /task del 删掉一些。", s.taskLimit()), nil
	}
	targetPlat := flags.targetPlat
	var targetChatID, targetThreadID, targetLabel string
	if flags.hasDest && flags.targetDest != "" && !strings.EqualFold(flags.targetDest, "dm") {
		dest, errMsg := s.resolveTaskDestinationSpec(ctx, in, targetPlat, flags.targetDest)
		if errMsg != "" {
			return errMsg, nil
		}
		targetPlat = dest.platform
		targetChatID = dest.chatID
		targetThreadID = dest.threadID
		targetLabel = dest.label
	}
	if msg := s.checkTargetPlatform(targetPlat); msg != "" {
		return msg, nil
	}
	expr := strings.Join(cronFields, " ")
	specObj := schedule.Spec{Kind: "cron", Cron: expr}
	now := s.now()
	if err := specObj.Validate(now, s.location(), s.minInterval()); err != nil {
		return notUnderstood + "（" + err.Error() + "）", nil
	}
	next, ok := specObj.Next(now, s.location())
	if !ok {
		return notUnderstood + "（Cron 表达式没有未来的执行时间）", nil
	}
	rawSpec, err := json.Marshal(specObj)
	if err != nil {
		return "", err
	}
	summary := fmt.Sprintf("Cron (%s)：%s", expr, summarizeSessionTitle(prompt))
	originChatID := in.PhysicalChatID()
	if targetChatID == "" {
		var dmErr error
		originChatID, dmErr = s.resolveTaskOriginChat(ctx, in)
		if dmErr != nil {
			return "⚠️ " + dmErr.Error(), nil
		}
	}
	newTask := store.Task{
		Platform:       in.Platform,
		ChatID:         originChatID,
		UserID:         in.UserID,
		Spec:           string(rawSpec),
		Prompt:         prompt,
		Summary:        summary,
		NextRun:        next,
		Script:         script,
		TargetPlatform: targetPlat,
		TargetChatID:   targetChatID,
		TargetThreadID: targetThreadID,
		TargetLabel:    targetLabel,
	}
	id, err := s.Store.AddTask(ctx, newTask)
	if err != nil {
		return "", err
	}
	warn := s.syncScheduler(ctx)
	reply := fmt.Sprintf("已创建 #%d：%s。下次执行：%s。%s", id, summary, next.In(s.location()).Format("01-02 15:04"), formatTaskDeliverySuffix(newTask))
	if script != "" {
		reply += "\n📜 脚本任务：" + script + "（到点直接运行，不调用 Codex；成功时由脚本自行推送，失败时机器人推送告警）"
	}
	return reply + warn, nil
}

func (s *Service) taskSetPlatform(ctx context.Context, rawID, rawPlatform string) (string, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(rawID), "#"), 10, 64)
	if err != nil || id <= 0 {
		return "任务编号不对，可发 /task list 查看。", nil
	}
	t, ok, err := s.Store.TaskByID(ctx, id)
	if err != nil {
		return "", err
	}
	if !ok {
		return fmt.Sprintf("没有 #%d 这个定时任务，可发 /task list 查看。", id), nil
	}
	if strings.TrimSpace(rawPlatform) == "" {
		cur := describeTaskDestination(t)
		return fmt.Sprintf("#%d（%s）当前推送目的地：%s。\n用法：`/task platform %d <tg|dc|slack|feishu|dingtalk|all>` 或 `/task dest %d <话题名|here|dm>`", id, t.Summary, cur, id, id), nil
	}
	targetPlat, valid := parseTaskTargetPlatform(rawPlatform)
	if !valid {
		return fmt.Sprintf("不支持的平台 %q（可选 tg / dc / slack / feishu / dingtalk 或 all）。", rawPlatform), nil
	}
	if msg := s.checkTargetPlatform(targetPlat); msg != "" {
		return msg, nil
	}
	if _, err := s.Store.SetTaskTargetPlatform(ctx, id, targetPlat); err != nil {
		return "", err
	}
	if targetPlat == "" {
		return fmt.Sprintf("已设置 #%d（%s）为全平台推送。", id, t.Summary), nil
	}
	return fmt.Sprintf("已设置 #%d（%s）仅推送 %s。", id, t.Summary, fullPlatformName(targetPlat)), nil
}

func parseTaskTargetPlatform(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "telegram", "tg":
		return platform.Telegram, true
	case "discord", "dc":
		return platform.Discord, true
	case "slack":
		return platform.Slack, true
	case "feishu", "lark", "fs", "飞书":
		return platform.Feishu, true
	case "dingtalk", "ding", "dt", "钉钉":
		return platform.DingTalk, true
	case "all", "both", "全平台", "双端", "双平台", "多平台", "全部":
		return "", true
	default:
		return "", false
	}
}

func resolveParsedTargetPlatform(parsedTarget, existingTarget string) string {
	switch parsedTarget {
	case platform.Telegram, platform.Discord, platform.Slack, platform.Feishu, platform.DingTalk:
		return parsedTarget
	case "all":
		return ""
	default:
		return existingTarget
	}
}

func formatPlatformSuffix(targetPlat string) string {
	if targetPlat == "" {
		return ""
	}
	return fmt.Sprintf("（仅推送 %s）", fullPlatformName(targetPlat))
}

func (s *Service) checkTargetPlatform(targetPlat string) string {
	if targetPlat == "" || len(s.Senders) == 0 {
		return ""
	}
	if s.Senders[targetPlat] == nil {
		return fmt.Sprintf("⚠️ 当前未配置 %s 机器人，无法设为仅推送 %s。", fullPlatformName(targetPlat), fullPlatformName(targetPlat))
	}
	return ""
}

func cutFirstField(s string) (first, rest string, hasRest bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", false
	}
	idx := strings.IndexFunc(s, unicode.IsSpace)
	if idx < 0 {
		return s, "", false
	}
	return s[:idx], strings.TrimSpace(s[idx:]), true
}

type taskFlags struct {
	targetPlat string
	hasPlat    bool
	targetDest string
	hasDest    bool
}

func trimLeadingTaskFlags(arg string) (flags taskFlags, rest string, errMsg string) {
	s := strings.TrimSpace(arg)
	for s != "" {
		tok, tail, hasTail := cutFirstField(s)
		switch {
		case tok == "-p" || tok == "--platform":
			if !hasTail {
				return taskFlags{}, "", "参数 --platform 缺少值（可选 tg、dc、slack、feishu、dingtalk 或 all）。"
			}
			val, tail2, _ := cutFirstField(tail)
			plat, ok := parseTaskTargetPlatform(val)
			if !ok {
				return taskFlags{}, "", fmt.Sprintf("不支持的平台 %q（可选 tg / dc / slack / feishu / dingtalk 或 all）。", val)
			}
			flags.targetPlat = plat
			flags.hasPlat = true
			s = tail2
		case strings.HasPrefix(tok, "--platform=") || strings.HasPrefix(tok, "-p="):
			_, val, _ := strings.Cut(tok, "=")
			plat, ok := parseTaskTargetPlatform(val)
			if !ok {
				return taskFlags{}, "", fmt.Sprintf("不支持的平台 %q（可选 tg / dc / slack / feishu / dingtalk 或 all）。", val)
			}
			flags.targetPlat = plat
			flags.hasPlat = true
			s = tail
		case tok == "-d" || tok == "--dest" || tok == "--destination" || tok == "--topic":
			if !hasTail {
				return taskFlags{}, "", "参数 --dest 缺少话题或目的地名称（例如 `-d 技术`、`-d Amazon` 或 `-d here`）。"
			}
			val, tail2, _ := cutFirstField(tail)
			flags.targetDest = strings.TrimSpace(val)
			flags.hasDest = true
			s = tail2
		case strings.HasPrefix(tok, "--dest=") || strings.HasPrefix(tok, "--destination=") || strings.HasPrefix(tok, "--topic=") || strings.HasPrefix(tok, "-d="):
			_, val, _ := strings.Cut(tok, "=")
			val = strings.TrimSpace(val)
			if val == "" {
				return taskFlags{}, "", "参数 --dest 缺少话题或目的地名称（例如 `--dest=技术` 或 `--dest=here`）。"
			}
			flags.targetDest = val
			flags.hasDest = true
			s = tail
		default:
			return flags, s, ""
		}
	}
	return flags, s, ""
}

func isTaskDestSubcommand(arg string) bool {
	first, _, _ := cutFirstField(arg)
	switch strings.ToLower(first) {
	case "dest", "destination", "topic":
		return true
	default:
		return false
	}
}

// extractSharedGroupDestMutationArg reports whether cmd/arg binds or deletes a named group/topic
// destination so all peer bot instances in a multi-bot group can synchronize the alias into
// their own SQLite store while only one representative bot posts the confirmation reply.
func extractSharedGroupDestMutationArg(cmd, arg string) (string, bool) {
	var destArg string
	switch cmd {
	case "/dest":
		destArg = strings.TrimSpace(arg)
	case "/task", "/tasks":
		if !isTaskDestSubcommand(arg) {
			return "", false
		}
		_, rest, _ := cutFirstField(arg)
		destArg = strings.TrimSpace(rest)
	default:
		return "", false
	}
	if destArg == "" || strings.EqualFold(destArg, "list") || strings.EqualFold(destArg, "help") {
		return "", false
	}
	first, _, _ := cutFirstField(destArg)
	switch strings.ToLower(first) {
	case "bind", "name", "add", "set", "del", "rm", "delete", "remove":
		return destArg, true
	}
	if id, err := strconv.ParseInt(strings.TrimPrefix(first, "#"), 10, 64); err == nil && id > 0 {
		return "", false
	}
	// Shorthand inside a group/topic: `/dest gpt` -> binds current topic as "gpt".
	return destArg, true
}

type resolvedTaskDest struct {
	platform string
	chatID   string
	threadID string
	label    string
}

func effectiveTaskPlatform(t store.Task) string {
	if p := strings.TrimSpace(t.TargetPlatform); p != "" {
		return p
	}
	return strings.TrimSpace(t.Platform)
}

func formatTaskListDestination(t store.Task) (mark string, tail string) {
	if t.Script != "" {
		mark += " 📜"
	}
	if strings.TrimSpace(t.TargetChatID) != "" {
		plat := shortPlatformName(effectiveTaskPlatform(t))
		label := strings.TrimLeft(strings.TrimSpace(t.TargetLabel), "#＃")
		switch {
		case label != "" && t.TargetThreadID != "":
			mark += fmt.Sprintf(" [%s · #%s]", plat, label)
		case label != "":
			mark += fmt.Sprintf(" [%s · %s]", plat, label)
		case t.TargetThreadID != "":
			mark += fmt.Sprintf(" [%s · 话题#%s]", plat, t.TargetThreadID)
		default:
			mark += fmt.Sprintf(" [%s · 指定群聊]", plat)
		}
		return mark, ""
	}
	if t.TargetPlatform != "" {
		mark += fmt.Sprintf(" [仅 %s]", shortPlatformName(t.TargetPlatform))
		return mark, " [私聊]"
	}
	return mark, " [全平台私聊]"
}

func describeTaskDestination(t store.Task) string {
	if strings.TrimSpace(t.TargetChatID) != "" {
		plat := fullPlatformName(effectiveTaskPlatform(t))
		label := strings.TrimLeft(strings.TrimSpace(t.TargetLabel), "#＃")
		switch {
		case label != "" && t.TargetThreadID != "":
			return fmt.Sprintf("%s · #%s", plat, label)
		case label != "":
			return fmt.Sprintf("%s · %s", plat, label)
		case t.TargetThreadID != "":
			return fmt.Sprintf("%s · 话题#%s", plat, t.TargetThreadID)
		default:
			return fmt.Sprintf("%s · 群聊 %s", plat, t.TargetChatID)
		}
	}
	if t.TargetPlatform != "" {
		return fullPlatformName(t.TargetPlatform) + " 私聊"
	}
	return "全平台私聊"
}

func formatTaskDeliverySuffix(t store.Task) string {
	if strings.TrimSpace(t.TargetChatID) != "" {
		return fmt.Sprintf("（仅推送 %s）", describeTaskDestination(t))
	}
	return formatPlatformSuffix(t.TargetPlatform)
}

func (s *Service) autoRegisterInboundDestination(ctx context.Context, in platform.Inbound) {
	if s.Store == nil || !in.IsGroup {
		return
	}
	name := strings.TrimSpace(in.TopicName)
	if name == "" {
		return
	}
	baseChatID := in.PhysicalChatID()
	if baseChatID == "" {
		return
	}
	_ = s.Store.PutDestination(ctx, store.Destination{
		Platform:    in.Platform,
		Alias:       name,
		DisplayName: name,
		ChatID:      baseChatID,
		ThreadID:    strings.TrimSpace(in.ThreadID),
	})
}

func (s *Service) currentInboundTopicLabel(ctx context.Context, in platform.Inbound) string {
	if name := strings.TrimSpace(in.TopicName); name != "" {
		return name
	}
	if s.Store != nil && in.IsGroup {
		if d, ok, err := s.Store.DestinationByLocation(ctx, in.Platform, in.PhysicalChatID(), strings.TrimSpace(in.ThreadID)); err == nil && ok {
			return d.DisplayName
		}
	}
	return ""
}

func (s *Service) resolveTaskDestinationSpec(ctx context.Context, in platform.Inbound, targetPlatHint, rawDest string) (resolvedTaskDest, string) {
	rawDest = strings.TrimSpace(rawDest)
	if rawDest == "" {
		return resolvedTaskDest{}, ""
	}
	clean := strings.TrimLeft(rawDest, "#＃")
	lower := strings.ToLower(clean)
	switch lower {
	case "here", "current", "this", "当前", "当前话题", "本话题", "这个话题", "当前群", "本群", "当前频道", "这里":
		if !in.IsGroup && strings.TrimSpace(in.ThreadID) == "" {
			return resolvedTaskDest{}, "⚠️ 当前是私聊窗口；如需推送到特定群或话题，请先在目标话题内发送 `/dest bind <名称>`，或直接在目标话题内使用 `here`。"
		}
		baseChatID := in.PhysicalChatID()
		threadID := strings.TrimSpace(in.ThreadID)
		label := s.currentInboundTopicLabel(ctx, in)
		if label == "" {
			if threadID != "" {
				label = "话题" + threadID
			} else {
				label = "当前群聊"
			}
		}
		return resolvedTaskDest{
			platform: in.Platform,
			chatID:   baseChatID,
			threadID: threadID,
			label:    label,
		}, ""
	}

	platFilter := strings.TrimSpace(targetPlatHint)
	lookupName := clean
	if prefix, after, hasColon := strings.Cut(clean, ":"); hasColon {
		if p, ok := parseTaskTargetPlatform(prefix); ok && p != "" && strings.TrimSpace(after) != "" {
			platFilter = p
			lookupName = strings.TrimLeft(strings.TrimSpace(after), "#＃")
		}
	}
	if s.Store == nil {
		return resolvedTaskDest{}, fmt.Sprintf("⚠️ 未找到名为 %q 的话题目的地。", lookupName)
	}
	candidates := []string{lookupName}
	for _, suffix := range []string{"话题", "频道", "群聊", "群"} {
		if trimmed := strings.TrimSpace(strings.TrimSuffix(lookupName, suffix)); trimmed != "" && trimmed != lookupName {
			candidates = append(candidates, trimmed)
		}
	}

	var matches []store.Destination
	for _, cand := range candidates {
		found, err := s.Store.FindDestinations(ctx, platFilter, cand)
		if err == nil && len(found) > 0 {
			matches = found
			break
		}
	}
	if len(matches) == 0 && platFilter != "" {
		// Retry across all platforms to give a clear hint if registered on a different platform.
		for _, cand := range candidates {
			found, err := s.Store.FindDestinations(ctx, "", cand)
			if err == nil && len(found) > 0 {
				return resolvedTaskDest{}, fmt.Sprintf("⚠️ 话题 %q 登记在 %s，与指定的平台 %s 不一致。", lookupName, fullPlatformName(found[0].Platform), fullPlatformName(platFilter))
			}
		}
	}
	if len(matches) == 0 {
		return resolvedTaskDest{}, fmt.Sprintf("⚠️ 未找到名为 %q 的群/话题目的地。\n请先在目标群或话题内发一条消息（Telegram 话题群会自动识别标题），或发送 `/dest bind %s` 进行绑定。", lookupName, lookupName)
	}
	chosen := matches[0]
	if len(matches) > 1 {
		for _, m := range matches {
			if m.Platform == in.Platform {
				chosen = m
				break
			}
		}
	}
	return resolvedTaskDest{
		platform: chosen.Platform,
		chatID:   chosen.ChatID,
		threadID: chosen.ThreadID,
		label:    chosen.DisplayName,
	}, ""
}

func (s *Service) destCommand(ctx context.Context, in platform.Inbound, arg string) (string, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" || strings.EqualFold(arg, "list") {
		return s.destListText(ctx)
	}
	first, rest, _ := cutFirstField(arg)
	switch strings.ToLower(first) {
	case "bind", "name", "add", "set":
		name := strings.TrimLeft(strings.TrimSpace(rest), "#＃")
		if name == "" {
			return "用法：在目标群或话题内发送 `/dest bind <名称>`（例如 `/dest bind 技术` 或 `/dest bind Amazon`）。", nil
		}
		if !in.IsGroup && strings.TrimSpace(in.ThreadID) == "" {
			return "⚠️ 请在目标群组或话题窗口内发送 `/dest bind " + name + "`，以便记录该群/话题的位置。", nil
		}
		if !s.isAdminInbound(in) {
			return "仅管理员可登记群/话题推送目的地。", nil
		}
		baseChatID := in.PhysicalChatID()
		threadID := strings.TrimSpace(in.ThreadID)
		if err := s.Store.PutDestination(ctx, store.Destination{
			Platform:    in.Platform,
			Alias:       name,
			DisplayName: name,
			ChatID:      baseChatID,
			ThreadID:    threadID,
		}); err != nil {
			return "", err
		}
		if threadID != "" {
			return fmt.Sprintf("✅ 已将当前话题登记为推送目的地「#%s」（%s）。\n现在可用 `/task -d %s <定时指令>` 或 `/task dest <编号> %s` 将定时任务定向推送到这里。", name, fullPlatformName(in.Platform), name, name), nil
		}
		return fmt.Sprintf("✅ 已将当前群聊登记为推送目的地「%s」（%s）。\n现在可用 `/task -d %s <定时指令>` 或 `/task dest <编号> %s` 将定时任务定向推送到这里。", name, fullPlatformName(in.Platform), name, name), nil

	case "del", "rm", "delete", "remove":
		name := strings.TrimLeft(strings.TrimSpace(rest), "#＃")
		if name == "" {
			return "用法：`/dest del <名称>`", nil
		}
		if !s.isAdminInbound(in) {
			return "仅管理员可删除推送目的地。", nil
		}
		platFilter := ""
		if prefix, after, ok := strings.Cut(name, ":"); ok {
			if p, valid := parseTaskTargetPlatform(prefix); valid && p != "" && strings.TrimSpace(after) != "" {
				platFilter = p
				name = strings.TrimSpace(after)
			}
		}
		removed, err := s.Store.DeleteDestination(ctx, platFilter, name)
		if err != nil {
			return "", err
		}
		if !removed {
			return fmt.Sprintf("未找到名为 %q 的已登记目的地，可发 `/dest list` 查看。", name), nil
		}
		return fmt.Sprintf("已移除推送目的地「%s」。", name), nil
	}

	// Otherwise treat first token as a task ID: `/task dest <id> [dest|here|dm|all]`
	id, err := strconv.ParseInt(strings.TrimPrefix(first, "#"), 10, 64)
	if err != nil || id <= 0 {
		// Shorthand inside a group/topic: `/dest Amazon` binds the current topic as "Amazon" when first is not a number!
		if in.IsGroup || strings.TrimSpace(in.ThreadID) != "" {
			return s.destCommand(ctx, in, "bind "+arg)
		}
		return "用法：\n- `/task dest <任务编号> <话题名|here|dm|all>`：修改某条定时任务的推送目的地\n- 在目标群/话题内发 `/dest bind <名称>`：登记群/话题名称\n- `/dest list`：查看已登记目的地", nil
	}
	t, ok, err := s.Store.TaskByID(ctx, id)
	if err != nil {
		return "", err
	}
	if !ok {
		return fmt.Sprintf("没有 #%d 这个定时任务，可发 /task list 查看。", id), nil
	}
	targetSpec := strings.TrimSpace(rest)
	if targetSpec == "" {
		return fmt.Sprintf("#%d（%s）当前推送目的地：%s。\n用法：`/task dest %d <话题名|here|dm|all>`", id, t.Summary, describeTaskDestination(t), id), nil
	}
	lowerSpec := strings.ToLower(strings.TrimLeft(targetSpec, "#＃"))
	switch lowerSpec {
	case "all", "both", "全平台", "全部":
		if _, err := s.Store.SetTaskDestination(ctx, id, "", "", "", ""); err != nil {
			return "", err
		}
		return fmt.Sprintf("已设置 #%d（%s）为全平台私聊推送。", id, t.Summary), nil
	case "dm", "private", "私聊", "私信":
		if _, err := s.Store.SetTaskDestination(ctx, id, t.TargetPlatform, "", "", ""); err != nil {
			return "", err
		}
		if t.TargetPlatform != "" {
			return fmt.Sprintf("已恢复 #%d（%s）为 %s 私聊推送。", id, t.Summary, fullPlatformName(t.TargetPlatform)), nil
		}
		return fmt.Sprintf("已恢复 #%d（%s）为全平台私聊推送。", id, t.Summary), nil
	}
	if plat, isOnlyPlat := parseTaskTargetPlatform(targetSpec); isOnlyPlat {
		// Confirm no destination actually bears that exact alias before falling back to platform-level DM.
		if found, fErr := s.Store.FindDestinations(ctx, "", targetSpec); fErr != nil || len(found) == 0 {
			return s.taskSetPlatform(ctx, strconv.FormatInt(id, 10), plat)
		}
	}
	dest, errMsg := s.resolveTaskDestinationSpec(ctx, in, "", targetSpec)
	if errMsg != "" {
		return errMsg, nil
	}
	if msg := s.checkTargetPlatform(dest.platform); msg != "" {
		return msg, nil
	}
	if _, err := s.Store.SetTaskDestination(ctx, id, dest.platform, dest.chatID, dest.threadID, dest.label); err != nil {
		return "", err
	}
	t.TargetPlatform = dest.platform
	t.TargetChatID = dest.chatID
	t.TargetThreadID = dest.threadID
	t.TargetLabel = dest.label
	return fmt.Sprintf("已设置 #%d（%s）仅推送至 %s。", id, t.Summary, describeTaskDestination(t)), nil
}

func (s *Service) destListText(ctx context.Context) (string, error) {
	if s.Store == nil {
		return "当前没有已登记的群/话题推送目的地。", nil
	}
	dests, err := s.Store.Destinations(ctx)
	if err != nil {
		return "", err
	}
	if len(dests) == 0 {
		return "当前还没有已登记的群/话题推送目的地。\n\n💡 登记方式：\n1. Telegram 话题群：在对应话题内发任意消息即可自动识别话题名称；\n2. 任意平台群/话题：在目标话题内发送 `/dest bind 技术` 或 `/dest bind Amazon` 手动命名。\n登记后即可用 `/task -d 技术 每天9点发早报` 或 `/task dest 1 Amazon` 定向推送。", nil
	}
	var b strings.Builder
	b.WriteString("已登记的群/话题推送目的地：\n")
	for _, d := range dests {
		if d.ThreadID != "" {
			fmt.Fprintf(&b, "- [%s · #%s]（群 %s / 话题 %s）\n", shortPlatformName(d.Platform), d.DisplayName, d.ChatID, d.ThreadID)
		} else {
			fmt.Fprintf(&b, "- [%s · %s]（群 %s）\n", shortPlatformName(d.Platform), d.DisplayName, d.ChatID)
		}
	}
	b.WriteString("\n用法：`/task -d <名称> <定时指令>` 或 `/task dest <任务编号> <名称|dm|all>`")
	return b.String(), nil
}

// taskBindScript turns an existing task into a script task (or back into a prompt task when
// rawPath is empty), keeping its schedule, so it stays manageable with /task and natural language.
func (s *Service) taskBindScript(ctx context.Context, rawID, rawPath string) (string, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(rawID), "#"), 10, 64)
	if err != nil || id <= 0 {
		return "任务编号不对，可发 /task list 查看。", nil
	}
	t, ok, err := s.Store.TaskByID(ctx, id)
	if err != nil {
		return "", err
	}
	if !ok {
		return fmt.Sprintf("没有 #%d 这个定时任务，可发 /task list 查看。", id), nil
	}
	real := ""
	if rawPath != "" {
		if real, err = s.CheckScript(rawPath); err != nil {
			return "⚠️ " + err.Error(), nil
		}
	} else if t.Script == "" {
		return fmt.Sprintf("#%d 本来就是 Codex 指令任务。", id), nil
	}
	if _, err := s.Store.SetTaskScript(ctx, id, real); err != nil {
		return "", err
	}
	warn := s.syncScheduler(ctx)
	if real == "" {
		return fmt.Sprintf("已将 #%d（%s）恢复为 Codex 指令任务。", id, t.Summary) + warn, nil
	}
	return fmt.Sprintf("已将 #%d（%s）绑定为脚本任务：%s\n到点直接运行脚本（不调用 Codex、不占会话），时间与暂停/跳过/修改等管理方式不变。", id, t.Summary, real) + warn, nil
}

type taskTarget struct {
	Platform string
	ChatID   string
	Sender   platform.Replier
}

func (s *Service) syncKnownGroupChats(ctx context.Context) {
	if s.Store == nil {
		return
	}
	for plat, groups := range s.AllowedGroups {
		if len(groups) == 0 {
			continue
		}
		ids := make([]string, 0, len(groups))
		for id := range groups {
			ids = append(ids, id)
		}
		_ = s.Store.RegisterGroupChats(ctx, plat, ids...)
	}
	if s.GroupBus != nil {
		if known, err := s.GroupBus.KnownChatIDs(ctx); err == nil {
			for plat, ids := range known {
				_ = s.Store.RegisterGroupChats(ctx, plat, ids...)
			}
		}
	}
}

func (s *Service) isKnownGroupChat(ctx context.Context, plat, chatID string) bool {
	if chatID == "" {
		return false
	}
	if store.IsPlatformGroupChatID(plat, chatID) || s.isPreAllowedGroup(plat, chatID) {
		return true
	}
	return s.Store != nil && s.Store.IsGroupChat(ctx, plat, chatID)
}

func (s *Service) resolveTaskOriginChat(ctx context.Context, in platform.Inbound) (string, error) {
	if !in.IsGroup && !s.isKnownGroupChat(ctx, in.Platform, in.ChatID) {
		return in.ChatID, nil
	}
	uid := strings.TrimSpace(in.UserID)
	if uid == "" {
		return "", errors.New("无法确认创建者身份，请在私聊中创建定时任务。")
	}
	if opener, ok := s.Senders[in.Platform].(platform.DMOpener); ok {
		dmID, err := opener.OpenDM(ctx, uid)
		if err != nil || strings.TrimSpace(dmID) == "" {
			if err != nil {
				slog.Warn("open creator dm for group task failed", "platform", in.Platform, "err", safeErr(err))
			}
			return "", errors.New("无法打开你的私聊通道，请先向机器人发送一条私聊消息或稍后重试。")
		}
		s.rememberChat(in.Platform, dmID)
		return dmID, nil
	}
	if in.Platform == platform.Telegram && !strings.HasPrefix(uid, "-") {
		return uid, nil
	}
	return "", errors.New("当前平台无法自动解析你的私聊通道，请在私聊中创建定时任务。")
}

func (s *Service) rememberChat(plat, chatID string) {
	if plat == "" || chatID == "" || store.IsPlatformGroupChatID(plat, chatID) || s.isPreAllowedGroup(plat, chatID) {
		return
	}
	if s.Store != nil && s.Store.IsGroupChat(context.Background(), plat, chatID) {
		return
	}
	s.mu.Lock()
	if s.dmChannels == nil {
		s.dmChannels = map[string]string{}
	}
	s.dmChannels[plat] = chatID
	s.mu.Unlock()
}

func (s *Service) cachedChat(plat string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dmChannels[plat]
}

// taskTargets returns the configured platform recipients for a scheduled task:
// a single platform when t.TargetPlatform is set, or all configured platforms otherwise.
func (s *Service) taskTargets(ctx context.Context, t store.Task) []taskTarget {
	if len(s.Senders) == 0 {
		return nil
	}
	if strings.TrimSpace(t.TargetChatID) != "" {
		plat := effectiveTaskPlatform(t)
		sender := s.Senders[plat]
		if sender == nil {
			return nil
		}
		scopedChatID := platform.FormatScopedChatID(t.TargetChatID, t.TargetThreadID)
		return []taskTarget{{Platform: plat, ChatID: scopedChatID, Sender: sender}}
	}
	if t.TargetPlatform != "" {
		sender := s.Senders[t.TargetPlatform]
		if sender == nil {
			return nil
		}
		chatID := s.resolvePlatformChatForTask(ctx, t.TargetPlatform, t)
		if chatID == "" {
			return nil
		}
		return []taskTarget{{Platform: t.TargetPlatform, ChatID: chatID, Sender: sender}}
	}
	order := []string{platform.Telegram, platform.Discord, platform.Slack, platform.Feishu, platform.DingTalk}
	seen := map[string]bool{
		platform.Telegram: true,
		platform.Discord:  true,
		platform.Slack:    true,
		platform.Feishu:   true,
		platform.DingTalk: true,
	}
	var extras []string
	for plat := range s.Senders {
		if !seen[plat] {
			extras = append(extras, plat)
		}
	}
	sort.Strings(extras)
	order = append(order, extras...)

	var targets []taskTarget
	for _, plat := range order {
		sender := s.Senders[plat]
		if sender == nil {
			continue
		}
		chatID := s.resolvePlatformChatForTask(ctx, plat, t)
		if chatID == "" {
			continue
		}
		targets = append(targets, taskTarget{Platform: plat, ChatID: chatID, Sender: sender})
	}
	return targets
}

func (s *Service) primaryTaskTarget(ctx context.Context, t store.Task) (taskTarget, bool) {
	targets := s.taskTargets(ctx, t)
	if len(targets) == 0 {
		return taskTarget{}, false
	}
	for _, target := range targets {
		if target.Platform == t.Platform {
			return target, true
		}
	}
	return targets[0], true
}

// deliverTask sends a scheduled task's output to its primary chat and simultaneously to all other configured platforms.
func (s *Service) deliverTask(ctx context.Context, t store.Task, primaryPlat, primaryChatID string, primaryOut platform.Replier, text string, files []actions.File) {
	if primaryOut != nil && primaryChatID != "" {
		s.send(ctx, primaryOut, primaryChatID, text)
		s.flushFiles(ctx, primaryOut, primaryChatID, "", files)
	}
	s.mirrorTaskToPeers(ctx, t, primaryPlat, text, files)
}

func (s *Service) mirrorTaskToPeers(ctx context.Context, t store.Task, skipPlatform, text string, files []actions.File) {
	for _, target := range s.taskTargets(ctx, t) {
		if target.Platform == skipPlatform {
			continue
		}
		s.send(ctx, target.Sender, target.ChatID, text)
		s.flushFiles(ctx, target.Sender, target.ChatID, "", files)
	}
}

func (s *Service) verifyPrivateCandidate(ctx context.Context, plat, candidate string) bool {
	if candidate == "" || s.isKnownGroupChat(ctx, plat, candidate) {
		return false
	}
	if cached := s.cachedChat(plat); cached != "" && cached == candidate {
		return true
	}
	if checker, ok := s.Senders[plat].(platform.DMChannelChecker); ok {
		isDM, dmErr := checker.IsDMChannel(ctx, candidate)
		if dmErr != nil {
			slog.Warn("verify dm channel failed; skipping unconfirmed candidate", "platform", plat, "err", safeErr(dmErr))
			return false
		}
		if !isDM {
			if s.Store != nil {
				_ = s.Store.RegisterGroupChats(ctx, plat, candidate)
			}
			return false
		}
	}
	return true
}

func (s *Service) resolvePlatformChatForTask(ctx context.Context, plat string, t store.Task) string {
	if plat == t.Platform {
		s.syncKnownGroupChats(ctx)
		if t.ChatID != "" && s.verifyPrivateCandidate(ctx, plat, t.ChatID) {
			s.rememberChat(plat, t.ChatID)
			return t.ChatID
		}
		if uid := strings.TrimSpace(t.UserID); uid != "" {
			if opener, ok := s.Senders[plat].(platform.DMOpener); ok {
				dmID, err := opener.OpenDM(ctx, uid)
				if err != nil {
					slog.Error("open creator dm for scheduled task", "platform", plat, "err", safeErr(err))
					return ""
				}
				s.rememberChat(plat, dmID)
				return dmID
			}
			if plat == platform.Telegram && !strings.HasPrefix(uid, "-") {
				return uid
			}
			return ""
		}
	}
	return s.resolvePlatformChat(ctx, plat, t.Platform, t.ChatID)
}

func (s *Service) resolvePlatformChat(ctx context.Context, plat, originPlat, originChatID string) string {
	s.syncKnownGroupChats(ctx)
	if plat == originPlat && originChatID != "" && s.verifyPrivateCandidate(ctx, plat, originChatID) {
		s.rememberChat(plat, originChatID)
		return originChatID
	}
	if cached := s.cachedChat(plat); cached != "" && !s.isKnownGroupChat(ctx, plat, cached) {
		return cached
	}
	if s.Store != nil {
		if known, err := s.Store.KnownChats(ctx, plat); err == nil {
			for _, candidate := range known {
				if !s.verifyPrivateCandidate(ctx, plat, candidate) {
					continue
				}
				s.rememberChat(plat, candidate)
				return candidate
			}
		}
	}
	uid := firstSortedKey(s.AllowedUsers[plat])
	if uid == "" {
		return ""
	}
	if opener, ok := s.Senders[plat].(platform.DMOpener); ok {
		dmID, err := opener.OpenDM(ctx, uid)
		if err != nil {
			slog.Error("open dm for scheduled task", "platform", plat, "err", safeErr(err))
			return ""
		}
		s.rememberChat(plat, dmID)
		return dmID
	}
	return uid
}

func firstSortedKey(m map[string]struct{}) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys[0]
}
