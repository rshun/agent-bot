// Package engine defines the unified headless AI CLI interface, shared turn
// types, and polymorphic MCP / self-upgrade contracts implemented by each
// backend driver (such as Grok CLI and Codex CLI).
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/rshun/agent-bot/internal/store"
)

// ReservedMCPName is the internal per-turn MCP server name managed by agent-bot.
const ReservedMCPName = "agentbot"

// IsReservedMCPName reports whether name refers to an internal bot-managed MCP channel.
func IsReservedMCPName(name string) bool {
	n := strings.TrimSpace(name)
	return strings.EqualFold(n, ReservedMCPName) ||
		strings.EqualFold(n, "grokbot") ||
		strings.EqualFold(n, "codexbot")
}

// IsBotActionTool reports whether toolName belongs to the internal bot-managed chat action MCP
// channel (such as react, send_file, pronounce, send_web_image, or propose_actions).
func IsBotActionTool(toolName string) bool {
	lower := strings.ToLower(strings.TrimSpace(toolName))
	for _, prefix := range []string{
		"agentbot__", "mcp__agentbot__", "agentbot_", "mcp_agentbot_",
		"codexbot__", "mcp__codexbot__", "codexbot_", "mcp_codexbot_",
		"grokbot__", "mcp__grokbot__", "grokbot_", "mcp_grokbot_",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// IsBotActionToolCall reports whether tu invokes an internal bot-managed chat action tool,
// handling both direct tool names and wrapper calls (use_tool / call_mcp_tool).
func IsBotActionToolCall(tu ToolUse) bool {
	if IsBotActionTool(tu.Name) {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(tu.Name))
	if (lower == "use_tool" || lower == "call_mcp_tool") && len(tu.Input) > 0 {
		var wrapper struct {
			ToolName   string `json:"tool_name"`
			ServerName string `json:"ServerName"`
		}
		if json.Unmarshal(tu.Input, &wrapper) == nil {
			if IsBotActionTool(wrapper.ToolName) || IsReservedMCPName(wrapper.ServerName) {
				return true
			}
		}
	}
	return false
}

// Engine is the core AI subscription CLI surface used by the chat service.
type Engine interface {
	Reply(ctx context.Context, opts ReplyOptions) (HeadlessResult, error)
	Models(ctx context.Context) (ModelList, error)
	Allowance(ctx context.Context) (Allowance, error)
}

// NamedEngine is optionally implemented by Engine drivers to identify themselves.
type NamedEngine interface {
	EngineName() string
	DisplayName() string
}

// DefaultModelConfigurer is optionally implemented by Engine drivers whose default
// fallback model can be updated after startup CLI discovery.
type DefaultModelConfigurer interface {
	DefaultModelName() string
	SetDefaultModel(model string)
}

// MCPEngine is an optional extension implemented by CLI drivers that support
// MCP server management and version inspection.
type MCPEngine interface {
	Version(ctx context.Context) (string, error)
	ResetLeader(ctx context.Context)
	MCPList(ctx context.Context) (string, error)
	MCPDoctor(ctx context.Context, name string) (string, error)
	MCPAdd(ctx context.Context, rawArgs []string) (string, error)
	MCPRemove(ctx context.Context, name string) (string, error)
	MCPEnable(ctx context.Context, name string, enable bool) (string, error)
}

// CLIStatus describes the current version, remote update availability, and
// write permission state of the underlying AI CLI binary/package.
type CLIStatus struct {
	Current         string
	Latest          string
	UpdateAvailable bool
	// DirectUpdateReady is true when the CLI has a built-in self-updater (e.g. `grok update`)
	// whose remote latest version cannot be queried without running the update itself.
	DirectUpdateReady bool
	Path              string
	Writable          bool
	WriteHint         string
	Error             string
}

// CLIUpgradeResult describes the outcome of upgrading the underlying AI CLI.
type CLIUpgradeResult struct {
	Changed    bool
	OldVersion string
	NewVersion string
	TargetPath string
	Output     string
}

// CLIUpgrader is an optional extension implemented by Engine drivers that support
// privilege-free in-chat and scheduled CLI updates.
type CLIUpgrader interface {
	CheckCLIUpgrade(ctx context.Context) CLIStatus
	UpgradeCLI(ctx context.Context) (CLIUpgradeResult, error)
}

// Image represents an inbound user picture passed to multimodal turns.
type Image struct {
	MIME string
	Data []byte
}

// ToolUse represents one tool call streamed by the CLI during a turn.
type ToolUse struct {
	Name  string
	Input json.RawMessage
}

// ReplyOptions controls a single headless chat or structured-output turn.
type ReplyOptions struct {
	SessionID     string
	NewSession    bool
	// Ephemeral skips writing persistent CLI session files (such as Codex --ephemeral) for one-shot turns.
	Ephemeral     bool
	Model         string
	Prompt        string
	WebSearch     bool
	Sandbox       string
	FileTools     bool
	ReadDirs      []string
	WriteDirs     []string
	ShellTools    bool
	JSONSchema    string
	OnTool        func(ToolUse)
	Env           []string
	Actions       bool
	React         bool
	SendFile      bool
	Pronounce     bool
	ImageGen      bool
	SendWebImage  bool
	Images        []Image
	Memories      []string
	ScheduledTask   bool
	MaxTurns        int
	OnSession       func(string)
	OnIdleSuspender func(suspend func() func())
}

// HeadlessResult is the normalized output from one CLI turn.
type HeadlessResult struct {
	Text            string
	SessionID       string
	StopReason      string
	Structured      json.RawMessage
	GeneratedImages []string
	Usage           *store.UsageTokens
}

// ModelList holds the discovered model catalog.
type ModelList struct {
	Default   string
	Current   string
	Names     []string
	Available []string
}

// PickDefaultModel selects the preferred model from a discovered ModelList
// in priority order: Default -> Current -> Names[0] -> Available[0].
func PickDefaultModel(list ModelList) string {
	return PickReplacementModel(list, "")
}

// PickReplacementModel selects the preferred valid model from list that differs
// from excludeModel (case-insensitive), following Default -> Current -> Names -> Available.
func PickReplacementModel(list ModelList, excludeModel string) string {
	exclude := strings.TrimSpace(excludeModel)
	tryPick := func(raw string) string {
		m := strings.TrimSpace(raw)
		if m == "" || !ValidModelName(m) {
			return ""
		}
		if exclude != "" && strings.EqualFold(m, exclude) {
			return ""
		}
		return m
	}
	if m := tryPick(list.Default); m != "" {
		return m
	}
	if m := tryPick(list.Current); m != "" {
		return m
	}
	for _, item := range list.Names {
		if m := tryPick(item); m != "" {
			return m
		}
	}
	for _, item := range list.Available {
		if m := tryPick(item); m != "" {
			return m
		}
	}
	return ""
}

// MergeConfiguredModels combines live CLI-discovered models with optional user-configured
// candidate models and static fallbacks. When res contains live CLI models (len(res.Names) > 0),
// static defaultModel never overrides the CLI's Default/Current/Names[0] and is not injected
// into the available catalog.
func MergeConfiguredModels(res ModelList, configured []string, defaultModel string, fallbackModels []string, valid func(string) bool) ModelList {
	if valid == nil {
		valid = ValidModelName
	}
	hasLive := false
	seen := make(map[string]bool, len(res.Names)+len(configured)+len(fallbackModels)+1)
	var avail []string
	add := func(m string) bool {
		m = strings.TrimSpace(m)
		if m != "" && valid(m) && !seen[m] {
			seen[m] = true
			avail = append(avail, m)
			return true
		}
		return false
	}
	for _, m := range res.Names {
		if add(m) {
			hasLive = true
		}
	}
	for _, m := range configured {
		add(m)
	}
	if !hasLive {
		if len(avail) == 0 {
			add(defaultModel)
			for _, m := range fallbackModels {
				add(m)
			}
		} else if defaultModel != "" {
			add(defaultModel)
		}
		cur := strings.TrimSpace(defaultModel)
		if !valid(cur) {
			cur = ""
		}
		if cur == "" && len(avail) > 0 {
			cur = avail[0]
		}
		return ModelList{Default: cur, Current: cur, Names: avail, Available: avail}
	}

	def := strings.TrimSpace(res.Default)
	if !valid(def) {
		def = ""
	}
	cur := strings.TrimSpace(res.Current)
	if !valid(cur) {
		cur = ""
	}
	if def == "" {
		if cur != "" {
			def = cur
		} else if len(avail) > 0 {
			def = avail[0]
		}
	}
	if cur == "" {
		cur = def
	}
	return ModelList{Default: def, Current: cur, Names: avail, Available: avail}
}

// ProductUsage is one product row inside a Grok billing payload.
type ProductUsage struct {
	Name         string
	UsagePercent float64
}

// QuotaWindow holds one rate-limit window (e.g., primary 5h or secondary 7d).
type QuotaWindow struct {
	UsedPercent        int
	RemainingPercent   int
	WindowDurationMins int
	ResetsAt           time.Time
}

// QuotaBucket holds the rate-limit windows for a specific limit ID.
type QuotaBucket struct {
	LimitID   string
	LimitName string
	PlanType  string
	Primary   *QuotaWindow
	Secondary *QuotaWindow
}

// Allowance holds account subscription quota / rate-limit state across engines.
type Allowance struct {
	Tier           string
	PlanType       string
	AccountEmail   string
	Note           string
	UsedPercent    float64
	HasUsedPercent bool
	PeriodKind     string
	PeriodStart    time.Time
	PeriodEnd      time.Time
	Products       []ProductUsage
	Buckets        []QuotaBucket
	Truncated      bool
	QueriedAt      time.Time
}

// RunError represents an error reported by the underlying AI CLI.
type RunError struct {
	Message      string
	SessionID    string
	PartialText  string
	TimedOut     bool
	IdleTimedOut bool
}

func (e *RunError) Error() string {
	return e.Message
}

// ValidModelName reports whether a user-supplied model ID is safe to pass as a CLI argument.
// It supports both bare model slugs (e.g. "gpt-5.4") and provider-prefixed identifiers
// used by multi-provider CLIs such as OpenCode (e.g. "deepseek/deepseek-chat",
// "anthropic/claude-sonnet-4-5#high", "ollama/qwen3:32b"), while blocking flag injection
// and path traversal sequences.
func ValidModelName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	if strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.HasPrefix(name, ".") || strings.HasSuffix(name, "/") {
		return false
	}
	if strings.Contains(name, "..") || strings.Contains(name, "//") {
		return false
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) ||
			r == '-' || r == '.' || r == '_' || r == '+' || r == ':' ||
			r == '/' || r == '@' || r == '#' || r == '~' {
			continue
		}
		return false
	}
	return true
}

// IsMaxTurns reports whether err indicates the CLI hit its max-turns cap.
func IsMaxTurns(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "maximum number of turns") ||
		strings.Contains(lower, "maximum turns") ||
		strings.Contains(lower, "max turns") ||
		strings.Contains(lower, "max_turns") ||
		strings.Contains(lower, "error_max_turns")
}

// IsTimeout reports whether err indicates an execution or idle timeout (excluding explicit user cancellation).
func IsTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var re *RunError
	if errors.As(err, &re) && (re.TimedOut || re.IdleTimedOut) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "deadline exceeded")
}

// IsIdleTimeout reports whether err specifically came from the CLI idle/inactivity watchdog.
func IsIdleTimeout(err error) bool {
	if err == nil {
		return false
	}
	var re *RunError
	return errors.As(err, &re) && re.IdleTimedOut
}
