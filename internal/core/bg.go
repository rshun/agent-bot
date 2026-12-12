package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/media"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/store"
)

const (
	defaultMaxBgTasksPerChat = 3
	bgHeaderPrefix           = "🧵 后台任务 #"
)

var (
	// bgDeliveryTimeout bounds pre-turn setup and post-turn status persistence/result delivery.
	// It is intentionally started fresh AFTER the engine turn completes so long-running tasks
	// never inherit an expired delivery context.
	bgDeliveryTimeout = 2 * time.Minute
	bgOpTimeout       = 15 * time.Second
)

func newBgOpContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

var reBgHeaderID = regexp.MustCompile(`🧵\s*后台任务\s*#(\d+)`)

const bgUsage = `用法：
/bg <任务指令>
    将长耗时 Agent 任务放入后台异步运行（不阻塞当前聊天，结束后自动推送结果与附件）
/bg 或 /bg list
    查看正在运行及最近的后台任务进度
/bg continue <编号> [补充说明]
    让暂停、中断或待确认的后台任务接着往下跑（也可直接「引用回复」后台推送消息继续交互）
/bg resume [补充说明]
    将当前前台刚暂停/超时的会话一键转入后台继续运行，并释放主窗口
/bg stop <编号|all>
    立即终止指定的后台任务`

type activeBgRun struct {
	id        int64
	platform  string
	chatID    string
	cancel    context.CancelFunc
	startedAt time.Time

	mu           sync.Mutex
	lastActivity string
	stopped      bool
}

func (r *activeBgRun) setActivity(act string) {
	r.mu.Lock()
	r.lastActivity = act
	r.mu.Unlock()
}

func (r *activeBgRun) snapshot() (activity string, stopped bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastActivity, r.stopped
}

func (r *activeBgRun) markStopped() {
	r.mu.Lock()
	r.stopped = true
	r.mu.Unlock()
}

func (s *Service) maxBgTasksPerChat() int {
	if s.MaxBgTasksPerChat > 0 {
		return s.MaxBgTasksPerChat
	}
	return defaultMaxBgTasksPerChat
}

func (s *Service) activeBgCount() int {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	return len(s.bgRuns)
}

func (s *Service) activeBgCountForChat(plat, chatID string) int {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	n := 0
	for _, r := range s.bgRuns {
		if r.platform == plat && r.chatID == chatID {
			n++
		}
	}
	return n
}

func (s *Service) isBgRunning(id int64) (*activeBgRun, bool) {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if s.bgRuns == nil {
		return nil, false
	}
	r, ok := s.bgRuns[id]
	return r, ok
}

func parseBgTaskHeaderID(quoted string) (int64, bool) {
	quoted = strings.TrimSpace(quoted)
	if quoted == "" || !strings.Contains(quoted, "后台任务") {
		return 0, false
	}
	m := reBgHeaderID.FindStringSubmatch(quoted)
	if len(m) != 2 {
		return 0, false
	}
	id, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func durableAsyncReplier(out platform.Replier) platform.Replier {
	if p, ok := out.(platform.AsyncReplierProvider); ok {
		if asyncOut := p.AsyncReplier(); asyncOut != nil {
			return asyncOut
		}
	}
	return out
}

func (s *Service) sendReplyOrButtons(ctx context.Context, out platform.Replier, chatID, text string, btns [][]platform.Button) {
	if len(btns) > 0 {
		if br, ok := out.(platform.ButtonReplier); ok {
			s.sendWithButtons(ctx, br, out, chatID, text, btns)
			return
		}
	}
	s.send(ctx, out, chatID, text)
}

// tryHandleBackgroundInbound intercepts `/bg` commands and direct quote-replies to `🧵 后台任务 #<id>`
// messages before the per-chat foreground lane so background management and follow-ups never block
// behind a busy foreground turn.
func (s *Service) tryHandleBackgroundInbound(ctx context.Context, in platform.Inbound, out platform.Replier) bool {
	if cmd, arg, isCmd := parseInboundCommand(in); isCmd {
		if cmd != "/bg" {
			return false
		}
		reply, btns, err := s.bgCommand(ctx, in, out, arg)
		if err != nil {
			slog.Error("bg command failed", "chat", in.ChatID, "err", err)
			reply = engine.UserFacingFor(err, s.engineName())
			btns = nil
		}
		if strings.TrimSpace(reply) != "" {
			s.sendReplyOrButtons(ctx, out, in.ChatID, reply, btns)
		}
		return true
	}

	if in.IsGroup {
		return false
	}
	bgID, ok := parseBgTaskHeaderID(in.ReplyToText)
	if !ok || s.Store == nil {
		return false
	}
	task, exists, err := s.Store.BgTaskByID(ctx, bgID)
	if err != nil || !exists || (task.ChatID != in.ChatID && task.UserID != in.UserID) {
		return false
	}
	reply, btns, runErr := s.continueBgTaskFromInbound(ctx, in, out, task, in.Text)
	if runErr != nil {
		slog.Error("bg quote-reply continue failed", "bg_task", bgID, "err", runErr)
		reply = engine.UserFacingFor(runErr, s.engineName())
		btns = nil
	}
	if strings.TrimSpace(reply) != "" {
		s.sendReplyOrButtons(ctx, out, in.ChatID, reply, btns)
	}
	return true
}

func (s *Service) bgCommand(ctx context.Context, in platform.Inbound, out platform.Replier, arg string) (string, [][]platform.Button, error) {
	if s.Store == nil {
		return "当前未启用持久化存储，无法使用后台任务。", nil, nil
	}
	targetChatID := in.ChatID
	if in.IsGroup || s.isKnownGroupChat(ctx, in.Platform, in.ChatID) {
		resolved, dmErr := s.resolveTaskOriginChat(ctx, in)
		if dmErr != nil {
			return "⚠️ " + dmErr.Error(), nil, nil
		}
		targetChatID = resolved
	}

	trimmed := strings.TrimSpace(arg)
	fields := strings.Fields(trimmed)

	if len(fields) == 0 && len(in.Images) == 0 && len(in.Files) == 0 && len(in.Voices) == 0 {
		return s.bgList(ctx, in.Platform, targetChatID)
	}
	if len(fields) > 0 && len(in.Images) == 0 && len(in.Files) == 0 && len(in.Voices) == 0 {
		sub := strings.ToLower(fields[0])
		switch sub {
		case "help":
			return bgUsage, nil, nil
		case "list", "ls", "status":
			if len(fields) == 1 {
				return s.bgList(ctx, in.Platform, targetChatID)
			}
		case "stop", "cancel", "kill":
			if len(fields) != 2 {
				return "用法：`/bg stop <编号>` 或 `/bg stop all`", nil, nil
			}
			return s.bgStop(ctx, in.Platform, targetChatID, fields[1])
		case "continue", "cont":
			if len(fields) < 2 {
				return "用法：`/bg continue <编号> [补充说明]`", nil, nil
			}
			id, parseErr := strconv.ParseInt(strings.TrimPrefix(fields[1], "#"), 10, 64)
			if parseErr != nil || id <= 0 {
				return "后台任务编号不正确，可发 `/bg` 查看。", nil, nil
			}
			task, ok, err := s.Store.BgTaskByID(ctx, id)
			if err != nil {
				return "", nil, err
			}
			if !ok || (task.ChatID != targetChatID && task.UserID != in.UserID) {
				return fmt.Sprintf("没有 #%d 这个后台任务，可发 `/bg` 查看。", id), nil, nil
			}
			_, afterSub, _ := cutFirstField(trimmed)
			_, extraPrompt, _ := cutFirstField(afterSub)
			return s.continueBgTaskFromInbound(ctx, in, out, task, extraPrompt)
		case "resume":
			_, extraPrompt, _ := cutFirstField(trimmed)
			return s.bgResumeForeground(ctx, in, out, targetChatID, extraPrompt)
		}
	}

	return s.startNewBgTask(ctx, in, out, targetChatID, trimmed, "", "", "")
}

func (s *Service) bgList(ctx context.Context, plat, chatID string) (string, [][]platform.Button, error) {
	items, err := s.Store.BgTasksByChat(ctx, plat, chatID, 8)
	if err != nil {
		return "", nil, err
	}
	if len(items) == 0 {
		return "当前没有后台任务。\n\n" + bgUsage, nil, nil
	}

	runningMap := make(map[int64]bool)
	var b strings.Builder
	b.WriteString("🧵 后台任务列表（引用推送消息回复可多轮交互）：\n")
	for _, item := range items {
		run, active := s.isBgRunning(item.ID)
		runningMap[item.ID] = active
		var stateLabel string
		switch {
		case active:
			act, _ := run.snapshot()
			if act == "" {
				act = item.LastActivity
			}
			if act == "" {
				act = "正在处理"
			}
			stateLabel = fmt.Sprintf("运行中 · %s · 已运行 %s", act, formatElapsedCompact(time.Since(run.startedAt)))
		case item.Status == "completed":
			stateLabel = "已完成"
		case item.Status == "paused":
			stateLabel = "已暂停（待继续）"
		case item.Status == "interrupted":
			stateLabel = "重启中断（可继续）"
		case item.Status == "stopped":
			stateLabel = "已手动停止"
		case item.Status == "failed":
			stateLabel = "执行失败"
		case item.Status == "running":
			stateLabel = "状态残留（已不在运行）"
		default:
			stateLabel = item.Status
		}
		ts := ""
		if !item.UpdatedAt.IsZero() {
			ts = " · " + item.UpdatedAt.In(s.location()).Format("01-02 15:04")
		}
		fmt.Fprintf(&b, "#%d [%s%s] %s\n", item.ID, stateLabel, ts, item.Summary)
	}
	return strings.TrimSpace(b.String()), bgListButtons(items, runningMap), nil
}

func (s *Service) bgStop(ctx context.Context, plat, chatID, rawTarget string) (string, [][]platform.Button, error) {
	if strings.EqualFold(strings.TrimSpace(rawTarget), "all") {
		s.bgMu.Lock()
		var targets []*activeBgRun
		for _, r := range s.bgRuns {
			if r.platform == plat && r.chatID == chatID {
				targets = append(targets, r)
			}
		}
		s.bgMu.Unlock()
		if len(targets) == 0 {
			return "当前没有正在运行的后台任务。", nil, nil
		}
		for _, r := range targets {
			r.markStopped()
			r.cancel()
			_ = s.Store.UpdateBgTaskStatus(ctx, r.id, "stopped", "已手动停止")
		}
		return fmt.Sprintf("已终止 %d 个正在运行的后台任务。", len(targets)), nil, nil
	}

	id, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(rawTarget), "#"), 10, 64)
	if err != nil || id <= 0 {
		return "后台任务编号不正确，可发 `/bg` 查看。", nil, nil
	}
	run, active := s.isBgRunning(id)
	if !active || run.platform != plat || run.chatID != chatID {
		if !active && s.Store != nil {
			if task, ok, getErr := s.Store.BgTaskByID(ctx, id); getErr == nil && ok &&
				task.Platform == plat && task.ChatID == chatID && task.Status == "running" {
				_ = s.Store.UpdateBgTaskStatus(ctx, id, "stopped", "已清理残留状态")
				return fmt.Sprintf("后台任务 #%d 已不在运行，已清理残留状态。", id), nil, nil
			}
		}
		return fmt.Sprintf("后台任务 #%d 当前不在运行中。", id), nil, nil
	}
	run.markStopped()
	run.cancel()
	_ = s.Store.UpdateBgTaskStatus(ctx, id, "stopped", "已手动停止")
	return fmt.Sprintf("已终止后台任务 #%d。", id), nil, nil
}

func (s *Service) bgResumeForeground(ctx context.Context, in platform.Inbound, out platform.Replier, targetChatID, extraPrompt string) (string, [][]platform.Button, error) {
	chat, err := s.Store.Chat(ctx, in.Platform, targetChatID)
	if err != nil {
		return "", nil, err
	}
	if strings.TrimSpace(chat.SessionID) == "" {
		return "当前聊天没有可转入后台的已保存会话，请直接发送 `/bg <任务指令>` 开启后台任务。", nil, nil
	}
	prompt := "继续"
	if strings.TrimSpace(extraPrompt) != "" {
		prompt = "继续：" + strings.TrimSpace(extraPrompt)
	}
	// Detach from the foreground chat so the user can immediately start a new topic in the main lane.
	if err := s.Store.ClearSession(ctx, in.Platform, targetChatID); err != nil {
		return "", nil, err
	}
	return s.startNewBgTask(ctx, in, out, targetChatID, prompt, chat.SessionID, chat.Model, normalizeSandboxProfile(chat.Sandbox))
}

func (s *Service) continueBgTaskFromInbound(ctx context.Context, in platform.Inbound, out platform.Replier, task store.BgTask, extraPrompt string) (string, [][]platform.Button, error) {
	if run, active := s.isBgRunning(task.ID); active {
		act, _ := run.snapshot()
		if act == "" {
			act = "正在处理"
		}
		return fmt.Sprintf("⏳ 后台任务 #%d 当前仍在运行中（%s，已运行 %s）。如需中止请发 `/bg stop %d`。",
			task.ID, act, formatElapsedCompact(time.Since(run.startedAt)), task.ID), bgSubmittedButtons(task.ID), nil
	}
	if s.activeBgCountForChat(task.Platform, task.ChatID) >= s.maxBgTasksPerChat() {
		return fmt.Sprintf("当前已有 %d 个后台任务正在运行，请等其中一个完成或先用 `/bg stop` 停止后再继续。", s.maxBgTasksPerChat()), nil, nil
	}
	prompt := strings.TrimSpace(extraPrompt)
	if prompt == "" && len(in.Images) == 0 && len(in.Files) == 0 && len(in.Voices) == 0 {
		prompt = "继续"
	}
	inCopy := in
	inCopy.ChatID = task.ChatID
	inCopy.Text = prompt
	preparedPrompt, images, extraReadDirs, failure := s.prepareBgInputs(ctx, inCopy)
	if failure != "" {
		return failure, nil, nil
	}
	if err := s.Store.UpdateBgTaskPromptAndStatus(ctx, task.ID, preparedPrompt, in.MessageID, "running", "已唤醒继续执行"); err != nil {
		return "", nil, err
	}
	task.Prompt = preparedPrompt
	if in.MessageID != "" {
		task.ReplyToMsgID = in.MessageID
	}
	task.Status = "running"

	s.launchBgRunner(ctx, task, durableAsyncReplier(out), images, extraReadDirs)
	return fmt.Sprintf("🧵 后台任务 #%d（%s）已在后台继续执行，完成后会自动推送结果。", task.ID, task.Summary), bgSubmittedButtons(task.ID), nil
}

func (s *Service) startNewBgTask(ctx context.Context, in platform.Inbound, out platform.Replier, targetChatID, rawPrompt, existingSessionID, existingModel, existingSandbox string) (string, [][]platform.Button, error) {
	if s.activeBgCountForChat(in.Platform, targetChatID) >= s.maxBgTasksPerChat() {
		return fmt.Sprintf("当前已有 %d 个后台任务正在运行，请等其中一个完成或先用 `/bg stop` 停止后再提交新后台任务。", s.maxBgTasksPerChat()), nil, nil
	}
	inCopy := in
	inCopy.ChatID = targetChatID
	inCopy.Text = rawPrompt

	preparedPrompt, images, extraReadDirs, failure := s.prepareBgInputs(ctx, inCopy)
	if failure != "" {
		return failure, nil, nil
	}
	if strings.TrimSpace(preparedPrompt) == "" && len(images) == 0 {
		return bgUsage, nil, nil
	}

	model := strings.TrimSpace(existingModel)
	if model == "" {
		if chat, err := s.Store.Chat(ctx, in.Platform, targetChatID); err == nil {
			model = chat.Model
		}
	}
	summary := summarizeSessionTitle(rawPrompt)
	if existingSessionID != "" && strings.HasPrefix(rawPrompt, "继续") {
		summary = "转后台继续会话"
	}
	task := store.BgTask{
		Platform:     in.Platform,
		ChatID:       targetChatID,
		UserID:       in.UserID,
		ReplyToMsgID: in.MessageID,
		SessionID:    strings.TrimSpace(existingSessionID),
		Model:        model,
		Sandbox:      existingSandbox,
		Prompt:       preparedPrompt,
		Summary:      summary,
		Status:       "running",
		LastActivity: "准备启动",
	}
	id, err := s.Store.AddBgTask(ctx, task)
	if err != nil {
		return "", nil, err
	}
	task.ID = id

	asyncOut := durableAsyncReplier(out)
	if in.IsGroup || targetChatID != in.ChatID {
		if sender := s.Senders[in.Platform]; sender != nil {
			asyncOut = sender
		}
	}
	s.launchBgRunner(ctx, task, asyncOut, images, extraReadDirs)

	destNote := "运行结束后会自动把结果推送到这里"
	if in.IsGroup || targetChatID != in.ChatID {
		destNote = "运行结束后会自动把结果推送到你的私聊"
	}
	msg := fmt.Sprintf("🧵 已转入后台执行（后台任务 #%d：%s）。\n当前聊天不会阻塞，你可以继续正常对话；%s（发 `/bg` 查看进度，`/bg stop %d` 可中止）。",
		id, summary, destNote, id)
	return msg, bgSubmittedButtons(id), nil
}

func (s *Service) prepareBgInputs(ctx context.Context, in platform.Inbound) (prompt string, images []engine.Image, extraReadDirs []string, failure string) {
	if media.HasImageRequestIntent(in.Text) {
		if safetyErr := media.CheckPromptSafety(in.Text); safetyErr != nil {
			return "", nil, nil, safetyErr.Error()
		}
	}
	text := strings.TrimSpace(in.Text)
	if len(in.Voices) > 0 {
		vp := s.prepareInboundVoices(ctx, in)
		if vp.failure != "" {
			return "", nil, nil, vp.failure
		}
		text = formatVoicePrompt(text, vp)
		extraReadDirs = vp.readDirs
	}
	in.Text = text
	uploaded, fileFailure := s.saveUploads(ctx, in)
	if fileFailure != "" {
		return "", nil, nil, fileFailure
	}
	imgs, imgFailure := s.loadImages(ctx, in)
	if imgFailure != "" {
		return "", nil, nil, imgFailure
	}
	prompt = text
	if len(imgs) > 0 {
		prompt = imagePrompt(prompt, len(imgs))
	}
	if len(uploaded) > 0 {
		prompt = formatUploadedFilesPrompt(prompt, uploaded, true)
	}
	prompt = s.withLinkPrefetch(ctx, text, prompt)
	return prompt, imgs, extraReadDirs, ""
}

func (s *Service) launchBgRunner(parentCtx context.Context, task store.BgTask, out platform.Replier, images []engine.Image, extraReadDirs []string) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	runCtx, cancel := context.WithCancel(parentCtx)
	run := &activeBgRun{
		id:        task.ID,
		platform:  task.Platform,
		chatID:    task.ChatID,
		cancel:    cancel,
		startedAt: s.now(),
	}
	s.bgMu.Lock()
	if s.bgRuns == nil {
		s.bgRuns = make(map[int64]*activeBgRun)
	}
	s.bgRuns[task.ID] = run
	s.bgMu.Unlock()

	go func() {
		defer func() {
			s.bgMu.Lock()
			delete(s.bgRuns, task.ID)
			s.bgMu.Unlock()
			cancel()
		}()
		s.executeBgTask(runCtx, run, task, out, images, extraReadDirs)
	}()
}

func (s *Service) executeBgTask(ctx context.Context, run *activeBgRun, task store.BgTask, out platform.Replier, images []engine.Image, extraReadDirs []string) {
	setupCtx, setupCancel := newBgOpContext(ctx, bgDeliveryTimeout)

	deliverOut, deliverChatID := s.resolveBgDeliveryTarget(setupCtx, task, out)
	if deliverOut == nil || deliverChatID == "" {
		_ = s.Store.UpdateBgTaskStatus(setupCtx, task.ID, "failed", "无法解析私聊接收通道")
		setupCancel()
		slog.Error("no delivery target for background task", "bg_task", task.ID, "platform", task.Platform)
		return
	}

	model := strings.TrimSpace(task.Model)
	if model == "" {
		if chat, err := s.Store.Chat(setupCtx, task.Platform, deliverChatID); err == nil {
			model = chat.Model
		}
	}

	isNew := strings.TrimSpace(task.SessionID) == ""
	sessionID := strings.TrimSpace(task.SessionID)
	if isNew {
		genID, err := newUUID()
		if err != nil {
			_ = s.Store.UpdateBgTaskStatus(setupCtx, task.ID, "failed", "初始化会话失败")
			s.send(setupCtx, deliverOut, deliverChatID, fmt.Sprintf("%s%d 执行失败（%s）\n\n%s",
				bgHeaderPrefix, task.ID, task.Summary, engine.UserFacingFor(err, s.engineName())))
			setupCancel()
			return
		}
		sessionID = genID
	}

	var persistedSid atomic.Value
	persistedSid.Store(sessionID)

	bgPrompt := task.Prompt
	if proj, hasProj := s.activeProject(setupCtx, task.Platform, deliverChatID); hasProj {
		bgPrompt = withProjectGuidance(bgPrompt, proj, true)
	}
	if preset, hasPreset := s.activePreset(setupCtx, task.Platform, deliverChatID); hasPreset {
		bgPrompt = withPresetGuidance(bgPrompt, preset, true)
	}
	opts := engine.ReplyOptions{
		SessionID:  sessionID,
		NewSession: isNew,
		Model:      model,
		Prompt:     bgPrompt,
		WebSearch:  s.WebSearch,
		ImageGen:   s.canGenerateImages(deliverOut),
		Images:     images,
		ReadDirs:   extraReadDirs,
		Memories:   s.chatMemories(setupCtx, task.Platform, deliverChatID),
	}
	var profile string
	if isNew {
		profile = s.newSessionOptionsForChat(setupCtx, task.Platform, deliverChatID, &opts)
	} else {
		profile = normalizeSandboxProfile(task.Sandbox)
		opts.Sandbox = profile
		opts.ShellTools = s.shellEnabled(setupCtx)
		if ready, curProfile, rw, _ := s.fileAccessForChat(setupCtx, task.Platform, deliverChatID); ready {
			if curProfile == "" {
				opts.Sandbox = ""
				profile = ""
			}
			opts.FileTools = true
			opts.WriteDirs = rw
		}
	}
	s.applyTurnProjectAccess(setupCtx, task.Platform, deliverChatID, extraReadDirs, &opts)
	primaryBgModel := opts.Model
	bgCandidates := s.planModelCandidates(setupCtx, primaryBgModel)
	setupCancel()

	var lastStoreAct time.Time
	var actMu sync.Mutex
	opts.OnTool = func(tu engine.ToolUse) {
		act := progressText(tu)
		run.setActivity(act)
		actMu.Lock()
		shouldPersist := lastStoreAct.IsZero() || time.Since(lastStoreAct) >= 3*time.Second
		if shouldPersist {
			lastStoreAct = time.Now()
		}
		actMu.Unlock()
		if shouldPersist {
			opCtx, opCancel := newBgOpContext(ctx, bgOpTimeout)
			_ = s.Store.UpdateBgTaskActivity(opCtx, task.ID, act)
			opCancel()
		}
	}
	opts.OnSession = func(liveID string) {
		liveID = strings.TrimSpace(liveID)
		if liveID == "" {
			return
		}
		persistedSid.Store(liveID)
		opCtx, opCancel := newBgOpContext(ctx, bgOpTimeout)
		_ = s.Store.UpdateBgTaskSession(opCtx, task.ID, liveID, opts.Model, profile)
		_, _ = s.Store.SaveSessionHistory(opCtx, task.Platform, deliverChatID, liveID, fmt.Sprintf("[后台 #%d] %s", task.ID, task.Summary), opts.Model, profile, false)
		opCancel()
	}

	bgIn := platform.Inbound{
		Platform:    task.Platform,
		ChatID:      deliverChatID,
		UserID:      task.UserID,
		MessageID:   task.ReplyToMsgID,
		Text:        task.Prompt,
		TextMessage: true,
	}
	if len(bgCandidates) > 0 {
		opts.Model = bgCandidates[0]
	}
	triedBgModels := map[string]bool{strings.ToLower(opts.Model): true}
	var bgFallbackUsed string
	if !strings.EqualFold(opts.Model, primaryBgModel) {
		bgFallbackUsed = opts.Model
	}

	res, err := s.reply(ctx, bgIn, deliverOut, opts)
	if err != nil && opts.Sandbox != "" && sandboxUnavailable(err) {
		opts.Sandbox = ""
		profile = ""
		res, err = s.reply(ctx, bgIn, deliverOut, opts)
	}
	if err != nil && isModelUnavailableError(err) && strings.EqualFold(opts.Model, primaryBgModel) {
		opCtx, opCancel := newBgOpContext(ctx, bgOpTimeout)
		nextModel, ok := s.tryHealChatModel(opCtx, task.Platform, deliverChatID, opts.Model)
		opCancel()
		if ok {
			primaryBgModel = nextModel
			opts.Model = nextModel
			bgFallbackUsed = ""
			triedBgModels[strings.ToLower(nextModel)] = true
			res, err = s.reply(ctx, bgIn, deliverOut, opts)
		}
	}
	for err != nil && isRateLimitOrQuotaError(err) {
		s.markModelCooldown(opts.Model)
		nextCand := ""
		for _, c := range bgCandidates {
			if !triedBgModels[strings.ToLower(c)] {
				nextCand = c
				break
			}
		}
		if nextCand == "" {
			break
		}
		triedBgModels[strings.ToLower(nextCand)] = true
		opts.Model = nextCand
		bgFallbackUsed = nextCand
		res, err = s.reply(ctx, bgIn, deliverOut, opts)
	}
	if err == nil {
		s.clearModelCooldown(opts.Model)
		if bgFallbackUsed != "" && !strings.EqualFold(bgFallbackUsed, primaryBgModel) {
			res.text = strings.TrimSpace(res.text) + "\n\n" + formatModelFallbackNotice(primaryBgModel, bgFallbackUsed)
		}
	}
	if err != nil && !isNew && sessionMissing(err) {
		if freshID, idErr := newUUID(); idErr == nil {
			opts.SessionID = freshID
			opts.NewSession = true
			opCtx, opCancel := newBgOpContext(ctx, bgOpTimeout)
			profile = s.newSessionOptionsForChat(opCtx, task.Platform, deliverChatID, &opts)
			s.applyTurnProjectAccess(opCtx, task.Platform, deliverChatID, extraReadDirs, &opts)
			opCancel()
			res, err = s.reply(ctx, bgIn, deliverOut, opts)
		}
	}

	_, wasStopped := run.snapshot()
	if wasStopped || (ctx.Err() != nil && !engine.IsTimeout(err)) {
		// Stopped explicitly via `/bg stop` or daemon shutdown (handled by RecoverInterruptedBackgroundTasks on next boot if daemon died).
		return
	}

	// Start a fresh delivery timeout AFTER the engine turn finishes so long-running tasks
	// always persist their final status and deliver completion messages reliably.
	deliveryCtx, deliveryCancel := newBgOpContext(ctx, bgDeliveryTimeout)
	defer deliveryCancel()

	finalSid := strings.TrimSpace(res.sessionID)
	if finalSid == "" {
		if v, _ := persistedSid.Load().(string); strings.TrimSpace(v) != "" {
			finalSid = strings.TrimSpace(v)
		}
	}
	var savedHistID int64
	if finalSid != "" && (err == nil || isContinuableStop(err)) {
		_ = s.Store.UpdateBgTaskSession(deliveryCtx, task.ID, finalSid, opts.Model, profile)
		savedHistID, _ = s.Store.SaveSessionHistory(deliveryCtx, task.Platform, deliverChatID, finalSid, fmt.Sprintf("[后台 #%d] %s", task.ID, task.Summary), opts.Model, profile, false)
	}

	elapsed := formatElapsedCompact(s.now().Sub(run.startedAt))

	if err != nil {
		body := engine.UserFacingFor(err, s.engineName())
		if isContinuableStop(err) {
			_ = s.Store.UpdateBgTaskStatus(deliveryCtx, task.ID, "paused", "阶段暂停（待继续）")
			header := fmt.Sprintf("%s%d 阶段暂停（耗时 %s）：%s", bgHeaderPrefix, task.ID, elapsed, task.Summary)
			msg := header + "\n\n" + body + "\n\n💡 直接「引用回复」本条消息或点击下方按钮，即可在后台接着执行。"
			s.sendReplyOrButtons(deliveryCtx, deliverOut, deliverChatID, msg, bgResultButtons(task.ID, savedHistID, true))
			s.flushFiles(deliveryCtx, deliverOut, deliverChatID, task.ReplyToMsgID, res.files)
			return
		}
		_ = s.Store.UpdateBgTaskStatus(deliveryCtx, task.ID, "failed", "执行失败")
		header := fmt.Sprintf("%s%d 执行失败（耗时 %s）：%s", bgHeaderPrefix, task.ID, elapsed, task.Summary)
		msg := header + "\n\n" + body
		s.sendReplyOrButtons(deliveryCtx, deliverOut, deliverChatID, msg, bgResultButtons(task.ID, savedHistID, finalSid != ""))
		return
	}

	_ = s.Store.UpdateBgTaskStatus(deliveryCtx, task.ID, "completed", "已完成")
	text := strings.TrimSpace(res.text)
	if text == "" || text == noReply {
		if len(res.files) > 0 {
			text = mediaDeliveredFallback
		} else {
			text = "任务已执行完毕（无额外文本输出）。"
		}
	}
	header := fmt.Sprintf("%s%d 已完成（耗时 %s）：%s", bgHeaderPrefix, task.ID, elapsed, task.Summary)
	msg := header + "\n\n" + text
	s.sendReplyOrButtons(deliveryCtx, deliverOut, deliverChatID, msg, bgResultButtons(task.ID, savedHistID, false))
	s.flushFiles(deliveryCtx, deliverOut, deliverChatID, task.ReplyToMsgID, res.files)
}

func (s *Service) resolveBgDeliveryTarget(ctx context.Context, task store.BgTask, fallbackOut platform.Replier) (platform.Replier, string) {
	chatID := strings.TrimSpace(task.ChatID)
	if sender := s.Senders[task.Platform]; sender != nil {
		pseudoTask := store.Task{
			Platform: task.Platform,
			ChatID:   chatID,
			UserID:   task.UserID,
		}
		if resolved := s.resolvePlatformChatForTask(ctx, task.Platform, pseudoTask); resolved != "" {
			chatID = resolved
		}
		if fallbackOut != nil {
			return fallbackOut, chatID
		}
		return sender, chatID
	}
	return fallbackOut, chatID
}

// RecoverInterruptedBackgroundTasks inspects any background tasks left in "running" state
// from a previous process lifecycle (e.g. daemon restart or self-upgrade), marks them as
// "interrupted", and proactively notifies the user with a one-click continue button.
func (s *Service) RecoverInterruptedBackgroundTasks(ctx context.Context) {
	if s.Store == nil {
		return
	}
	stale, err := s.Store.RunningBgTasks(ctx)
	if err != nil || len(stale) == 0 {
		return
	}
	for _, task := range stale {
		_ = s.Store.UpdateBgTaskStatus(ctx, task.ID, "interrupted", "因服务重启中断")
		out, chatID := s.resolveBgDeliveryTarget(ctx, task, nil)
		if out == nil || chatID == "" {
			continue
		}
		var savedHistID int64
		if task.SessionID != "" {
			savedHistID, _ = s.Store.SaveSessionHistory(ctx, task.Platform, chatID, task.SessionID, fmt.Sprintf("[后台 #%d] %s", task.ID, task.Summary), task.Model, task.Sandbox, false)
		}
		msg := fmt.Sprintf("⚠️ %s%d（%s）在运行期间遇到服务重启已中断。\n点击下方按钮或直接引用本消息回复，即可在后台继续执行。",
			bgHeaderPrefix, task.ID, task.Summary)
		s.sendReplyOrButtons(ctx, out, chatID, msg, bgResultButtons(task.ID, savedHistID, true))
	}
}

func isContinuableStop(err error) bool {
	if err == nil {
		return false
	}
	if engine.IsMaxTurns(err) {
		return true
	}
	if !engine.IsTimeout(err) {
		return false
	}
	var re *engine.RunError
	return errors.As(err, &re) && (re.TimedOut || re.IdleTimedOut || strings.TrimSpace(re.SessionID) != "" || strings.TrimSpace(re.PartialText) != "")
}
