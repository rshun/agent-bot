package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/platform"
)

const (
	progressStartText = "处理中…"
	// defaultProgressInterval keeps edits well under the platforms' rate limits.
	defaultProgressInterval = 3 * time.Second
	// progressCloseTimeout bounds the final edit or delete, which must outlive a cancelled turn.
	progressCloseTimeout = 10 * time.Second
)

// progressText turns a tool call into a generic high-level status label without exposing
// concrete commands, search queries, file paths, URLs, or internal tool/MCP names.
func progressText(t engine.ToolUse) string {
	switch t.Name {
	case "web_search", "search_web", "websearch":
		return "正在搜索"
	case "web_fetch", "read_url_content", "webfetch":
		return "正在打开网页"
	case "image_gen", "generate_image":
		return "正在生成图片"
	case "image_edit":
		return "正在修改图片"
	case "read_file", "list_dir", "grep", "Read", "Glob", "Grep", "view_file", "find_by_name", "grep_search", "read", "glob":
		return "正在读取"
	case "write", "search_replace", "Write", "Edit", "write_to_file", "replace_file_content", "multi_replace_file_content", "write_file", "edit_file", "edit", "patch":
		return "正在写入"
	case "run_terminal_cmd", "run_terminal_command", "Bash", "run_command", "bash", "shell":
		return "正在执行命令"
	case "mcp__agentbot__pronounce", "agentbot__pronounce", "mcp__codexbot__pronounce", "codexbot__pronounce", "grokbot__pronounce":
		return "正在合成标准读音"
	case "mcp__agentbot__send_web_image", "agentbot__send_web_image", "mcp__codexbot__send_web_image", "codexbot__send_web_image", "grokbot__send_web_image":
		return "正在下载并校验图片"
	case "use_tool":
		if special := mcpProgressText(t.Input); special != "" {
			return special
		}
		return "正在调用工具"
	case "search_tool":
		return "正在查找工具"
	default:
		return "正在处理"
	}
}

func mcpProgressText(input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	var call struct {
		ToolName string `json:"tool_name"`
	}
	if json.Unmarshal(input, &call) != nil {
		return ""
	}
	switch call.ToolName {
	case "agentbot__pronounce", "codexbot__pronounce", "grokbot__pronounce":
		return "正在合成标准读音"
	case "agentbot__send_web_image", "codexbot__send_web_image", "grokbot__send_web_image":
		return "正在下载并校验图片"
	}
	return ""
}

// progressView drives one editable progress message, rate-limits its edits,
// and optionally opens lazily after AutoProgressDelay or refreshes elapsed heartbeats.
type progressView struct {
	progress  platform.Progress
	in        platform.Inbound
	handle    platform.ProgressHandle
	platform  string
	interval  time.Duration
	startedAt time.Time

	stopOnce sync.Once
	stopCh   chan struct{}

	mu       sync.Mutex
	closed   bool
	baseText string
	lastText string
	lastEdit time.Time
}

// startProgress opens (or schedules a delayed opening of) a progress message for a normal chat message.
func (s *Service) startProgress(ctx context.Context, it item) *progressView {
	if it.task != nil {
		return nil
	}
	if _, _, command := parseInboundCommand(it.in); command {
		return nil
	}
	progress, ok := it.out.(platform.Progress)
	if !ok {
		return nil
	}
	// Discord's typing indicator lasts only a few seconds, so refresh it when the turn starts.
	if it.in.Platform == platform.Discord {
		if receipt, ok := it.out.(platform.Receipt); ok {
			if err := receipt.MarkReceived(ctx, it.in); err != nil {
				slog.Warn("message receipt failed", "platform", it.in.Platform)
			}
		}
	}
	interval := s.ProgressInterval
	if interval <= 0 {
		interval = defaultProgressInterval
	}
	eager := s.ShowProgress || s.ProgressInterval > 0
	if pp, ok := it.out.(platform.ProgressPolicy); ok {
		pEager, pInterval := pp.ProgressPolicy()
		eager = pEager
		interval = pInterval
	} else if s.PlatformProgressIntervals != nil {
		if pInterval, ok := s.PlatformProgressIntervals[it.in.Platform]; ok {
			interval = pInterval
			if pInterval == 0 {
				eager = true
			}
		}
	}
	if !eager && s.AutoProgressDelay <= 0 {
		return nil
	}

	v := &progressView{
		progress:  progress,
		in:        it.in,
		platform:  it.in.Platform,
		interval:  interval,
		startedAt: time.Now(),
		stopCh:    make(chan struct{}),
		baseText:  progressStartText,
	}
	if eager {
		handle, err := progress.StartProgress(ctx, it.in, progressStartText)
		if err != nil {
			slog.Warn("progress start failed", "platform", it.in.Platform)
			return nil
		}
		v.handle = handle
		v.lastText = progressStartText
	}
	if (!eager && s.AutoProgressDelay > 0) || s.ProgressHeartbeat > 0 {
		go v.runBackgroundLoop(ctx, s.AutoProgressDelay, s.ProgressHeartbeat)
	}
	return v
}

func formatElapsedCompact(d time.Duration) string {
	secs := int(d.Round(time.Second) / time.Second)
	if secs < 1 {
		secs = 1
	}
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	mins := secs / 60
	rem := secs % 60
	if rem == 0 {
		return fmt.Sprintf("%dm", mins)
	}
	return fmt.Sprintf("%dm%ds", mins, rem)
}

func (v *progressView) runBackgroundLoop(ctx context.Context, autoDelay, heartbeat time.Duration) {
	if autoDelay > 0 {
		timer := time.NewTimer(autoDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-v.stopCh:
			timer.Stop()
			return
		case <-timer.C:
			v.mu.Lock()
			if !v.closed && v.handle == nil && v.progress != nil {
				base := v.baseText
				if base == "" {
					base = progressStartText
				}
				initial := fmt.Sprintf("⏳ %s（已运行 %s，发 /stop 可中止）", base, formatElapsedCompact(time.Since(v.startedAt)))
				if h, err := v.progress.StartProgress(ctx, v.in, initial); err == nil {
					v.handle = h
					v.lastText = initial
					v.lastEdit = time.Now()
				}
			}
			v.mu.Unlock()
		}
	}
	if heartbeat <= 0 {
		return
	}
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-v.stopCh:
			return
		case <-ticker.C:
			v.mu.Lock()
			if v.closed || v.handle == nil {
				v.mu.Unlock()
				continue
			}
			base := v.baseText
			if base == "" {
				base = progressStartText
			}
			text := fmt.Sprintf("⏳ %s（已运行 %s，发 /stop 可中止）", base, formatElapsedCompact(time.Since(v.startedAt)))
			if text != v.lastText {
				v.lastEdit = time.Now()
				if err := v.handle.Update(ctx, text); err == nil {
					v.lastText = text
				}
			}
			v.mu.Unlock()
		}
	}
}

func (v *progressView) stopLoop() {
	if v == nil || v.stopCh == nil {
		return
	}
	v.stopOnce.Do(func() {
		close(v.stopCh)
	})
}

// CloseAndStarted stops any background delay/heartbeat loop and reports whether
// an editable progress message was actually opened on the platform.
func (v *progressView) CloseAndStarted() bool {
	if v == nil {
		return false
	}
	v.stopLoop()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
	return v.handle != nil
}

// Show edits the progress message unless the text is unchanged or the last edit was too recent.
func (v *progressView) Show(ctx context.Context, text string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.baseText = text
	if v.closed || v.handle == nil {
		return
	}
	if text == v.lastText {
		return
	}
	if v.interval > 0 && !v.lastEdit.IsZero() && time.Since(v.lastEdit) < v.interval {
		return
	}
	v.lastEdit = time.Now()
	if err := v.handle.Update(ctx, text); err != nil {
		slog.Warn("progress update failed", "platform", v.platform)
		return
	}
	v.lastText = text
}

// Finish replaces the progress message with the final text.
func (v *progressView) Finish(ctx context.Context, text string) error {
	v.stopLoop()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
	if v.handle == nil {
		return nil
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	err := v.handle.Finish(ctx, text)
	if err != nil {
		slog.Warn("progress finish failed", "platform", v.platform)
	}
	return err
}

func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), progressCloseTimeout)
}

// Delete removes the progress message.
func (v *progressView) Delete(ctx context.Context) error {
	v.stopLoop()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
	if v.handle == nil {
		return nil
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	err := v.handle.Delete(ctx)
	if err != nil {
		slog.Warn("progress delete failed", "platform", v.platform)
	}
	return err
}

// onTool returns the OnTool callback for a turn, or nil when there is no progress message.
func (v *progressView) onTool(ctx context.Context) func(engine.ToolUse) {
	if v == nil {
		return nil
	}
	return func(t engine.ToolUse) { v.Show(ctx, progressText(t)) }
}
