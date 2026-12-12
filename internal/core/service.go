package core

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rshun/agent-bot/internal/actions"
	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/group"
	"github.com/rshun/agent-bot/internal/media"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/sandbox"
	"github.com/rshun/agent-bot/internal/schedule"
	"github.com/rshun/agent-bot/internal/store"
	"github.com/rshun/agent-bot/internal/upgrade"
)

// emptyReplyText is shown when a turn finishes without any answer text.
const emptyReplyText = "处理失败：没有得到回复。"

// Engine is the AI CLI backend surface used by the chat core.
type Engine = engine.Engine

// Service accepts chat messages, keeps per-chat context, and answers commands.
type Service struct {
	Store  *store.Store
	Engine Engine
	// AllowedUsers maps a platform name to the user IDs that may talk to the bot there.
	AllowedUsers map[string]map[string]struct{}
	// AdminUsers optionally restricts administrative actions (such as /upgrade) to specific user IDs per platform.
	AdminUsers map[string]map[string]struct{}
	QueueLimit int
	Version    string
	// WebSearch lets the engine search the web and open pages during chat turns.
	WebSearch bool
	// DisableLinkPrefetch turns off automatic URL / GitHub / X / webpage pre-fetching in user messages.
	DisableLinkPrefetch bool
	// LinkFetcher overrides the built-in SSRF-safe URL fetcher when non-nil (primarily for testing).
	LinkFetcher func(ctx context.Context, rawURL string) (string, error)
	// AllowShell is the default shell execution setting when not overridden via /shell.
	AllowShell bool
	// UploadDir is where user-uploaded document attachments are saved for the engine to inspect.
	UploadDir string
	// MediaDir is the bot-managed directory (<DATA_DIR>/media) for standard pronunciation audio and downloaded web images.
	MediaDir string
	// Synthesizer overrides the default pronunciation synthesizer when non-nil (primarily for testing).
	Synthesizer *media.Synthesizer
	// Transcriber handles inbound voice-message speech-to-text when non-nil.
	Transcriber *media.Transcriber
	// MediaHTTP overrides the SSRF-safe HTTP client used for pronunciation and web image fetches when non-nil.
	MediaHTTP *http.Client
	// GroupBus coordinates multi-agent conversations across bot instances in Telegram groups and Discord channels.
	GroupBus *group.Bus
	// AllowedGroups maps platform name to pre-authorized group/channel IDs.
	AllowedGroups map[string]map[string]struct{}
	// GroupMaxTurns caps automatic agent relay turns per human message (defaults to 4).
	GroupMaxTurns int
	// GroupMode is the group trigger mode (locked to "mention" for human-directed compliance).
	GroupMode string
	// GroupTrainingOptOut attests that connected accounts have model training disabled so peer AI outputs may be shared in group context.
	GroupTrainingOptOut bool
	// BotProfiles stores this bot instance's own handle/ID per platform for group peer registration and @routing.
	BotProfiles map[string]group.PeerInfo
	// ImageAuditor is the post-generation / pre-send visual compliance review hook.
	// Defaults to media.NoopImageAuditor{} placeholder when nil.
	ImageAuditor media.ImageAuditor
	// Sandbox limits file access for new sessions; nil turns file tools off.
	Sandbox *sandbox.Manager
	// Actions is the local MCP server for per-turn chat actions; nil means no MCP channel.
	Actions *actions.Server
	// Senders post scheduled task results to a chat, keyed by platform name.
	Senders         map[string]platform.Replier
	Location        *time.Location
	TaskLimit       int
	TaskMinInterval time.Duration
	// ScriptDirs are the only directories whose scripts may be bound to script tasks.
	ScriptDirs []string
	// ScriptTimeout bounds one script task run; 0 means 30 minutes.
	ScriptTimeout time.Duration
	// ScriptLogDir keeps each script task's full output (<DATA_DIR>/task-logs).
	ScriptLogDir string
	// ScriptEnv are extra KEY=VALUE entries for script tasks (e.g. AGENT_BOT_BIN, CODEX_BOT_BIN, GROK_BOT_BIN, BOT_ENV_FILE).
	ScriptEnv []string
	// Scheduler syncs scheduled tasks into the host OS's native scheduler
	// (Linux crontab, macOS launchd LaunchAgents, Windows Task Scheduler).
	Scheduler        schedule.Backend
	SchedulerInitErr error
	// Crontab syncs scheduled tasks into the OS user crontab when Scheduler is nil.
	Crontab *schedule.Crontab
	// ShowProgress controls whether an editable "处理中…" status message is sent before the answer.
	ShowProgress bool
	// ProgressInterval is the shortest gap between edits of a progress message; 0 means 3 seconds.
	ProgressInterval time.Duration
	// PlatformProgressIntervals optionally overrides ProgressInterval per platform (0 disables throttling).
	PlatformProgressIntervals map[string]time.Duration
	// AutoProgressDelay automatically opens a progress status message when a turn exceeds this duration
	// even if ShowProgress is false (0 disables automatic delayed progress).
	AutoProgressDelay time.Duration
	// ProgressHeartbeat periodically refreshes the progress message with elapsed time while a long tool runs.
	ProgressHeartbeat time.Duration
	// MaxBgTasksPerChat caps concurrent `/bg` background tasks per chat (defaults to 3).
	MaxBgTasksPerChat int
	// ImageLoadTimeout bounds downloading the pictures of one message; 0 means 3 minutes.
	ImageLoadTimeout time.Duration
	// Upgrader inspects, verifies, stages, and commits agent-bot binary updates.
	Upgrader *upgrade.Upgrader
	// BackupDir stores online SQLite backups created prior to self-upgrades (<DATA_DIR>/backups).
	BackupDir string
	// DrainTimeout bounds how long /upgrade waits for other active sessions to finish; 0 means 60s.
	DrainTimeout time.Duration
	// AutoUpgrade is the default startup setting for daily background upgrades (overridable via /upgrade auto).
	AutoUpgrade bool
	// AutoUpgradeTime is the daily HH:MM check time in Location (defaults to "04:30").
	AutoUpgradeTime string
	// RequestRestart signals the host daemon to gracefully close resources and exec the new binary.
	RequestRestart func(exePath string)
	// FallbackModels is the ordered backup model chain tried automatically when a turn hits HTTP 429 or quota exhaustion.
	FallbackModels []string
	// ModelCooldown bounds how long a rate-limited primary model is skipped in favor of FallbackModels (defaults to 5m).
	ModelCooldown time.Duration
	// RiskShimDir holds managed wrapper scripts (<DATA_DIR>/risk-shims) that route high-risk CLI binaries through interactive chat approval.
	RiskShimDir string
	// ApprovalTimeout bounds how long a paused high-risk operation waits for an in-chat button click before auto-denying (defaults to 2m).
	ApprovalTimeout time.Duration
	// Now is the clock for scheduling; nil means time.Now.
	Now func() time.Time

	mu                sync.Mutex
	bgMu              sync.Mutex
	bgRuns            map[int64]*activeBgRun
	approvalMu        sync.Mutex
	pendingApprovals  map[string]*pendingApproval
	sessionApprovals  map[string]map[string]bool
	upgradeMu         sync.Mutex
	upgrading         atomic.Bool
	lanes             map[string]*lane
	dmChannels        map[string]string
	groupWake         chan struct{}
	groupCancels      map[string]context.CancelFunc
	groupMedia        map[string]cachedGroupMedia
	modelCooldowns    map[string]time.Time
	lastSchedErr      error
	pendingRestartExe string
}

type lane struct {
	ch        chan item
	mu        sync.Mutex
	depth     int
	active    context.CancelFunc
	runSeq    uint64
	stopEpoch uint64
}

type item struct {
	ctx     context.Context
	baseCtx context.Context
	in      platform.Inbound
	out     platform.Replier
	epoch   uint64
	// task is set when the item is a scheduled run rather than a user message.
	task *store.Task
}

func normalizeScopedInbound(in platform.Inbound) platform.Inbound {
	if in.ThreadID != "" && !strings.Contains(in.ChatID, platform.TopicSeparator) {
		if in.ParentChatID == "" {
			in.ParentChatID = strings.TrimSpace(in.ChatID)
		}
		in.ChatID = platform.FormatScopedChatID(in.ChatID, in.ThreadID)
		return in
	}
	if base, tid := platform.SplitScopedChatID(in.ChatID); tid != "" {
		if in.ThreadID == "" {
			in.ThreadID = tid
		}
		if in.ParentChatID == "" {
			in.ParentChatID = base
		}
	}
	return in
}

func (s *Service) isAdminInbound(in platform.Inbound) bool {
	if in.IsGroup {
		return s.isGroupAdmin(in)
	}
	if admins := s.AdminUsers[in.Platform]; len(admins) > 0 {
		_, ok := admins[in.UserID]
		return ok
	}
	_, ok := s.AllowedUsers[in.Platform][in.UserID]
	return ok
}

// Handle marks an accepted message and queues it on that chat.
func (s *Service) Handle(ctx context.Context, in platform.Inbound, out platform.Replier) {
	if in.Platform == "" {
		in.Platform = platform.Telegram
	}
	in = normalizeScopedInbound(in)
	if in.IsGroup {
		s.handleGroup(ctx, in, out)
		return
	}
	if _, ok := s.AllowedUsers[in.Platform][in.UserID]; !ok {
		s.send(ctx, out, in.ChatID, "没有权限。")
		return
	}
	s.rememberChat(in.Platform, in.ChatID)
	if s.upgrading.Load() {
		s.send(ctx, out, in.ChatID, "机器人正在执行版本升级与重启，请约 5～10 秒后再试。")
		return
	}
	if !in.TextMessage {
		s.send(ctx, out, in.ChatID, unsupportedText)
		return
	}
	text := strings.TrimSpace(in.Text)
	if text == "" && len(in.Images) == 0 && len(in.Files) == 0 && len(in.Voices) == 0 {
		return
	}
	in.Text = text
	limitImages(&in)
	limitFiles(&in)
	// Nothing is downloaded yet: the declared size is enough to refuse an oversize attachment.
	if oversize(in.Images) {
		s.send(ctx, out, in.ChatID, imageTooLargeText)
		return
	}
	if oversizeFiles(in.Files) || oversizeFiles(in.Voices) {
		s.send(ctx, out, in.ChatID, fileTooLargeText)
		return
	}
	if s.tryHandleApprovalInbound(ctx, in, out) {
		return
	}
	if s.tryHandleBackgroundInbound(ctx, in, out) {
		return
	}
	lane := s.lane(in.Platform, in.ChatID)
	if isStopInbound(in, lane.busy()) {
		running, queued := lane.stop()
		s.send(ctx, out, in.ChatID, stopReplyText(running, queued))
		return
	}
	ahead, epoch, ok := lane.reserve(s.limit())
	if !ok {
		s.send(ctx, out, in.ChatID, "前面的消息还在处理，这条先放不下了。等回复后再发。")
		return
	}
	if _, _, command := parseInboundCommand(in); !command {
		if receipt, ok := out.(platform.Receipt); ok {
			if err := receipt.MarkReceived(ctx, in); err != nil {
				// A missing reaction or typing indicator must not prevent the reply.
				slog.Warn("message receipt failed", "platform", in.Platform)
			}
		}
	}
	if ahead > 0 {
		s.send(ctx, out, in.ChatID, fmt.Sprintf("已排队，前面还有 %d 条。", ahead))
	}
	lane.enqueue(item{ctx: ctx, in: in, out: out, epoch: epoch})
}

func (s *Service) limit() int {
	if s.QueueLimit < 1 {
		return 8
	}
	return s.QueueLimit
}

func (s *Service) lane(platformName, chatID string) *lane {
	key := platformName + "\x00" + chatID
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lanes == nil {
		s.lanes = map[string]*lane{}
	}
	ln, ok := s.lanes[key]
	if ok {
		return ln
	}
	ln = &lane{ch: make(chan item, s.limit())}
	s.lanes[key] = ln
	go s.work(ln)
	return ln
}

func (ln *lane) reserve(limit int) (ahead int, epoch uint64, ok bool) {
	ln.mu.Lock()
	defer ln.mu.Unlock()
	if ln.depth >= limit {
		return 0, 0, false
	}
	ahead = ln.depth
	ln.depth++
	return ahead, ln.stopEpoch, true
}

func (ln *lane) busy() bool {
	ln.mu.Lock()
	defer ln.mu.Unlock()
	return ln.depth > 0
}

func (ln *lane) stop() (stoppedRunning bool, droppedQueued int) {
	ln.mu.Lock()
	defer ln.mu.Unlock()
	hadWork := ln.depth > 0
	ln.stopEpoch++
	for {
		select {
		case <-ln.ch:
			ln.depth--
			droppedQueued++
		default:
			goto drained
		}
	}
drained:
	if ln.active != nil {
		ln.runSeq++
		ln.active()
		ln.active = nil
		stoppedRunning = true
	} else if hadWork && ln.depth > 0 {
		// An item was popped from ln.ch and will be dropped immediately via stopEpoch.
		stoppedRunning = true
	}
	return stoppedRunning, droppedQueued
}

func (ln *lane) enqueue(it item) {
	ln.ch <- it
}

func (s *Service) work(ln *lane) {
	for it := range ln.ch {
		baseCtx := it.ctx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		runCtx, cancel := context.WithCancel(baseCtx)
		ln.mu.Lock()
		if it.epoch < ln.stopEpoch {
			ln.depth--
			ln.mu.Unlock()
			cancel()
			continue
		}
		ln.runSeq++
		seq := ln.runSeq
		ln.active = cancel
		ln.mu.Unlock()

		it.baseCtx = baseCtx
		it.ctx = runCtx
		s.dispatch(it)

		ln.mu.Lock()
		if ln.runSeq == seq {
			ln.active = nil
		}
		ln.depth--
		ln.mu.Unlock()
		cancel()
	}
}

func (s *Service) dispatch(it item) {
	ctx := it.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	baseCtx := it.baseCtx
	stoppedByUser := func() bool {
		return it.baseCtx != nil && ctx.Err() != nil && baseCtx.Err() == nil
	}
	if baseCtx == nil {
		baseCtx = ctx
	}
	if it.task != nil {
		text, files, silent := s.runTask(ctx, it.in, it.out, *it.task)
		if stoppedByUser() {
			return
		}
		if silent {
			slog.Info("scheduled task completed with no output; notification suppressed", "task", it.task.ID)
			return
		}
		s.deliverTask(baseCtx, *it.task, it.in.Platform, it.in.ChatID, it.out, text, files)
		return
	}
	view := s.startProgress(ctx, it)
	reply, quiet, files, buttons, err := s.answerWithButtons(ctx, it.in, it.out, view.onTool(ctx))
	startedProgress := view != nil && view.CloseAndStarted()
	if stoppedByUser() {
		if startedProgress {
			_ = view.Delete(baseCtx)
		}
		return
	}
	if err != nil {
		slog.Error("chat turn failed", "chat", it.in.ChatID, "err", err)
		reply, quiet, files, buttons = engine.UserFacingFor(err, s.engineName()), false, nil, nil
	}
	// The answer is shown first; the files follow it, each quoting the user's message.
	defer func() {
		s.flushFiles(baseCtx, it.out, it.in.ChatID, it.in.MessageID, files)
		s.triggerPendingRestart()
	}()
	if strings.TrimSpace(reply) == "" {
		if quiet {
			// The turn only reacted: the reaction is the answer, so the progress message goes away.
			if startedProgress {
				_ = view.Delete(baseCtx)
			}
			return
		}
		reply = emptyReplyText
	}
	if len(buttons) > 0 {
		if br, ok := it.out.(platform.ButtonReplier); ok {
			if startedProgress {
				_ = view.Delete(baseCtx)
			}
			s.sendWithButtons(baseCtx, br, it.out, it.in.ChatID, reply, buttons)
			return
		}
	}
	if startedProgress {
		// Finish falls back to new messages itself and logs its own failure; do not resend.
		_ = view.Finish(baseCtx, reply)
		return
	}
	s.send(baseCtx, it.out, it.in.ChatID, reply)
}

// answer returns the text to show and the files to send after it. quiet means the turn was
// answered by a reaction alone, so an empty text is not a failure.
func (s *Service) answer(ctx context.Context, in platform.Inbound, out platform.Replier, onTool func(engine.ToolUse)) (text string, quiet bool, files []actions.File, err error) {
	text, quiet, files, _, err = s.answerWithButtons(ctx, in, out, onTool)
	return text, quiet, files, err
}

func (s *Service) answerWithButtons(ctx context.Context, in platform.Inbound, out platform.Replier, onTool func(engine.ToolUse)) (text string, quiet bool, files []actions.File, buttons [][]platform.Button, err error) {
	if cmd, arg, ok := parseInboundCommand(in); ok {
		text, files, buttons, err = s.command(ctx, in, out, cmd, arg, onTool)
		return text, false, files, buttons, err
	}
	hadInboundVoice := len(in.Voices) > 0
	var extraReadDirs []string
	if hadInboundVoice {
		vp := s.prepareInboundVoices(ctx, in)
		if vp.failure != "" {
			return vp.failure, false, nil, nil, nil
		}
		in.Text = formatVoicePrompt(in.Text, vp)
		extraReadDirs = vp.readDirs
	}
	if len(in.Images) == 0 && len(in.Files) == 0 && !hadInboundVoice {
		if upgFocus, ok := parseNaturalUpgradeIntent(in.Text); ok {
			text, buttons, restartExe, err := s.upgradeCommand(ctx, in, upgFocus)
			if restartExe != "" {
				s.setPendingRestart(restartExe)
			}
			return text, false, nil, buttons, err
		}
	}
	if media.HasImageRequestIntent(in.Text) {
		if safetyErr := media.CheckPromptSafety(in.Text); safetyErr != nil {
			return safetyErr.Error(), false, nil, nil, nil
		}
	}
	uploaded, fileFailure := s.saveUploads(ctx, in)
	if fileFailure != "" {
		return fileFailure, false, nil, nil, nil
	}
	var memNote string
	if !in.IsGroup && !hadInboundVoice && len(in.Images) == 0 && len(uploaded) == 0 {
		reply, followup, note, memBtns, handled, err := s.tryNaturalMemory(ctx, in)
		if handled || err != nil {
			return reply, false, nil, memBtns, err
		}
		if followup != "" {
			in.Text = followup
			memNote = note
		}
	} else if !in.IsGroup && !hadInboundVoice {
		if content, rest, ok := parseExplicitMemoryAdd(in.Text); ok {
			r, err := s.memoryAdd(ctx, in, content)
			if err != nil {
				return "", false, nil, nil, err
			}
			memNote = firstNoteLine(r)
			in.Text = rest
		}
	}
	if !in.IsGroup && !hadInboundVoice && len(in.Images) == 0 {
		taskIn := in
		if len(uploaded) > 0 {
			taskIn.Text = formatUploadedFilesPrompt(in.Text, uploaded, false)
		}
		if reply, taskFiles, taskBtns, handled, err := s.tryNaturalTask(ctx, taskIn, out, onTool); handled || err != nil {
			if memNote != "" && reply != "" {
				reply = memNote + "\n\n" + reply
			}
			return reply, false, taskFiles, taskBtns, err
		}
	}
	images, failure := s.loadImages(ctx, in)
	if failure != "" {
		return failure, false, nil, nil, nil
	}
	var continuable bool
	text, quiet, files, continuable, err = s.chatWithExtraState(ctx, in, out, images, uploaded, extraReadDirs, memNote, onTool)
	if err == nil {
		files = s.maybeAppendVoiceReply(ctx, in, out, text, quiet, hadInboundVoice, files)
	}
	var btns [][]platform.Button
	if err == nil && continuable && !in.IsGroup {
		btns = continueTurnButtons()
	}
	return text, quiet, files, btns, err
}

func (s *Service) command(ctx context.Context, in platform.Inbound, out platform.Replier, cmd, arg string, onTool func(engine.ToolUse)) (string, []actions.File, [][]platform.Button, error) {
	switch cmd {
	case "/start", "/help":
		return helpText(s.Version), nil, nil, nil
	case "/status":
		text, btns, err := s.statusCommand(ctx, in)
		return text, nil, btns, err
	case "/stop", "/cancel":
		return "当前没有正在执行的任务。", nil, nil, nil
	case "/bg":
		text, btns, err := s.bgCommand(ctx, in, out, arg)
		return text, nil, btns, err
	case "/continue":
		return s.continueCommand(ctx, in, out, arg, onTool)
	case "/new":
		text, btns, err := s.newTopicCommand(ctx, in, arg)
		return text, nil, btns, err
	case "/sessions", "/session":
		text, btns, err := s.sessionsCommand(ctx, in, arg)
		return text, nil, btns, err
	case "/mcp":
		text, err := s.mcpCommand(ctx, arg)
		return text, nil, nil, err
	case "/model":
		text, btns, err := s.modelCommand(ctx, in, arg)
		return text, nil, btns, err
	case "/quota":
		allowance, err := s.Engine.Allowance(ctx)
		if err != nil {
			return "", nil, nil, err
		}
		text := strings.TrimSpace(engine.FormatAllowance(allowance))
		if s.Store != nil {
			if ledger, lErr := s.Store.SummarizeUsageLedger(ctx, s.now(), s.location()); lErr == nil && (ledger.Last30Days.Turns > 0 || (!allowance.HasUsedPercent && len(allowance.Buckets) == 0)) {
				if text != "" {
					text += "\n\n" + engine.FormatUsageLedger(ledger)
				} else {
					text = engine.FormatUsageLedger(ledger)
				}
			}
		}
		if strings.TrimSpace(text) == "" {
			return "暂时查不到剩余额度。", nil, nil, nil
		}
		return text, nil, nil, nil
	case "/usage":
		var lastUsage *store.UsageReport
		var ledgerText string
		if s.Store != nil {
			if chat, chatErr := s.Store.Chat(ctx, in.Platform, in.ChatID); chatErr == nil {
				lastUsage = chat.LastUsage
			}
			if ledger, lErr := s.Store.SummarizeUsageLedger(ctx, s.now(), s.location()); lErr == nil && ledger.Last30Days.Turns > 0 {
				ledgerText = engine.FormatUsageLedger(ledger)
			}
		}
		allowance, err := s.Engine.Allowance(ctx)
		if err != nil {
			if lastUsage != nil {
				outTxt := engine.FormatUsage(lastUsage, false)
				if ledgerText != "" {
					outTxt += "\n\n" + ledgerText
				}
				return outTxt, nil, nil, nil
			}
			return "", nil, nil, err
		}
		text := strings.TrimSpace(engine.FormatAllowance(allowance))
		if ledgerText != "" {
			if text != "" {
				text += "\n\n" + ledgerText
			} else {
				text = ledgerText
			}
		}
		if text == "" {
			if lastUsage != nil {
				return engine.FormatUsage(lastUsage, false), nil, nil, nil
			}
			return "暂时查不到剩余额度。", nil, nil, nil
		}
		if lastUsage != nil {
			text += "\n\n" + engine.FormatUsage(lastUsage, false)
		}
		return text, nil, nil, nil
	case "/dir":
		text, err := s.dirCommand(ctx, in, arg)
		return text, nil, nil, err
	case "/shell":
		text, btns, err := s.shellCommandForInbound(ctx, in, arg)
		return text, nil, btns, err
	case "/project":
		text, btns, err := s.projectCommand(ctx, in, arg)
		return text, nil, btns, err
	case "/preset":
		text, btns, err := s.presetCommand(ctx, in, arg)
		return text, nil, btns, err
	case "/export":
		text, err := s.exportCommand(ctx, in, out, arg)
		return text, nil, nil, err
	case "/import":
		text, err := s.importCommand(ctx, in, arg)
		return text, nil, nil, err
	case "/audit":
		text, err := s.auditCommand(ctx, in, out, arg)
		return text, nil, nil, err
	case "/approve":
		return "当前没有待确认的高风险操作审批（当触发 git push、删除文件、服务变更或越界写入时会自动弹出确认按钮）。", nil, nil, nil
	case "/memory":
		text, btns, err := s.memoryCommand(ctx, in, arg)
		return text, nil, btns, err
	case "/voice":
		text, btns, err := s.voiceCommand(ctx, in, arg)
		return text, nil, btns, err
	case "/tutor":
		text, btns, err := s.tutorCommand(ctx, in, arg)
		return text, nil, btns, err
	case "/group":
		if !in.IsGroup {
			if s.GroupBus != nil {
				return fmt.Sprintf("多 Agent 群聊共享总线已就绪（目录：%s）。\n请将各个 Bot 拉入同一个 Telegram 群组或 Discord 服务器频道，并在群内发送 `/group on` 开启互聊。", s.GroupBus.Dir()), nil, nil, nil
			}
			return "请在 Telegram 群组或 Discord 服务器频道中使用 `/group`。\n如需多个独立 Bot 实例互相聊天，请在各实例配置中设置相同的共享目录 `GROUP_BUS_DIR`。", nil, nil, nil
		}
		return groupUsageText, nil, nil, nil
	case "/discuss":
		if !in.IsGroup {
			return "请在已开启多 Agent 互通的 Telegram 群组或 Discord 频道中使用 `/discuss <议题>` 发起圆桌讨论。", nil, nil, nil
		}
		return "用法：/discuss <讨论议题>", nil, nil, nil
	case "/task", "/tasks":
		return s.taskCommand(ctx, in, out, arg, onTool)
	case "/dest":
		text, err := s.destCommand(ctx, in, arg)
		return text, nil, nil, err
	case "/upgrade", "/update":
		text, btns, restartExe, err := s.upgradeCommand(ctx, in, arg)
		if restartExe != "" {
			s.setPendingRestart(restartExe)
		}
		return text, nil, btns, err
	case "/reset":
		s.clearSessionApprovals(in.Platform, in.ChatID)
		if err := s.Store.ClearSession(ctx, in.Platform, in.ChatID); err != nil {
			return "", nil, nil, err
		}
		if memories := s.chatMemories(ctx, in.Platform, in.ChatID); len(memories) > 0 {
			return fmt.Sprintf("已清空这个聊天的上下文（%d 条长期记忆继续保留）。", len(memories)), nil, nil, nil
		}
		return "已清空这个聊天的上下文。", nil, nil, nil
	default:
		return "没有这个命令。\n\n" + helpText(s.Version), nil, nil, nil
	}
}

func (s *Service) modelCommand(ctx context.Context, in platform.Inbound, arg string) (string, [][]platform.Button, error) {
	list, err := s.Engine.Models(ctx)
	if err != nil {
		return "", nil, err
	}
	chat, err := s.Store.Chat(ctx, in.Platform, in.ChatID)
	if err != nil {
		return "", nil, err
	}
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return formatModelsPage(chat.Model, list, 1), modelButtonsPage(chat.Model, list, 1), nil
	}
	fields := strings.Fields(arg)
	if len(fields) >= 1 && strings.EqualFold(fields[0], "all") {
		if !s.isAdminInbound(in) {
			return "仅管理员可执行 `/model all` 全局切换模型。", nil, nil
		}
		if len(fields) != 2 {
			return "用法：`/model all <模型名>`（一键切换默认模型及全部私聊/群聊/话题会话）", modelButtonsPage(chat.Model, list, 1), nil
		}
		target := strings.TrimSpace(fields[1])
		if !engine.ValidModelName(target) {
			return "模型名称格式不合法。用 /model 查看可用模型。", modelButtonsPage(chat.Model, list, 1), nil
		}
		if dm, ok := s.Engine.(engine.DefaultModelConfigurer); ok {
			dm.SetDefaultModel(target)
		}
		var updated int64
		if s.Store != nil {
			var setErr error
			updated, setErr = s.Store.SetModelAll(ctx, target)
			if setErr != nil {
				return "", nil, setErr
			}
		}
		s.clearModelCooldown(target)
		s.recordAudit(ctx, in, "", "model", "model_all", target, fmt.Sprintf("updated=%d", updated))
		return fmt.Sprintf("已全局切换默认模型为 %s，并同步更新 %d 个已有私聊/群聊/话题会话。", target, updated), nil, nil
	}
	if len(fields) >= 1 && strings.EqualFold(fields[0], "fallback") {
		if !s.isAdminInbound(in) {
			return "仅管理员可修改备用模型降级链。", nil, nil
		}
		rest := strings.TrimSpace(arg[len(fields[0]):])
		if rest == "" || strings.EqualFold(rest, "list") {
			chain := s.fallbackModels(ctx)
			if len(chain) == 0 {
				return "当前未配置备用模型降级链。\n用法：`/model fallback <模型1,模型2>`（当主模型触发 429 限流或额度耗尽时自动按序降级），或 `/model fallback clear` 清空。", nil, nil
			}
			return fmt.Sprintf("当前备用模型降级链：%s\n（主模型触发 429 限流或额度耗尽时自动按序接管，发 `/model fallback clear` 可清空）", strings.Join(chain, " → ")), nil, nil
		}
		if strings.EqualFold(rest, "clear") || strings.EqualFold(rest, "off") || strings.EqualFold(rest, "none") {
			if s.Store != nil {
				if err := s.Store.PutSetting(ctx, "fallback_models", ""); err != nil {
					return "", nil, err
				}
			}
			s.recordAudit(ctx, in, "", "model", "model_fallback_clear", "clear", "")
			return "已清空备用模型降级链。", nil, nil
		}
		chain := parseFallbackModelTokens(rest)
		if len(chain) == 0 {
			return "用法：`/model fallback <模型1,模型2>` 或 `/model fallback clear`。", nil, nil
		}
		for _, m := range chain {
			if !engine.ValidModelName(m) {
				return fmt.Sprintf("备用模型名称 %q 格式不合法。用 /model 查看可用模型。", m), nil, nil
			}
			s.clearModelCooldown(m)
		}
		if s.Store != nil {
			if err := s.Store.PutSetting(ctx, "fallback_models", strings.Join(chain, ",")); err != nil {
				return "", nil, err
			}
		}
		s.recordAudit(ctx, in, "", "model", "model_fallback_set", strings.Join(chain, ","), "")
		return fmt.Sprintf("已设置备用模型降级链：%s。\n当主模型触发 429 限流或额度耗尽时，将自动切换备用模型完成回复。", strings.Join(chain, " → ")), nil, nil
	}
	if len(fields) == 2 && (strings.EqualFold(fields[0], "page") || strings.EqualFold(fields[0], "p")) {
		page, convErr := strconv.Atoi(fields[1])
		if convErr != nil || page < 1 {
			return "页码格式不合法，请使用 /model 或 /model page 2。", modelButtonsPage(chat.Model, list, 1), nil
		}
		return formatModelsPage(chat.Model, list, page), modelButtonsPage(chat.Model, list, page), nil
	}
	if !engine.ValidModelName(arg) {
		return "模型名称格式不合法。用 /model 查看可用模型。", modelButtonsPage(chat.Model, list, 1), nil
	}
	if err := s.Store.SetModel(ctx, in.Platform, in.ChatID, arg); err != nil {
		return "", nil, err
	}
	s.clearModelCooldown(arg)
	return "已切换到 " + arg + "。下一条消息开始使用。", nil, nil
}

// chat applies write grants from the message, runs the turn, and adds the
// confirmations before the reply and the /reset reminder after it.
// quiet is true when Codex reacted and had nothing to add: reply then holds only the
// confirmations (a grant must always be confirmed), which may be empty.
func (s *Service) chat(ctx context.Context, in platform.Inbound, out platform.Replier, images []engine.Image, uploaded []uploadedFile, memNote string, onTool func(engine.ToolUse)) (reply string, quiet bool, files []actions.File, err error) {
	return s.chatWithExtra(ctx, in, out, images, uploaded, nil, memNote, onTool)
}

func (s *Service) continueCommand(ctx context.Context, in platform.Inbound, out platform.Replier, arg string, onTool func(engine.ToolUse)) (string, []actions.File, [][]platform.Button, error) {
	if s.Store != nil {
		if chat, err := s.Store.Chat(ctx, in.Platform, in.ChatID); err == nil && strings.TrimSpace(chat.SessionID) == "" {
			return "当前没有可继续的会话上下文，请直接发送你的任务指令（或发 `/bg` 查看后台任务）。", nil, nil, nil
		}
	}
	contIn := in
	contIn.Text = "继续"
	if extra := strings.TrimSpace(arg); extra != "" {
		contIn.Text = "继续：" + extra
	}
	text, quiet, files, continuable, err := s.chatWithExtraState(ctx, contIn, out, nil, nil, nil, "", onTool)
	if err == nil {
		files = s.maybeAppendVoiceReply(ctx, contIn, out, text, quiet, false, files)
	}
	var btns [][]platform.Button
	if err == nil && continuable && !in.IsGroup {
		btns = continueTurnButtons()
	}
	return text, files, btns, err
}

func (s *Service) chatWithExtra(ctx context.Context, in platform.Inbound, out platform.Replier, images []engine.Image, uploaded []uploadedFile, extraReadDirs []string, memNote string, onTool func(engine.ToolUse)) (reply string, quiet bool, files []actions.File, err error) {
	reply, quiet, files, _, err = s.chatWithExtraState(ctx, in, out, images, uploaded, extraReadDirs, memNote, onTool)
	return reply, quiet, files, err
}

func (s *Service) chatWithExtraState(ctx context.Context, in platform.Inbound, out platform.Replier, images []engine.Image, uploaded []uploadedFile, extraReadDirs []string, memNote string, onTool func(engine.ToolUse)) (reply string, quiet bool, files []actions.File, continuable bool, err error) {
	var notes []string
	if !in.IsGroup {
		notes = s.applyGrantsForInbound(ctx, in, in.Text)
	}
	if memNote != "" {
		notes = append([]string{memNote}, notes...)
	}
	if in.Skipped {
		notes = append([]string{skippedNote}, notes...)
	}
	res, err := s.chatTurnWithExtra(ctx, in, out, images, uploaded, extraReadDirs, onTool, !in.IsGroup)
	if err != nil {
		return "", false, nil, false, err
	}
	// The single place that decides whether the turn produced anything to show. It runs
	// before notes and the reminder are added around the reply, so they cannot hide an empty answer.
	text := strings.TrimSpace(res.text)
	empty := text == "" || text == noReply
	if empty && res.reacted {
		if !in.IsGroup && res.healedTo != "" {
			notes = append(notes, formatModelHealedNotice(res.healedFrom, res.healedTo))
		}
		if res.fallbackTo != "" {
			notes = append(notes, formatModelFallbackNotice(res.fallbackFrom, res.fallbackTo))
		}
		if res.rebuilt && !in.IsGroup {
			notes = append(notes, rebuiltNotice)
		}
		if mentionsPath(in.Text) && s.needsReset(ctx, in) {
			notes = append(notes, resetReminder)
		}
		return strings.Join(notes, "\n"), true, res.files, res.continuable, nil
	}
	reply = res.text
	if empty {
		if len(res.files) > 0 {
			reply = mediaDeliveredFallback
		} else {
			reply = emptyReplyText
		}
	}
	if res.rebuilt && !in.IsGroup {
		reply = rebuiltNotice + "\n\n" + reply
	}
	if !in.IsGroup && res.healedTo != "" {
		reply = formatModelHealedNotice(res.healedFrom, res.healedTo) + "\n\n" + reply
	}
	if res.fallbackTo != "" {
		reply = reply + "\n\n" + formatModelFallbackNotice(res.fallbackFrom, res.fallbackTo)
	}
	if len(notes) > 0 {
		reply = strings.Join(notes, "\n") + "\n\n" + reply
	}
	if mentionsPath(in.Text) && s.needsReset(ctx, in) {
		reply += "\n\n" + resetReminder
	}
	return reply, false, res.files, res.continuable, nil
}

// needsReset is kept as false now that existing sessions also receive file tools directly.
func (s *Service) needsReset(ctx context.Context, in platform.Inbound) bool {
	return false
}

// rebuiltNotice opens a reply that was answered in a new session because the old one was gone.
const rebuiltNotice = "之前的上下文已经失效，这是新的一段对话。"

// chatResult is the outcome of one chat turn.
type chatResult struct {
	text         string
	sessionID    string
	usedModel    string
	reacted      bool           // Codex put a reaction on the user's message
	files        []actions.File // files Codex asked to send, in call order
	rebuilt      bool           // the answer came from a new session after the old one went missing
	continuable  bool           // the turn paused on max-turns or timeout with its session preserved
	healedFrom   string         // previous unavailable/deprecated model before auto-healing
	healedTo     string         // replacement model persisted by auto-healing
	fallbackFrom string         // primary model that hit 429/quota before temporary fallback
	fallbackTo   string         // backup model used to complete this turn
}

func cleanTranscriptUserPrompt(in platform.Inbound, images []engine.Image, uploaded []uploadedFile) string {
	txt := strings.TrimSpace(in.Text)
	if strings.HasPrefix(txt, "[多 Agent 群聊上下文同步]") {
		if idx := strings.Index(txt, "[最新群聊消息记录]"); idx >= 0 {
			tail := strings.TrimSpace(txt[idx+len("[最新群聊消息记录]"):])
			tail = strings.TrimSuffix(tail, "[记录结束，现在轮到你发言]")
			return strings.TrimSpace(tail)
		}
	}
	if txt == "" && len(images) > 0 {
		txt = imagePrompt("", len(images))
	}
	if len(uploaded) > 0 {
		var names []string
		for _, f := range uploaded {
			names = append(names, f.Name)
		}
		tag := "[上传文件: " + strings.Join(names, ", ") + "]"
		if txt == "" {
			txt = tag
		} else {
			txt = tag + "\n" + txt
		}
	}
	return txt
}

func (s *Service) chatTurn(ctx context.Context, in platform.Inbound, out platform.Replier, images []engine.Image, uploaded []uploadedFile, onTool func(engine.ToolUse)) (chatResult, error) {
	return s.chatTurnWithExtra(ctx, in, out, images, uploaded, nil, onTool, true)
}

func (s *Service) chatTurnWithExtra(ctx context.Context, in platform.Inbound, out platform.Replier, images []engine.Image, uploaded []uploadedFile, extraReadDirs []string, onTool func(engine.ToolUse), enrichPrivate bool) (chatResult, error) {
	chat, err := s.Store.Chat(ctx, in.Platform, in.ChatID)
	if err != nil {
		return chatResult{}, err
	}
	prompt := in.Text
	if len(images) > 0 && enrichPrivate {
		prompt = imagePrompt(prompt, len(images))
	}
	if len(uploaded) > 0 && enrichPrivate {
		prompt = formatUploadedFilesPrompt(prompt, uploaded, true)
	}
	prompt = s.withLinkPrefetch(ctx, in.Text, prompt)
	if enrichPrivate {
		prompt = s.withChatTasksContext(ctx, in, prompt)
		prompt = withReplyQuote(prompt, in.ReplyToText)
		prompt = withTutorGuidance(prompt, s.voiceMode(ctx, in.Platform, in.ChatID))
	}
	prompt = s.withProjectContext(ctx, in.Platform, in.ChatID, prompt)
	if proj, hasProj := s.activeProject(ctx, in.Platform, in.ChatID); hasProj {
		prompt = withProjectGuidance(prompt, proj, true)
	}
	if preset, hasPreset := s.activePreset(ctx, in.Platform, in.ChatID); hasPreset {
		prompt = withPresetGuidance(prompt, preset, true)
	}
	rawTranscriptPrompt := cleanTranscriptUserPrompt(in, images, uploaded)

	primaryModel := chat.Model
	candidates := s.planModelCandidates(ctx, primaryModel)
	initialModel := primaryModel
	if len(candidates) > 0 {
		initialModel = candidates[0]
	}

	// The images and long-term memories stay in base so new, resumed, and rebuilt sessions all receive them.
	base := engine.ReplyOptions{
		Model:     initialModel,
		Prompt:    prompt,
		WebSearch: s.WebSearch,
		ImageGen:  s.canGenerateImages(out),
		OnTool:    onTool,
		Images:    images,
		ReadDirs:  extraReadDirs,
		Memories:  s.chatMemories(ctx, in.Platform, in.ChatID),
	}

	var fallbackUsed string
	if !strings.EqualFold(initialModel, primaryModel) {
		fallbackUsed = initialModel
	}

	healed := false
	var healedFrom, healedTo string
	healOnce := func(failedModel string) (string, bool) {
		if healed {
			return "", false
		}
		healed = true
		nextModel, ok := s.tryHealChatModel(ctx, in.Platform, in.ChatID, failedModel)
		if !ok {
			return "", false
		}
		healedFrom = failedModel
		healedTo = nextModel
		chat.Model = nextModel
		primaryModel = nextModel
		base.Model = nextModel
		fallbackUsed = ""
		return nextModel, true
	}
	attachMeta := func(r chatResult) chatResult {
		if healedTo != "" {
			r.healedFrom = healedFrom
			r.healedTo = healedTo
		} else if fallbackUsed != "" && !strings.EqualFold(fallbackUsed, primaryModel) {
			r.fallbackFrom = primaryModel
			r.fallbackTo = fallbackUsed
		}
		return r
	}

	runNewWithFallbacks := func(startOpts engine.ReplyOptions) (chatResult, error) {
		tried := map[string]bool{strings.ToLower(startOpts.Model): true}
		res, err := s.startSession(ctx, in, out, startOpts)
		if err == nil {
			s.clearModelCooldown(startOpts.Model)
			return res, nil
		}
		if isModelUnavailableError(err) && strings.EqualFold(startOpts.Model, primaryModel) {
			if nextModel, ok := healOnce(startOpts.Model); ok {
				startOpts.Model = nextModel
				tried[strings.ToLower(nextModel)] = true
				res, err = s.startSession(ctx, in, out, startOpts)
				if err == nil {
					return res, nil
				}
			}
		}
		for err != nil && isRateLimitOrQuotaError(err) {
			s.markModelCooldown(startOpts.Model)
			nextCand := ""
			for _, c := range candidates {
				if !tried[strings.ToLower(c)] {
					nextCand = c
					break
				}
			}
			if nextCand == "" {
				break
			}
			tried[strings.ToLower(nextCand)] = true
			startOpts.Model = nextCand
			fallbackUsed = nextCand
			res, err = s.startSession(ctx, in, out, startOpts)
			if err == nil {
				s.clearModelCooldown(nextCand)
				return res, nil
			}
		}
		return res, err
	}

	if chat.SessionID == "" {
		seed, hasSeed := s.peekImportSeed(ctx, in.Platform, in.ChatID)
		startBase := base
		if hasSeed {
			startBase.Prompt = withImportedSeedPrompt(base.Prompt, seed, true)
		}
		res, err := runNewWithFallbacks(startBase)
		if err != nil {
			return chatResult{}, err
		}
		usedModel := res.usedModel
		if usedModel == "" {
			usedModel = primaryModel
		}
		if hasSeed && res.sessionID != "" {
			curChat, _ := s.Store.Chat(ctx, in.Platform, in.ChatID)
			s.finalizeImportSeed(ctx, in, res.sessionID, usedModel, curChat.Sandbox, seed)
		}
		if strings.TrimSpace(res.text) != "" && strings.TrimSpace(res.text) != noReply {
			s.recordChatTurnTranscript(ctx, in.Platform, in.ChatID, res.sessionID, usedModel, rawTranscriptPrompt, res.text)
		}
		return attachMeta(res), nil
	}
	opts := base
	opts.SessionID = chat.SessionID
	opts.ShellTools = s.shellEnabled(ctx)
	// A resumed session keeps the sandbox it was created with; legacy grokbot/codexbot
	// profiles are transparently mapped to agentbot. When bubblewrap is missing on Linux
	// codex refuses any custom sandbox profile, so run unsandboxed instead.
	normalizedSandbox := normalizeSandboxProfile(chat.Sandbox)
	opts.Sandbox = normalizedSandbox
	if ready, profile, rw, _ := s.fileAccessForChat(ctx, in.Platform, in.ChatID); ready {
		if profile == "" {
			opts.Sandbox = ""
		}
		opts.FileTools = true
		opts.WriteDirs = rw
	}
	s.applyTurnProjectAccess(ctx, in.Platform, in.ChatID, extraReadDirs, &opts)
	triedResume := map[string]bool{strings.ToLower(opts.Model): true}
	res, err := s.reply(ctx, in, out, opts)
	if err != nil && opts.Sandbox != "" && sandboxUnavailable(err) {
		opts.Sandbox = ""
		res, err = s.reply(ctx, in, out, opts)
	}
	if err != nil && isModelUnavailableError(err) && strings.EqualFold(opts.Model, primaryModel) {
		if nextModel, ok := healOnce(opts.Model); ok {
			opts.Model = nextModel
			triedResume[strings.ToLower(nextModel)] = true
			res, err = s.reply(ctx, in, out, opts)
			if err != nil && opts.Sandbox != "" && sandboxUnavailable(err) {
				opts.Sandbox = ""
				res, err = s.reply(ctx, in, out, opts)
			}
		}
	}
	for err != nil && isRateLimitOrQuotaError(err) {
		s.markModelCooldown(opts.Model)
		nextCand := ""
		for _, c := range candidates {
			if !triedResume[strings.ToLower(c)] {
				nextCand = c
				break
			}
		}
		if nextCand == "" {
			break
		}
		triedResume[strings.ToLower(nextCand)] = true
		opts.Model = nextCand
		fallbackUsed = nextCand
		res, err = s.reply(ctx, in, out, opts)
		if err != nil && opts.Sandbox != "" && sandboxUnavailable(err) {
			opts.Sandbox = ""
			res, err = s.reply(ctx, in, out, opts)
		}
	}
	if err == nil {
		s.clearModelCooldown(opts.Model)
	}
	if err != nil && sessionMissing(err) {
		rebuildBase := base
		rebuildBase.Model = opts.Model
		rebuiltRes, rebuildErr := runNewWithFallbacks(rebuildBase)
		if rebuildErr != nil {
			return chatResult{}, rebuildErr
		}
		rebuiltRes.rebuilt = true
		usedModel := rebuiltRes.usedModel
		if usedModel == "" {
			usedModel = rebuildBase.Model
		}
		if strings.TrimSpace(rebuiltRes.text) != "" && strings.TrimSpace(rebuiltRes.text) != noReply {
			s.recordChatTurnTranscript(ctx, in.Platform, in.ChatID, rebuiltRes.sessionID, usedModel, rawTranscriptPrompt, rebuiltRes.text)
		}
		return attachMeta(rebuiltRes), nil
	}
	if err != nil {
		if isContinuableStop(err) {
			saveCtx := context.WithoutCancel(ctx)
			if normalizedSandbox != chat.Sandbox {
				_ = s.Store.StartSession(saveCtx, in.Platform, in.ChatID, res.sessionID, normalizedSandbox)
			} else {
				_ = s.Store.SetSession(saveCtx, in.Platform, in.ChatID, res.sessionID)
			}
			s.recordSessionTurn(saveCtx, in, res.sessionID, primaryModel, opts.Sandbox)
			res.text = engine.UserFacingFor(err, s.engineName())
			res.continuable = true
			s.recordChatTurnTranscript(saveCtx, in.Platform, in.ChatID, res.sessionID, opts.Model, rawTranscriptPrompt, res.text)
			return attachMeta(res.chatResult), nil
		}
		return chatResult{}, err
	}
	if normalizedSandbox != chat.Sandbox {
		if err := s.Store.StartSession(ctx, in.Platform, in.ChatID, res.sessionID, normalizedSandbox); err != nil {
			return chatResult{}, err
		}
	} else if err := s.Store.SetSession(ctx, in.Platform, in.ChatID, res.sessionID); err != nil {
		return chatResult{}, err
	}
	s.recordSessionTurn(ctx, in, res.sessionID, primaryModel, opts.Sandbox)
	if strings.TrimSpace(res.text) != "" && strings.TrimSpace(res.text) != noReply {
		s.recordChatTurnTranscript(ctx, in.Platform, in.ChatID, res.sessionID, opts.Model, rawTranscriptPrompt, res.text)
	}
	return attachMeta(res.chatResult), nil
}

// startSession runs the turn in a new Codex session and records the sandbox it was created with.
func (s *Service) startSession(ctx context.Context, in platform.Inbound, out platform.Replier, opts engine.ReplyOptions) (chatResult, error) {
	sessionID, err := newUUID()
	if err != nil {
		return chatResult{}, err
	}
	opts.SessionID = sessionID
	opts.NewSession = true
	extraReads := opts.ReadDirs
	profile := s.newSessionOptionsForChat(ctx, in.Platform, in.ChatID, &opts)
	s.applyTurnProjectAccess(ctx, in.Platform, in.ChatID, extraReads, &opts)
	saveCtx := context.WithoutCancel(ctx)
	origOnSession := opts.OnSession
	opts.OnSession = func(liveID string) {
		liveID = strings.TrimSpace(liveID)
		if liveID != "" && s.Store != nil {
			_ = s.Store.StartSession(saveCtx, in.Platform, in.ChatID, liveID, profile)
			s.recordSessionTurn(saveCtx, in, liveID, opts.Model, profile)
		}
		if origOnSession != nil {
			origOnSession(liveID)
		}
	}
	res, err := s.reply(ctx, in, out, opts)
	if err != nil && opts.Sandbox != "" && sandboxUnavailable(err) {
		opts.Sandbox = ""
		profile = ""
		res, err = s.reply(ctx, in, out, opts)
	}
	if err != nil {
		if isContinuableStop(err) {
			_ = s.Store.StartSession(saveCtx, in.Platform, in.ChatID, res.sessionID, profile)
			s.recordSessionTurn(saveCtx, in, res.sessionID, opts.Model, profile)
			res.text = engine.UserFacingFor(err, s.engineName())
			res.continuable = true
			return res.chatResult, nil
		}
		return chatResult{}, err
	}
	if err := s.Store.StartSession(ctx, in.Platform, in.ChatID, res.sessionID, profile); err != nil {
		return chatResult{}, err
	}
	s.recordSessionTurn(ctx, in, res.sessionID, opts.Model, profile)
	return res.chatResult, nil
}

// replyResult is a chat result together with the session codex answered in.
type replyResult struct {
	chatResult
	sessionID string
}

// reply runs one codex call inside its own turn. The turn opens just before the call, once opts
// says which tools this session gets, and its token ends when the call returns. The reaction
// and queued files are those of this call alone.
func (s *Service) reply(ctx context.Context, in platform.Inbound, out platform.Replier, opts engine.ReplyOptions) (replyResult, error) {
	var unsafeMedia atomic.Bool
	var liveSession atomic.Value
	if strings.TrimSpace(opts.SessionID) != "" {
		liveSession.Store(strings.TrimSpace(opts.SessionID))
	}
	getAuditSid := func() string {
		if v, _ := liveSession.Load().(string); strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return strings.TrimSpace(opts.SessionID)
	}
	turn, env, end := s.beginInteractiveTurn(ctx, in, out, opts.FileTools || opts.ShellTools, opts.ShellTools, !opts.ScheduledTask, getAuditSid)
	defer end()
	opts.OnTool = s.wrapAuditToolMonitor(ctx, in, getAuditSid, wrapToolSafetyMonitor(opts.OnTool, opts.ImageGen, &unsafeMedia))
	prevOnSession := opts.OnSession
	opts.OnSession = func(sid string) {
		if trimmed := strings.TrimSpace(sid); trimmed != "" {
			liveSession.Store(trimmed)
		}
		if prevOnSession != nil {
			prevOnSession(sid)
		}
	}
	result, err := s.Engine.Reply(ctx, withTurn(opts, turn, env))
	sessionID := strings.TrimSpace(result.SessionID)
	if sessionID == "" {
		var re *engine.RunError
		if errors.As(err, &re) && strings.TrimSpace(re.SessionID) != "" {
			sessionID = strings.TrimSpace(re.SessionID)
		}
	}
	if sessionID == "" {
		if live, _ := liveSession.Load().(string); strings.TrimSpace(live) != "" {
			sessionID = strings.TrimSpace(live)
		}
	}
	if sessionID == "" {
		sessionID = opts.SessionID
	}
	if result.Usage != nil && s.Store != nil {
		_ = s.Store.SetLastUsage(ctx, in.Platform, in.ChatID, &store.UsageReport{
			At:     s.now(),
			Status: "completed",
			Tokens: result.Usage,
		})
	}
	text := result.Text
	if len(result.GeneratedImages) > 0 {
		text = cleanLocalImageRefs(text)
	}
	res := replyResult{
		chatResult: chatResult{
			text:      text,
			sessionID: sessionID,
			usedModel: opts.Model,
		},
		sessionID: sessionID,
	}
	if turn != nil {
		res.reacted = turn.Reacted()
		res.files = turn.Files()
	}
	if unsafeMedia.Load() {
		res.files = nil
		res.text = media.ErrUnsafeMedia.Error()
	} else if len(result.GeneratedImages) > 0 {
		res.files = s.appendGeneratedImages(res.files, result.GeneratedImages, out)
	}
	if err != nil {
		return res, err
	}
	return res, nil
}

func (s *Service) send(ctx context.Context, out platform.Replier, chatID, text string) {
	if err := out.Send(ctx, chatID, text); err != nil {
		slog.Error("send failed", "chat", chatID, "err", safeErr(err))
	}
}

func (s *Service) sendWithButtons(ctx context.Context, br platform.ButtonReplier, fallback platform.Replier, chatID, text string, rows [][]platform.Button) {
	if err := br.SendWithButtons(ctx, chatID, text, rows); err != nil {
		slog.Warn("send with buttons failed, falling back to plain send", "chat", chatID, "err", safeErr(err))
		s.send(ctx, fallback, chatID, text)
	}
}

// safeErr renders an error for logs without any request URL. Platform HTTP clients return
// *url.Error whose text embeds the request URL, and a Telegram URL contains the bot token.
func safeErr(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Op + ": " + urlErr.Err.Error()
	}
	return err.Error()
}

func parseCommand(text string) (cmd, arg string, ok bool) {
	if !strings.HasPrefix(text, "/") {
		return "", "", false
	}
	fields := strings.SplitN(text, " ", 2)
	name := fields[0]
	if i := strings.IndexByte(name, '@'); i >= 0 {
		name = name[:i]
	}
	name = strings.ToLower(name)
	if name == "/" {
		return "", "", false
	}
	if len(fields) == 2 {
		arg = strings.TrimSpace(fields[1])
	}
	return name, arg, true
}

func isStopInbound(in platform.Inbound, busy bool) bool {
	if len(in.Images) > 0 || len(in.Files) > 0 || len(in.Voices) > 0 {
		return false
	}
	if cmd, arg, ok := parseCommand(in.Text); ok && arg == "" && (cmd == "/stop" || cmd == "/cancel") {
		return true
	}
	if !busy {
		return false
	}
	trimmed := strings.TrimRight(strings.TrimSpace(in.Text), "。！!？?")
	switch trimmed {
	case "停止", "停一下", "停止当前任务", "取消当前任务", "停止执行", "终止任务":
		return true
	}
	return false
}

func stopReplyText(running bool, queued int) string {
	switch {
	case running && queued > 0:
		return fmt.Sprintf("已停止当前任务，并取消了 %d 条排队中的消息。", queued)
	case running:
		return "已停止当前任务。"
	case queued > 0:
		return fmt.Sprintf("已取消 %d 条排队中的消息。", queued)
	default:
		return "当前没有正在执行的任务。"
	}
}

func helpText(version string) string {
	text := `直接发文字、语音条、图片、文件或网页链接，我会接着当前平台的上下文回复；支持双向语音对讲与随身口语外教（发语音默认「文字+语音」双回），支持多 Agent 群组圆桌互聊，支持 AI 生图与联网配图；引用任意消息回复时会自动带上被引用内容，消息中的 GitHub / X / 网页链接会自动安全抓取摘要。

/status
    查看运行状态、权限开关与 MCP 列表概览（附快捷按钮）
/voice [auto|on|tutor|off]
    切换双向语音对讲与随身口语外教模式（或用 /tutor 快捷开关口语纠错外教）
/group
    在 TG 群组或 Discord 频道中开启/管理多 Agent 互聊与轮数上限（配合 /discuss 发起圆桌讨论）
/stop
    立即中断当前正在执行的对话或群组讨论
/continue [补充说明]
    继续执行上一轮因耗时或工具轮数上限暂停的会话
/bg [任务指令 | list | stop <编号> | continue <编号> | resume]
    后台异步运行长耗时 Agent 任务（不阻塞当前聊天，跑完自动推送，支持引用回复继续交互）
/new [备注]
    归档当前会话并开启新话题（长期记忆继续保留）
/sessions
    查看多平台（TG / Discord / Slack / 飞书 / 钉钉）历史会话（支持一键按钮或 /sessions 编号 跨平台接力）
/mcp
    查看、诊断或增删改 MCP 服务（/mcp doctor、/mcp add、/mcp del）
/model [模型名 | all <模型名> | fallback <模型1,模型2|clear>]
    查看或切换当前聊天/话题模型；/model all 一键切换全部会话；/model fallback 设置 429 限流备用模型链
/usage
    查看订阅剩余额度与最近一轮 Token 消耗
/quota
    查看订阅剩余额度窗口
/dir
    查看或管理助手可以读写的目录
/project [add <别名> [ro|rw] <路径> | use <别名> [--keep] | off | del <别名>]
    预先登记常用项目工作区并按会话/话题一键切换读写目录与主工作目录
/preset [use <名称> | add <名称> [标题 ::] <提示词> | off | del <名称>]
    切换代码评审官、架构师、极简汇报、双语精译或自定义角色预设（支持多 Bot 群聊按角色分工）
/shell
    查看或开关服务器命令执行权限（/shell on、/shell off）
/export [会话编号]
    将当前或指定历史会话导出为脱敏 Markdown 文件（附引擎锁定标识）
/import
    附带本引擎导出的 .md 文件恢复会话上下文（严格限制同引擎导入，绝不越权开启权限）
/audit [today | 条数 | shell|write|perm|project | export]
    查看或导出 Bot 执行过的写文件、Shell 命令与权限变更审计记录
/memory
    查看或管理长期记忆（多平台自动同步，执行 /reset 后仍会保留）
/task 一句话
    创建或管理定时任务（默认全平台推送，可说「只推TG」「只推飞书」「只推钉钉」「只推Slack」「只推Discord」或加 -p tg|dc|slack|feishu|dingtalk 单平台推送）
/task list
    查看定时任务（附一键试跑/暂停/恢复/删除按钮）
/task platform 编号 <tg|dc|slack|feishu|dingtalk|all>
    设置定时任务仅推送单平台或恢复全平台推送
/task dest [编号 <话题名|here|dm> | bind <话题名> | list]
    按任务单独指定推送群/话题位置（如「技术」「Amazon」话题），或在当前话题登记目的地名称
/task run 编号
    立即试跑一次定时任务（不影响正常排期）
/task pause 编号 / /task resume 编号
    暂停或恢复指定定时任务
/task del 编号
    删除定时任务
/upgrade
    检查并确认升级 agent-bot 与底层 CLI（同时支持 /upgrade run、/upgrade auto on|off）
/reset
    清空这个聊天的上下文（长期记忆会保留）
/help
    显示这条说明`
	if version != "" && version != "dev" {
		text += "\n\n版本：" + version
	}
	return text
}

func (s *Service) engineName() string {
	if ne, ok := s.Engine.(engine.NamedEngine); ok {
		return ne.EngineName()
	}
	return ""
}

func (s *Service) cliDisplayName() string {
	if ne, ok := s.Engine.(engine.NamedEngine); ok && strings.TrimSpace(ne.DisplayName()) != "" {
		name := strings.TrimSpace(ne.DisplayName())
		if !strings.HasSuffix(strings.ToUpper(name), "CLI") {
			return name + " CLI"
		}
		return name
	}
	return "CLI 引擎"
}

func (s *Service) setPendingRestart(exePath string) {
	s.mu.Lock()
	s.pendingRestartExe = exePath
	s.mu.Unlock()
}

func (s *Service) triggerPendingRestart() {
	s.mu.Lock()
	exe := s.pendingRestartExe
	s.pendingRestartExe = ""
	s.mu.Unlock()
	if exe != "" && s.RequestRestart != nil {
		s.RequestRestart(exe)
	}
}

func formatModels(current string, list engine.ModelList) string {
	return formatModelsPage(current, list, 1)
}

func formatModelsPage(current string, list engine.ModelList, page int) string {
	var b strings.Builder
	inList := false
	for _, name := range list.Names {
		if name == current {
			inList = true
			break
		}
	}
	start, end, curPage, totalPages := modelPageBounds(len(list.Names), page)
	if totalPages > 1 {
		fmt.Fprintf(&b, "当前模型：%s\n\n可用模型（第 %d/%d 页，共 %d 个，可点按钮翻页或直接发 /model <名称>）：\n",
			current, curPage, totalPages, len(list.Names))
	} else {
		fmt.Fprintf(&b, "当前模型：%s\n\n可用模型：\n", current)
	}
	for _, name := range list.Names[start:end] {
		if name == current {
			fmt.Fprintf(&b, "- %s（当前）\n", name)
			continue
		}
		fmt.Fprintf(&b, "- %s\n", name)
	}
	if !inList && current != "" {
		fmt.Fprintf(&b, "- %s（当前，不在本次列表里）\n", current)
	}
	return strings.TrimSpace(b.String())
}

func sessionMissing(err error) bool {
	if err == nil || isModelUnavailableError(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return (strings.Contains(msg, "session") || strings.Contains(msg, "conversation") || strings.Contains(msg, "thread")) &&
		(strings.Contains(msg, "not found") ||
			strings.Contains(msg, "does not exist") ||
			strings.Contains(msg, "no such") ||
			strings.Contains(msg, "couldn't start") ||
			strings.Contains(msg, "could not"))
}

func sandboxUnavailable(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "could not enforce its deny list") || strings.Contains(msg, "bwrap exec failed")
}

func (s *Service) withChatTasksContext(ctx context.Context, in platform.Inbound, prompt string) string {
	if !strings.Contains(in.Text, "任务") {
		return prompt
	}
	tasks, err := s.Store.AllTasks(ctx)
	if err != nil || len(tasks) == 0 {
		return prompt
	}
	var b strings.Builder
	b.WriteString("[当前聊天的定时任务列表]\n")
	for _, t := range tasks {
		status := fmt.Sprintf("下次 %s", t.NextRun.In(s.location()).Format("01-02 15:04"))
		if t.Paused {
			status = "已暂停"
		}
		pushScope := "全平台"
		if t.TargetPlatform != "" {
			pushScope = "仅 " + fullPlatformName(t.TargetPlatform)
		}
		fmt.Fprintf(&b, "#%d %s（指令：%s；推送：%s；状态：%s）\n", t.ID, t.Summary, t.Prompt, pushScope, status)
	}
	b.WriteString("[列表结束]\n\n")
	b.WriteString(prompt)
	return b.String()
}

func withReplyQuote(prompt, quote string) string {
	quote = strings.TrimSpace(quote)
	if quote == "" {
		return prompt
	}
	return fmt.Sprintf("[用户正在引用以下消息进行回复]\n%s\n[引用结束]\n\n%s", quote, prompt)
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
