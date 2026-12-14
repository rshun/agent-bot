package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// UsageTokens holds token counts from one Codex CLI turn.completed event.
type UsageTokens struct {
	InputTokens           *int64 `json:"input_tokens,omitempty"`
	CachedInputTokens     *int64 `json:"cached_input_tokens,omitempty"`
	OutputTokens          *int64 `json:"output_tokens,omitempty"`
	ReasoningOutputTokens *int64 `json:"reasoning_output_tokens,omitempty"`
}

// UsageReport records the last turn's CLI token report for a chat session.
type UsageReport struct {
	At     time.Time    `json:"at"`
	Status string       `json:"status"` // "completed" or "failed"
	Tokens *UsageTokens `json:"tokens,omitempty"`
}

// UsageWindowSummary aggregates recorded CLI token usage across a rolling or calendar window.
type UsageWindowSummary struct {
	Turns                 int64
	InputTokens           int64
	CachedInputTokens     int64
	OutputTokens          int64
	ReasoningOutputTokens int64
}

// UsageLedgerSummary holds Today, Last 7 Days, and Last 30 Days local token statistics.
type UsageLedgerSummary struct {
	Today      UsageWindowSummary
	Last7Days  UsageWindowSummary
	Last30Days UsageWindowSummary
}

// Chat is the Codex session and model for one platform conversation.
type Chat struct {
	SessionID string
	Model     string
	// Sandbox is the sandbox profile the session was created with; empty for unsandboxed sessions.
	Sandbox   string
	LastUsage *UsageReport
	// IsGroup marks a group or guild channel conversation so private recipient lookups ignore it.
	IsGroup bool
}

// Dir is a directory Codex may read ("ro") or read and write ("rw").
type Dir struct {
	Path string
	Mode string
}

// ChatContext binds a chat (e.g. desktop requirement) to a project workspace and shared background.
type ChatContext struct {
	Platform    string    `json:"platform"`
	ChatID      string    `json:"chat_id"`
	ProjectID   string    `json:"project_id"`
	ProjectName string    `json:"project_name"`
	WorkDir     string    `json:"work_dir"`
	Background  string    `json:"background"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// DesktopEvent is one monotonically ordered event persisted for desktop catch-up/replay.
type DesktopEvent struct {
	SeqID     int64           `json:"seq_id"`
	ChatID    string          `json:"chat_id,omitempty"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
}

const (
	// TaskModeRemind delivers static reminder text without calling an AI model.
	TaskModeRemind = ""
	// TaskModeAI performs an opt-in minimal single-turn AI model call when triggered.
	TaskModeAI = "ai"
)

// NormalizeTaskMode canonicalizes a scheduled task execution mode ("ai" or "").
func NormalizeTaskMode(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), TaskModeAI) {
		return TaskModeAI
	}
	return TaskModeRemind
}

// Task is a scheduled prompt for one chat.
type Task struct {
	ID       int64
	Platform string
	ChatID   string
	UserID   string
	Spec     string
	Prompt   string
	Summary  string
	NextRun  time.Time
	Paused   bool
	// Script is the absolute path of a local script run instead of a static reminder or AI task.
	Script string
	// Mode selects the scheduled execution mode ("" for static reminder, "ai" for opt-in minimal AI call).
	Mode string
	// TargetPlatform restricts delivery to one platform ("telegram", "discord", "slack", "feishu", "dingtalk");
	// empty means all configured platforms (when TargetChatID is also empty).
	TargetPlatform string
	// TargetChatID optionally pins delivery to a specific authorized group/channel or chat ID
	// instead of private DMs. Empty means default private-DM delivery.
	TargetChatID string
	// TargetThreadID optionally pins delivery to a specific forum topic or thread inside TargetChatID.
	TargetThreadID string
	// TargetLabel stores a human-readable destination name (such as "技术" or "Amazon") for /task list.
	TargetLabel string
	// TargetGoals stores multi-select delivery goals (DM channels and/or group/topic channels).
	// When empty, legacy TargetPlatform/TargetChatID/TargetThreadID/TargetLabel govern delivery.
	TargetGoals []TaskGoal
}

// TaskGoal identifies one scheduled task delivery target: either a platform private DM
// ("dm") or a specific group/channel/forum-topic ("channel").
type TaskGoal struct {
	Kind     string `json:"kind"` // "dm" or "channel"
	Platform string `json:"platform"`
	ChatID   string `json:"chat_id,omitempty"`
	ThreadID string `json:"thread_id,omitempty"`
	Label    string `json:"label,omitempty"`
}

// Key returns a canonical deduplication key for g.
func (g TaskGoal) Key() string {
	plat := strings.ToLower(strings.TrimSpace(g.Platform))
	chatID := strings.TrimSpace(g.ChatID)
	threadID := strings.TrimSpace(g.ThreadID)
	kind := strings.ToLower(strings.TrimSpace(g.Kind))
	if kind == "" {
		if chatID == "" {
			kind = "dm"
		} else {
			kind = "channel"
		}
	}
	if kind == "dm" || chatID == "" {
		return "dm:" + plat
	}
	return "ch:" + plat + ":" + chatID + ":" + threadID
}

// NormalizeTaskGoals canonicalizes, validates, and deduplicates goals while preserving order.
func NormalizeTaskGoals(goals []TaskGoal) []TaskGoal {
	if len(goals) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(goals))
	out := make([]TaskGoal, 0, len(goals))
	for _, raw := range goals {
		plat := strings.ToLower(strings.TrimSpace(raw.Platform))
		if plat == "" {
			continue
		}
		chatID := strings.TrimSpace(raw.ChatID)
		threadID := strings.TrimSpace(raw.ThreadID)
		label := strings.TrimSpace(raw.Label)
		kind := strings.ToLower(strings.TrimSpace(raw.Kind))
		if kind == "" {
			if chatID == "" {
				kind = "dm"
			} else {
				kind = "channel"
			}
		}
		switch kind {
		case "dm":
			chatID = ""
			threadID = ""
		case "channel":
			if chatID == "" {
				continue
			}
		default:
			continue
		}
		g := TaskGoal{
			Kind:     kind,
			Platform: plat,
			ChatID:   chatID,
			ThreadID: threadID,
			Label:    label,
		}
		key := g.Key()
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, g)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// MarshalTaskGoals serializes normalized goals as JSON, or returns "" when empty.
func MarshalTaskGoals(goals []TaskGoal) string {
	norm := NormalizeTaskGoals(goals)
	if len(norm) == 0 {
		return ""
	}
	raw, err := json.Marshal(norm)
	if err != nil {
		return ""
	}
	return string(raw)
}

// UnmarshalTaskGoals parses persisted JSON goals into a normalized slice.
func UnmarshalTaskGoals(raw string) []TaskGoal {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var parsed []TaskGoal
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil
	}
	return NormalizeTaskGoals(parsed)
}

// KnownChannel stores a discovered group chat, guild channel, or forum topic for /task goal.
type KnownChannel struct {
	Platform     string
	ChatID       string
	ThreadID     string
	ChatTitle    string
	TopicName    string
	ParentChatID string
	UpdatedAt    time.Time
}

// Destination maps a human-readable topic or group alias (such as "技术" or "Amazon")
// to a concrete platform chat and optional topic/thread ID.
type Destination struct {
	Platform    string
	Alias       string
	DisplayName string
	ChatID      string
	ThreadID    string
	UpdatedAt   time.Time
}

// NormalizeDestinationAlias normalizes a topic/group destination name for case-insensitive lookup.
func NormalizeDestinationAlias(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimLeft(s, "#＃")
	return strings.ToLower(strings.TrimSpace(s))
}

// Memory is one persistent user instruction or fact scoped to a chat.
type Memory struct {
	ID      int64
	Content string
}

// SavedSession is one archived or active Codex conversation thread.
type SavedSession struct {
	ID        int64
	Platform  string
	ChatID    string
	SessionID string
	Title     string
	Model     string
	Sandbox   string
	UpdatedAt time.Time
}

// BgTask represents one asynchronous background agent run persisted across restarts.
type BgTask struct {
	ID           int64
	Platform     string
	ChatID       string
	UserID       string
	ReplyToMsgID string
	SessionID    string
	Model        string
	Sandbox      string
	Prompt       string
	Summary      string
	Status       string
	LastActivity string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// CustomPreset stores one user-defined reusable role/mode prompt preset.
type CustomPreset struct {
	Name      string
	Title     string
	Prompt    string
	UpdatedAt time.Time
}

// Project stores a registered workspace alias (Name -> Path + Mode).
type Project struct {
	Name      string
	Path      string
	Mode      string // "ro" or "rw"
	UpdatedAt time.Time
}

// ChatTurn stores one redacted user/assistant exchange for /export and /import.
type ChatTurn struct {
	ID             int64
	Platform       string
	ChatID         string
	SessionID      string
	Engine         string
	Model          string
	UserPrompt     string
	AssistantReply string
	CreatedAt      time.Time
}

// AuditEntry stores one redacted operational audit event (file write, shell command, or permission change).
type AuditEntry struct {
	ID        int64
	Platform  string
	ChatID    string
	UserID    string
	SessionID string
	Category  string
	Action    string
	Target    string
	Detail    string
	CreatedAt time.Time
}

// runLayout is fixed-width UTC so next_run compares correctly as text.
const runLayout = "2006-01-02T15:04:05Z"

// Store persists chat state in a local SQLite file.
type Store struct {
	db           *sql.DB
	dataDir      string
	mu           sync.RWMutex
	defaultModel string
	groupChats   map[string]bool
}

// DefaultModel returns the fallback model assigned to chats without an explicit model.
func (s *Store) DefaultModel() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.defaultModel
}

// SetDefaultModel updates the fallback model assigned to chats without an explicit model.
func (s *Store) SetDefaultModel(model string) {
	model = strings.TrimSpace(model)
	if model == "" {
		return
	}
	s.mu.Lock()
	s.defaultModel = model
	s.mu.Unlock()
}

func Open(dataDir, defaultModel string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.Join(dataDir, "bot.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, dataDir: filepath.Clean(dataDir), defaultModel: defaultModel}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS chats (
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			session_id TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (platform, chat_id)
		)
	`)
	if err != nil {
		return err
	}
	hasSandbox, err := s.hasColumn("chats", "sandbox")
	if err != nil {
		return err
	}
	if !hasSandbox {
		if _, err := s.db.Exec(`ALTER TABLE chats ADD COLUMN sandbox TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	hasUsage, err := s.hasColumn("chats", "last_usage")
	if err != nil {
		return err
	}
	if !hasUsage {
		if _, err := s.db.Exec(`ALTER TABLE chats ADD COLUMN last_usage TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	_, err = s.db.Exec(`
		CREATE TABLE IF NOT EXISTS dirs (
			path TEXT PRIMARY KEY,
			mode TEXT NOT NULL CHECK (mode IN ('ro', 'rw')),
			created_at TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS tasks (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			user_id TEXT NOT NULL,
			spec TEXT NOT NULL,
			prompt TEXT NOT NULL,
			summary TEXT NOT NULL,
			next_run TEXT NOT NULL,
			created_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS tasks_next_run ON tasks (next_run);
		CREATE TABLE IF NOT EXISTS memories (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			content TEXT NOT NULL,
			created_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS memories_chat ON memories (platform, chat_id, id);
		CREATE TABLE IF NOT EXISTS sessions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			title TEXT NOT NULL,
			model TEXT NOT NULL,
			sandbox TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL,
			UNIQUE (platform, chat_id, session_id)
		);
		CREATE INDEX IF NOT EXISTS sessions_chat ON sessions (platform, chat_id, updated_at DESC);
		CREATE TABLE IF NOT EXISTS bg_tasks (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			user_id TEXT NOT NULL,
			reply_to_msg_id TEXT NOT NULL DEFAULT '',
			session_id TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			sandbox TEXT NOT NULL DEFAULT '',
			prompt TEXT NOT NULL,
			summary TEXT NOT NULL,
			status TEXT NOT NULL,
			last_activity TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS bg_tasks_chat ON bg_tasks (platform, chat_id, id DESC);
		CREATE INDEX IF NOT EXISTS bg_tasks_status ON bg_tasks (status, id ASC);
		CREATE TABLE IF NOT EXISTS scoped_dirs (
			platform TEXT NOT NULL,
			scope_key TEXT NOT NULL,
			path TEXT NOT NULL,
			mode TEXT NOT NULL CHECK (mode IN ('ro', 'rw')),
			created_at TEXT NOT NULL,
			PRIMARY KEY (platform, scope_key, path)
		);
		CREATE TABLE IF NOT EXISTS chat_contexts (
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			project_id TEXT NOT NULL DEFAULT '',
			project_name TEXT NOT NULL DEFAULT '',
			work_dir TEXT NOT NULL DEFAULT '',
			background TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL,
			PRIMARY KEY (platform, chat_id)
		);
		CREATE TABLE IF NOT EXISTS desktop_events (
			seq_id INTEGER PRIMARY KEY AUTOINCREMENT,
			chat_id TEXT NOT NULL DEFAULT '',
			event_type TEXT NOT NULL,
			payload_json TEXT NOT NULL,
			created_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS desktop_events_chat_seq ON desktop_events (chat_id, seq_id);
		CREATE TABLE IF NOT EXISTS desktop_idempotency (
			idem_key TEXT PRIMARY KEY,
			chat_id TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS destinations (
			platform TEXT NOT NULL,
			alias TEXT NOT NULL,
			display_name TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			thread_id TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL,
			PRIMARY KEY (platform, alias)
		);
		CREATE INDEX IF NOT EXISTS destinations_loc ON destinations (platform, chat_id, thread_id);
		CREATE TABLE IF NOT EXISTS known_channels (
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			thread_id TEXT NOT NULL DEFAULT '',
			chat_title TEXT NOT NULL DEFAULT '',
			topic_name TEXT NOT NULL DEFAULT '',
			parent_chat_id TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL,
			PRIMARY KEY (platform, chat_id, thread_id)
		);
		CREATE INDEX IF NOT EXISTS known_channels_plat ON known_channels (platform, updated_at DESC);
		CREATE TABLE IF NOT EXISTS presets (
			name TEXT PRIMARY KEY,
			title TEXT NOT NULL,
			prompt TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS projects (
			name TEXT PRIMARY KEY,
			path TEXT NOT NULL,
			mode TEXT NOT NULL CHECK (mode IN ('ro', 'rw')),
			updated_at TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS chat_turns (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			engine TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			user_prompt TEXT NOT NULL,
			assistant_reply TEXT NOT NULL,
			created_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS chat_turns_session ON chat_turns (session_id, id ASC);
		CREATE INDEX IF NOT EXISTS chat_turns_chat ON chat_turns (platform, chat_id, id DESC);
		CREATE TABLE IF NOT EXISTS audit_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			user_id TEXT NOT NULL DEFAULT '',
			session_id TEXT NOT NULL DEFAULT '',
			category TEXT NOT NULL,
			action TEXT NOT NULL,
			target TEXT NOT NULL DEFAULT '',
			detail TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS audit_logs_created ON audit_logs (created_at DESC, id DESC);
		CREATE INDEX IF NOT EXISTS audit_logs_cat ON audit_logs (category, id DESC);
		CREATE TABLE IF NOT EXISTS usage_ledger (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_ms INTEGER NOT NULL,
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			model TEXT NOT NULL DEFAULT '',
			input_tokens INTEGER NOT NULL DEFAULT 0,
			cached_input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens INTEGER NOT NULL DEFAULT 0,
			reasoning_output_tokens INTEGER NOT NULL DEFAULT 0
		);
		CREATE INDEX IF NOT EXISTS usage_ledger_time ON usage_ledger (created_ms);
	`)
	if err != nil {
		return err
	}
	hasTaskPaused, err := s.hasColumn("tasks", "paused")
	if err != nil {
		return err
	}
	if !hasTaskPaused {
		if _, err := s.db.Exec(`ALTER TABLE tasks ADD COLUMN paused INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	hasTaskScript, err := s.hasColumn("tasks", "script")
	if err != nil {
		return err
	}
	if !hasTaskScript {
		if _, err := s.db.Exec(`ALTER TABLE tasks ADD COLUMN script TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	hasTaskTargetPlatform, err := s.hasColumn("tasks", "target_platform")
	if err != nil {
		return err
	}
	if !hasTaskTargetPlatform {
		if _, err := s.db.Exec(`ALTER TABLE tasks ADD COLUMN target_platform TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	for _, col := range []string{"target_chat_id", "target_thread_id", "target_label", "target_goals", "mode"} {
		hasCol, colErr := s.hasColumn("tasks", col)
		if colErr != nil {
			return colErr
		}
		if !hasCol {
			if _, err := s.db.Exec(`ALTER TABLE tasks ADD COLUMN ` + col + ` TEXT NOT NULL DEFAULT ''`); err != nil {
				return err
			}
		}
	}
	hasChatIsGroup, err := s.hasColumn("chats", "is_group")
	if err != nil {
		return err
	}
	if !hasChatIsGroup {
		if _, err := s.db.Exec(`ALTER TABLE chats ADD COLUMN is_group INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if err := s.backfillGroupChats(); err != nil {
		return err
	}
	return nil
}

// IsPlatformGroupChatID reports whether chatID is unambiguously a group/channel ID by platform syntax
// (for example, Telegram group IDs are negative integers, Slack channel/group IDs start with C or G,
// and DingTalk group openConversationIds start with cid).
func IsPlatformGroupChatID(platform, chatID string) bool {
	plat := strings.ToLower(strings.TrimSpace(platform))
	id := strings.TrimSpace(chatID)
	if id == "" {
		return false
	}
	if strings.Contains(id, "#topic:") {
		return true
	}
	switch plat {
	case "telegram":
		return strings.HasPrefix(id, "-")
	case "slack":
		return (strings.HasPrefix(id, "C") || strings.HasPrefix(id, "G")) && len(id) >= 6
	case "dingtalk":
		return strings.HasPrefix(id, "cid")
	case "desktop":
		return strings.HasPrefix(id, "grp:")
	default:
		return false
	}
}

func (s *Store) backfillGroupChats() error {
	if _, err := s.db.Exec(`UPDATE chats SET is_group = 1 WHERE platform = 'telegram' AND chat_id LIKE '-%' AND is_group = 0`); err != nil {
		return err
	}
	rows, err := s.db.Query(`SELECT key FROM settings WHERE key LIKE 'group_enabled:%'`)
	if err != nil {
		return err
	}
	var pairs [][2]string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		rest := strings.TrimPrefix(key, "group_enabled:")
		plat, chatID, ok := strings.Cut(rest, ":")
		if ok && plat != "" && chatID != "" {
			pairs = append(pairs, [2]string{plat, chatID})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, p := range pairs {
		s.rememberGroupKey(p[0], p[1])
		if _, err := s.db.Exec(`UPDATE chats SET is_group = 1 WHERE platform = ? AND chat_id = ? AND is_group = 0`, p[0], p[1]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) rememberGroupKey(platform, chatID string) {
	platform = strings.TrimSpace(platform)
	chatID = strings.TrimSpace(chatID)
	if platform == "" || chatID == "" {
		return
	}
	s.mu.Lock()
	if s.groupChats == nil {
		s.groupChats = make(map[string]bool)
	}
	s.groupChats[platform+"\x00"+chatID] = true
	s.mu.Unlock()
}

func (s *Store) isRegisteredGroup(platform, chatID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.groupChats) == 0 {
		return false
	}
	return s.groupChats[strings.TrimSpace(platform)+"\x00"+strings.TrimSpace(chatID)]
}

// RegisterGroupChats records one or more group/guild channel IDs so future writes and existing
// rows in chats are flagged with is_group = 1 and excluded from private recipient lookups.
func (s *Store) RegisterGroupChats(ctx context.Context, platform string, chatIDs ...string) error {
	if s == nil {
		return nil
	}
	platform = strings.TrimSpace(platform)
	if platform == "" {
		return nil
	}
	for _, raw := range chatIDs {
		id := strings.TrimSpace(raw)
		if id == "" || id == "*" {
			continue
		}
		s.rememberGroupKey(platform, id)
		if _, err := s.db.ExecContext(ctx, `UPDATE chats SET is_group = 1 WHERE platform = ? AND chat_id = ? AND is_group = 0`, platform, id); err != nil {
			return err
		}
	}
	return nil
}

// IsGroupChat reports whether (platform, chatID) is known to be a group or guild channel.
func (s *Store) IsGroupChat(ctx context.Context, platform, chatID string) bool {
	platform = strings.TrimSpace(platform)
	chatID = strings.TrimSpace(chatID)
	if platform == "" || chatID == "" {
		return false
	}
	if IsPlatformGroupChatID(platform, chatID) || s.isRegisteredGroup(platform, chatID) {
		return true
	}
	if s == nil || s.db == nil {
		return false
	}
	var isGroup int
	err := s.db.QueryRowContext(ctx,
		`SELECT is_group FROM chats WHERE platform = ? AND chat_id = ?`,
		platform, chatID,
	).Scan(&isGroup)
	return err == nil && isGroup != 0
}

func (s *Store) hasColumn(table, column string) (bool, error) {
	rows, err := s.db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *Store) Chat(ctx context.Context, platform, chatID string) (Chat, error) {
	var chat Chat
	var rawUsage string
	var isGroup int
	err := s.db.QueryRowContext(ctx,
		`SELECT session_id, model, sandbox, last_usage, is_group FROM chats WHERE platform = ? AND chat_id = ?`,
		platform, chatID,
	).Scan(&chat.SessionID, &chat.Model, &chat.Sandbox, &rawUsage, &isGroup)
	if err == sql.ErrNoRows {
		return Chat{
			Model:   s.DefaultModel(),
			IsGroup: IsPlatformGroupChatID(platform, chatID) || s.isRegisteredGroup(platform, chatID),
		}, nil
	}
	if err != nil {
		return Chat{}, err
	}
	chat.IsGroup = isGroup != 0 || IsPlatformGroupChatID(platform, chatID) || s.isRegisteredGroup(platform, chatID)
	if chat.Model == "" {
		chat.Model = s.DefaultModel()
	}
	if strings.TrimSpace(rawUsage) != "" {
		var rep UsageReport
		if json.Unmarshal([]byte(rawUsage), &rep) == nil {
			chat.LastUsage = &rep
		}
	}
	return chat, nil
}

func (s *Store) SetModel(ctx context.Context, platform, chatID, model string) error {
	chat, err := s.Chat(ctx, platform, chatID)
	if err != nil {
		return err
	}
	return s.upsert(ctx, platform, chatID, chat.SessionID, model, chat.Sandbox, chat.LastUsage, chat.IsGroup)
}

// SetModelAll updates the persisted default model and switches every existing private, group,
// and topic conversation in chats to model, returning the number of updated conversation rows.
func (s *Store) SetModelAll(ctx context.Context, model string) (int64, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return 0, fmt.Errorf("empty model name")
	}
	s.SetDefaultModel(model)
	if err := s.PutSetting(ctx, "default_model", model); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE chats SET model = ?, updated_at = ?`,
		model, time.Now().UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SetSession updates the session ID and keeps the sandbox profile it was created with.
func (s *Store) SetSession(ctx context.Context, platform, chatID, sessionID string) error {
	chat, err := s.Chat(ctx, platform, chatID)
	if err != nil {
		return err
	}
	return s.upsert(ctx, platform, chatID, sessionID, chat.Model, chat.Sandbox, chat.LastUsage, chat.IsGroup)
}

// StartSession records a new Codex session and the sandbox profile it was created with.
func (s *Store) StartSession(ctx context.Context, platform, chatID, sessionID, sandbox string) error {
	chat, err := s.Chat(ctx, platform, chatID)
	if err != nil {
		return err
	}
	return s.upsert(ctx, platform, chatID, sessionID, chat.Model, sandbox, chat.LastUsage, chat.IsGroup)
}

// SetLastUsage updates the saved CLI token usage report for a chat and appends completed
// token reports into the local rolling usage ledger.
func (s *Store) SetLastUsage(ctx context.Context, platform, chatID string, rep *UsageReport) error {
	chat, err := s.Chat(ctx, platform, chatID)
	if err != nil {
		return err
	}
	if err := s.upsert(ctx, platform, chatID, chat.SessionID, chat.Model, chat.Sandbox, rep, chat.IsGroup); err != nil {
		return err
	}
	if rep != nil && rep.Tokens != nil && (rep.Status == "completed" || rep.Status == "succeeded") {
		_ = s.RecordUsageLedger(ctx, platform, chatID, chat.Model, rep.Tokens, rep.At)
	}
	return nil
}

// RecordUsageLedger appends one completed token usage record into usage_ledger without modifying chat session state.
func (s *Store) RecordUsageLedger(ctx context.Context, platform, chatID, model string, tokens *UsageTokens, at time.Time) error {
	if tokens == nil {
		return nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	deref := func(p *int64) int64 {
		if p == nil || *p < 0 {
			return 0
		}
		return *p
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO usage_ledger (created_ms, platform, chat_id, model, input_tokens, cached_input_tokens, output_tokens, reasoning_output_tokens)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, at.UnixMilli(), platform, chatID, strings.TrimSpace(model),
		deref(tokens.InputTokens),
		deref(tokens.CachedInputTokens),
		deref(tokens.OutputTokens),
		deref(tokens.ReasoningOutputTokens),
	); err != nil {
		return err
	}
	cutoffMS := at.Add(-95 * 24 * time.Hour).UnixMilli()
	_, err := s.db.ExecContext(ctx, `DELETE FROM usage_ledger WHERE created_ms < ?`, cutoffMS)
	return err
}

// SummarizeUsageLedger aggregates recorded local CLI token consumption for Today, Last 7 Days, and Last 30 Days.
func (s *Store) SummarizeUsageLedger(ctx context.Context, now time.Time, loc *time.Location) (UsageLedgerSummary, error) {
	if loc == nil {
		loc = time.Local
	}
	if now.IsZero() {
		now = time.Now()
	}
	localNow := now.In(loc)
	todayStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc).UnixMilli()
	d7Start := now.Add(-7 * 24 * time.Hour).UnixMilli()
	d30Start := now.Add(-30 * 24 * time.Hour).UnixMilli()

	queryWindow := func(sinceMS int64) (UsageWindowSummary, error) {
		var w UsageWindowSummary
		err := s.db.QueryRowContext(ctx, `
			SELECT COUNT(*),
			       COALESCE(SUM(input_tokens), 0),
			       COALESCE(SUM(cached_input_tokens), 0),
			       COALESCE(SUM(output_tokens), 0),
			       COALESCE(SUM(reasoning_output_tokens), 0)
			FROM usage_ledger
			WHERE created_ms >= ?
		`, sinceMS).Scan(&w.Turns, &w.InputTokens, &w.CachedInputTokens, &w.OutputTokens, &w.ReasoningOutputTokens)
		return w, err
	}

	var out UsageLedgerSummary
	var err error
	if out.Today, err = queryWindow(todayStart); err != nil {
		return out, err
	}
	if out.Last7Days, err = queryWindow(d7Start); err != nil {
		return out, err
	}
	if out.Last30Days, err = queryWindow(d30Start); err != nil {
		return out, err
	}
	return out, nil
}

func (s *Store) ClearSession(ctx context.Context, platform, chatID string) error {
	chat, err := s.Chat(ctx, platform, chatID)
	if err != nil {
		return err
	}
	return s.upsert(ctx, platform, chatID, "", chat.Model, "", nil, chat.IsGroup)
}

func (s *Store) upsert(ctx context.Context, platform, chatID, sessionID, model, sandbox string, usage *UsageReport, isGroup bool) error {
	if model == "" {
		model = s.DefaultModel()
	}
	var rawUsage string
	if usage != nil {
		if b, err := json.Marshal(usage); err == nil {
			rawUsage = string(b)
		}
	}
	groupFlag := 0
	if isGroup || IsPlatformGroupChatID(platform, chatID) || s.isRegisteredGroup(platform, chatID) {
		groupFlag = 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chats (platform, chat_id, session_id, model, sandbox, last_usage, is_group, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (platform, chat_id) DO UPDATE SET
			session_id = excluded.session_id,
			model = excluded.model,
			sandbox = excluded.sandbox,
			last_usage = excluded.last_usage,
			is_group = CASE WHEN chats.is_group != 0 OR excluded.is_group != 0 THEN 1 ELSE 0 END,
			updated_at = excluded.updated_at
	`, platform, chatID, sessionID, model, sandbox, rawUsage, groupFlag, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("save chat: %w", err)
	}
	return nil
}

// Dirs lists the directory grants ordered by path.
func (s *Store) Dirs(ctx context.Context) ([]Dir, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, mode FROM dirs ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Dir
	for rows.Next() {
		var d Dir
		if err := rows.Scan(&d.Path, &d.Mode); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// PutDir adds a directory grant or changes its mode.
func (s *Store) PutDir(ctx context.Context, path, mode string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO dirs (path, mode, created_at) VALUES (?, ?, ?)
		ON CONFLICT (path) DO UPDATE SET mode = excluded.mode
	`, path, mode, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("save dir: %w", err)
	}
	return nil
}

// DeleteDir removes a directory grant and reports whether it existed.
func (s *Store) DeleteDir(ctx context.Context, path string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM dirs WHERE path = ?`, path)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// AddTask stores a scheduled task and returns its id.
func (s *Store) AddTask(ctx context.Context, t Task) (int64, error) {
	goals := NormalizeTaskGoals(t.TargetGoals)
	targetPlat, targetChatID, targetThreadID, targetLabel := legacyColumnsFromTaskOrGoals(
		t.TargetPlatform, t.TargetChatID, t.TargetThreadID, t.TargetLabel, goals,
	)
	goalsJSON := MarshalTaskGoals(goals)
	mode := NormalizeTaskMode(t.Mode)
	if strings.TrimSpace(t.Script) != "" {
		mode = TaskModeRemind
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO tasks (platform, chat_id, user_id, spec, prompt, summary, next_run, created_at, script, mode, target_platform, target_chat_id, target_thread_id, target_label, target_goals)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, t.Platform, t.ChatID, t.UserID, t.Spec, t.Prompt, t.Summary,
		t.NextRun.UTC().Format(runLayout), time.Now().UTC().Format(time.RFC3339Nano),
		t.Script, mode, targetPlat, targetChatID, targetThreadID, targetLabel, goalsJSON)
	if err != nil {
		return 0, fmt.Errorf("save task: %w", err)
	}
	return res.LastInsertId()
}

func legacyColumnsFromTaskOrGoals(plat, chatID, threadID, label string, goals []TaskGoal) (string, string, string, string) {
	if len(goals) == 0 {
		return strings.TrimSpace(plat), strings.TrimSpace(chatID), strings.TrimSpace(threadID), strings.TrimSpace(label)
	}
	if len(goals) == 1 {
		g := goals[0]
		if g.Kind == "dm" {
			return g.Platform, "", "", ""
		}
		return g.Platform, g.ChatID, g.ThreadID, g.Label
	}
	return "", "", "", ""
}

// Tasks lists one chat's tasks ordered by id.
func (s *Store) Tasks(ctx context.Context, platform, chatID string) ([]Task, error) {
	return s.queryTasks(ctx, `WHERE platform = ? AND chat_id = ? ORDER BY id`, platform, chatID)
}

// AllTasks lists every scheduled task across all chats ordered by id.
func (s *Store) AllTasks(ctx context.Context) ([]Task, error) {
	return s.queryTasks(ctx, `ORDER BY id`)
}

// TaskByID loads a single task by id.
func (s *Store) TaskByID(ctx context.Context, id int64) (Task, bool, error) {
	tasks, err := s.queryTasks(ctx, `WHERE id = ?`, id)
	if err != nil || len(tasks) == 0 {
		return Task{}, false, err
	}
	return tasks[0], true, nil
}

// DeleteTask removes a task only if it belongs to the given chat.
func (s *Store) DeleteTask(ctx context.Context, platform, chatID string, id int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tasks WHERE id = ? AND platform = ? AND chat_id = ?`, id, platform, chatID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DeleteTaskByID removes a scheduled task by ID regardless of originating platform/chat.
func (s *Store) DeleteTaskByID(ctx context.Context, id int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tasks WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DueTasks returns unpaused tasks whose next run is at or before now.
func (s *Store) DueTasks(ctx context.Context, now time.Time) ([]Task, error) {
	return s.queryTasks(ctx, `WHERE paused = 0 AND next_run <= ? ORDER BY next_run, id`, now.UTC().Format(runLayout))
}

// SetNextRun moves a task to its next run time.
func (s *Store) SetNextRun(ctx context.Context, id int64, next time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tasks SET next_run = ? WHERE id = ?`, next.UTC().Format(runLayout), id)
	return err
}

// SetTaskSpecAndNextRun updates a task's serialized schedule spec and next run time
// without altering paused state, prompt, summary, or delivery targets.
func (s *Store) SetTaskSpecAndNextRun(ctx context.Context, id int64, spec string, next time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tasks SET spec = ?, next_run = ? WHERE id = ?`, spec, next.UTC().Format(runLayout), id)
	return err
}

// ClaimTaskRun atomically claims a due task run whose persisted row is still unpaused
// and has next_run equal to expectedNextRun. When hasNext is true, next_run is advanced
// to nextRun; otherwise the one-shot task row is deleted. It returns claimed = false if
// another process already claimed, rescheduled, paused, or deleted the task.
func (s *Store) ClaimTaskRun(ctx context.Context, id int64, expectedNextRun, nextRun time.Time, hasNext bool) (bool, error) {
	expected := expectedNextRun.UTC().Format(runLayout)
	var (
		res sql.Result
		err error
	)
	if hasNext {
		res, err = s.db.ExecContext(ctx,
			`UPDATE tasks SET next_run = ? WHERE id = ? AND paused = 0 AND next_run = ?`,
			nextRun.UTC().Format(runLayout), id, expected,
		)
	} else {
		res, err = s.db.ExecContext(ctx,
			`DELETE FROM tasks WHERE id = ? AND paused = 0 AND next_run = ?`,
			id, expected,
		)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetTaskPaused pauses or resumes a task and updates its next run time.
func (s *Store) SetTaskPaused(ctx context.Context, id int64, paused bool, next time.Time) error {
	flag := 0
	if paused {
		flag = 1
	}
	_, err := s.db.ExecContext(ctx, `UPDATE tasks SET paused = ?, next_run = ? WHERE id = ?`, flag, next.UTC().Format(runLayout), id)
	return err
}

// UpdateTask updates the schedule, prompt, summary and next run time of an existing task.
func (s *Store) UpdateTask(ctx context.Context, id int64, spec, prompt, summary string, next time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET spec = ?, prompt = ?, summary = ?, next_run = ?, paused = 0 WHERE id = ?`,
		spec, prompt, summary, next.UTC().Format(runLayout), id)
	return err
}

// SetTaskScript binds (or with an empty path, unbinds) a local script to an existing task.
func (s *Store) SetTaskScript(ctx context.Context, id int64, script string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE tasks SET script = ?, mode = CASE WHEN ? != '' THEN '' ELSE mode END WHERE id = ?`, script, script, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetTaskMode updates a task's execution mode ("ai" or "") and optionally its prompt when enabling AI mode.
func (s *Store) SetTaskMode(ctx context.Context, id int64, mode, prompt string) (bool, error) {
	norm := NormalizeTaskMode(mode)
	var (
		res sql.Result
		err error
	)
	if norm == TaskModeAI {
		if trimmed := strings.TrimSpace(prompt); trimmed != "" {
			res, err = s.db.ExecContext(ctx, `UPDATE tasks SET mode = ?, script = '', prompt = ? WHERE id = ?`, norm, trimmed, id)
		} else {
			res, err = s.db.ExecContext(ctx, `UPDATE tasks SET mode = ?, script = '' WHERE id = ?`, norm, id)
		}
	} else {
		res, err = s.db.ExecContext(ctx, `UPDATE tasks SET mode = '' WHERE id = ?`, id)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetTaskTargetPlatform restricts a task's delivery to a single platform (or clears it when empty for all-platform push)
// and clears any group/topic destination pin when switching platform-level private routing.
func (s *Store) SetTaskTargetPlatform(ctx context.Context, id int64, targetPlatform string) (bool, error) {
	plat := strings.ToLower(strings.TrimSpace(targetPlatform))
	var goalsJSON string
	if plat != "" {
		goalsJSON = MarshalTaskGoals([]TaskGoal{{Kind: "dm", Platform: plat}})
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET target_platform = ?, target_chat_id = '', target_thread_id = '', target_label = '', target_goals = ? WHERE id = ?`,
		plat, goalsJSON, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetTaskDestination updates a task's full delivery destination (platform + optional specific group/topic and label).
func (s *Store) SetTaskDestination(ctx context.Context, id int64, targetPlatform, targetChatID, targetThreadID, targetLabel string) (bool, error) {
	plat := strings.ToLower(strings.TrimSpace(targetPlatform))
	chatID := strings.TrimSpace(targetChatID)
	threadID := strings.TrimSpace(targetThreadID)
	label := strings.TrimSpace(targetLabel)
	var goalsJSON string
	if chatID != "" && plat != "" {
		goalsJSON = MarshalTaskGoals([]TaskGoal{{
			Kind:     "channel",
			Platform: plat,
			ChatID:   chatID,
			ThreadID: threadID,
			Label:    label,
		}})
	} else if plat != "" {
		goalsJSON = MarshalTaskGoals([]TaskGoal{{Kind: "dm", Platform: plat}})
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET target_platform = ?, target_chat_id = ?, target_thread_id = ?, target_label = ?, target_goals = ? WHERE id = ?`,
		plat, chatID, threadID, label, goalsJSON, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetTaskGoals updates a task's multi-select delivery targets and synchronizes legacy columns.
func (s *Store) SetTaskGoals(ctx context.Context, id int64, goals []TaskGoal) (bool, error) {
	norm := NormalizeTaskGoals(goals)
	plat, chatID, threadID, label := legacyColumnsFromTaskOrGoals("", "", "", "", norm)
	goalsJSON := MarshalTaskGoals(norm)
	res, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET target_platform = ?, target_chat_id = ?, target_thread_id = ?, target_label = ?, target_goals = ? WHERE id = ?`,
		plat, chatID, threadID, label, goalsJSON, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

const taskDefaultGoalsSettingKey = "task_default_goals"

// DefaultTaskGoals loads the global default multi-select task delivery goals, if configured.
func (s *Store) DefaultTaskGoals(ctx context.Context) ([]TaskGoal, error) {
	raw, ok, err := s.Setting(ctx, taskDefaultGoalsSettingKey)
	if err != nil || !ok {
		return nil, err
	}
	return UnmarshalTaskGoals(raw), nil
}

// SetDefaultTaskGoals persists or clears the global default multi-select task delivery goals.
func (s *Store) SetDefaultTaskGoals(ctx context.Context, goals []TaskGoal) error {
	raw := MarshalTaskGoals(goals)
	if raw == "" {
		return s.DeleteSetting(ctx, taskDefaultGoalsSettingKey)
	}
	return s.PutSetting(ctx, taskDefaultGoalsSettingKey, raw)
}

// PutKnownChannel records or updates a discovered group chat, guild channel, or forum topic.
func (s *Store) PutKnownChannel(ctx context.Context, ch KnownChannel) error {
	plat := strings.ToLower(strings.TrimSpace(ch.Platform))
	chatID := strings.TrimSpace(ch.ChatID)
	threadID := strings.TrimSpace(ch.ThreadID)
	if plat == "" || chatID == "" {
		return nil
	}
	chatTitle := strings.TrimSpace(ch.ChatTitle)
	topicName := strings.TrimSpace(ch.TopicName)
	parentChatID := strings.TrimSpace(ch.ParentChatID)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO known_channels (platform, chat_id, thread_id, chat_title, topic_name, parent_chat_id, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (platform, chat_id, thread_id) DO UPDATE SET
			chat_title = CASE WHEN excluded.chat_title != '' THEN excluded.chat_title ELSE known_channels.chat_title END,
			topic_name = CASE WHEN excluded.topic_name != '' THEN excluded.topic_name ELSE known_channels.topic_name END,
			parent_chat_id = CASE WHEN excluded.parent_chat_id != '' THEN excluded.parent_chat_id ELSE known_channels.parent_chat_id END,
			updated_at = excluded.updated_at
	`, plat, chatID, threadID, chatTitle, topicName, parentChatID, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// KnownChannels lists discovered group/channel/topic entries, optionally filtered by platform.
func (s *Store) KnownChannels(ctx context.Context, platformFilter string) ([]KnownChannel, error) {
	plat := strings.ToLower(strings.TrimSpace(platformFilter))
	var (
		rows *sql.Rows
		err  error
	)
	if plat != "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT platform, chat_id, thread_id, chat_title, topic_name, parent_chat_id, updated_at FROM known_channels WHERE platform = ? ORDER BY updated_at DESC, chat_id, thread_id`,
			plat,
		)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT platform, chat_id, thread_id, chat_title, topic_name, parent_chat_id, updated_at FROM known_channels ORDER BY platform, updated_at DESC, chat_id, thread_id`,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KnownChannel
	for rows.Next() {
		var ch KnownChannel
		var rawTime string
		if err := rows.Scan(&ch.Platform, &ch.ChatID, &ch.ThreadID, &ch.ChatTitle, &ch.TopicName, &ch.ParentChatID, &rawTime); err != nil {
			return nil, err
		}
		if ts, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
			ch.UpdatedAt = ts
		}
		out = append(out, ch)
	}
	return out, rows.Err()
}

// PutDestination saves or updates a named topic/group delivery destination.
func (s *Store) PutDestination(ctx context.Context, d Destination) error {
	plat := strings.ToLower(strings.TrimSpace(d.Platform))
	display := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(d.DisplayName), "#＃"))
	if display == "" {
		display = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(d.Alias), "#＃"))
	}
	alias := NormalizeDestinationAlias(d.Alias)
	if alias == "" {
		alias = NormalizeDestinationAlias(display)
	}
	chatID := strings.TrimSpace(d.ChatID)
	threadID := strings.TrimSpace(d.ThreadID)
	if plat == "" || alias == "" || chatID == "" {
		return fmt.Errorf("invalid destination")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO destinations (platform, alias, display_name, chat_id, thread_id, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (platform, alias) DO UPDATE SET
			display_name = excluded.display_name,
			chat_id = excluded.chat_id,
			thread_id = excluded.thread_id,
			updated_at = excluded.updated_at
	`, plat, alias, display, chatID, threadID, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// Destinations lists all registered topic/group destinations ordered by platform and alias.
func (s *Store) Destinations(ctx context.Context) ([]Destination, error) {
	return s.queryDestinations(ctx, `ORDER BY platform, alias`)
}

// FindDestinations looks up destinations matching rawAlias (optionally filtered by platform).
func (s *Store) FindDestinations(ctx context.Context, platformFilter, rawAlias string) ([]Destination, error) {
	alias := NormalizeDestinationAlias(rawAlias)
	if alias == "" {
		return nil, nil
	}
	plat := strings.ToLower(strings.TrimSpace(platformFilter))
	if plat != "" {
		return s.queryDestinations(ctx, `WHERE platform = ? AND alias = ? ORDER BY updated_at DESC`, plat, alias)
	}
	return s.queryDestinations(ctx, `WHERE alias = ? ORDER BY updated_at DESC`, alias)
}

// DestinationByLocation returns the most recently updated destination registered for (platform, chatID, threadID).
func (s *Store) DestinationByLocation(ctx context.Context, platform, chatID, threadID string) (Destination, bool, error) {
	items, err := s.queryDestinations(ctx,
		`WHERE platform = ? AND chat_id = ? AND thread_id = ? ORDER BY updated_at DESC LIMIT 1`,
		strings.ToLower(strings.TrimSpace(platform)), strings.TrimSpace(chatID), strings.TrimSpace(threadID),
	)
	if err != nil || len(items) == 0 {
		return Destination{}, false, err
	}
	return items[0], true, nil
}

// DeleteDestination removes a named destination on a platform (or across platforms when platformFilter is empty).
func (s *Store) DeleteDestination(ctx context.Context, platformFilter, rawAlias string) (bool, error) {
	alias := NormalizeDestinationAlias(rawAlias)
	if alias == "" {
		return false, nil
	}
	var (
		res sql.Result
		err error
	)
	if plat := strings.ToLower(strings.TrimSpace(platformFilter)); plat != "" {
		res, err = s.db.ExecContext(ctx, `DELETE FROM destinations WHERE platform = ? AND alias = ?`, plat, alias)
	} else {
		res, err = s.db.ExecContext(ctx, `DELETE FROM destinations WHERE alias = ?`, alias)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) queryDestinations(ctx context.Context, clause string, args ...any) ([]Destination, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT platform, alias, display_name, chat_id, thread_id, updated_at FROM destinations `+clause,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Destination
	for rows.Next() {
		var d Destination
		var rawTime string
		if err := rows.Scan(&d.Platform, &d.Alias, &d.DisplayName, &d.ChatID, &d.ThreadID, &rawTime); err != nil {
			return nil, err
		}
		if ts, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
			d.UpdatedAt = ts
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Setting reads a persisted key-value setting.
func (s *Store) Setting(ctx context.Context, key string) (string, bool, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&val)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// PutSetting writes a persisted key-value setting.
func (s *Store) PutSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value)
	return err
}

// DeleteSetting removes a persisted key-value setting if present.
func (s *Store) DeleteSetting(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, key)
	return err
}

// Backup writes a transaction-consistent online snapshot of bot.db (including WAL frames)
// into backupDir using SQLite VACUUM INTO and returns the created backup file path.
func (s *Store) Backup(ctx context.Context, backupDir, label string) (string, error) {
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return "", fmt.Errorf("create backup dir: %w", err)
	}
	absDir, err := filepath.Abs(backupDir)
	if err != nil {
		return "", fmt.Errorf("resolve backup dir: %w", err)
	}
	cleanLabel := sanitizeBackupLabel(label)
	stamp := time.Now().UTC().Format("20060102-150405")
	baseName := "bot.db.bak-" + stamp
	if cleanLabel != "" {
		baseName = "bot.db.bak-" + cleanLabel + "-" + stamp
	}
	dest := filepath.Join(absDir, baseName)
	for seq := 1; seq < 100; seq++ {
		if _, statErr := os.Stat(dest); os.IsNotExist(statErr) {
			break
		}
		dest = fmt.Sprintf("%s.%d", filepath.Join(absDir, baseName), seq)
	}
	escaped := strings.ReplaceAll(dest, "'", "''")
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO '"+escaped+"'"); err != nil {
		return "", fmt.Errorf("sqlite vacuum into backup: %w", err)
	}
	_ = os.Chmod(dest, 0o600)
	return dest, nil
}

func sanitizeBackupLabel(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_':
			b.WriteRune(r)
		}
		if b.Len() >= 32 {
			break
		}
	}
	return strings.Trim(b.String(), ".-_")
}

// BackupBeforeUpgrade creates a transactionally consistent snapshot of bot.db inside `<dataDir>/backups/`
// keyed by versionTag (e.g. `bot.db.pre-v2.1.1`). If the snapshot already exists and is non-empty, it is reused.
func (s *Store) BackupBeforeUpgrade(ctx context.Context, versionTag string) (string, error) {
	if s.dataDir == "" {
		return "", fmt.Errorf("store data directory is empty")
	}
	backupDir := filepath.Join(s.dataDir, "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return "", fmt.Errorf("create backup directory: %w", err)
	}
	safeTag := sanitizeVersionTag(versionTag)
	dst := filepath.Join(backupDir, "bot.db.pre-"+safeTag)
	if abs, err := filepath.Abs(dst); err == nil {
		dst = abs
	}
	if info, err := os.Stat(dst); err == nil && !info.IsDir() && info.Size() > 0 {
		return dst, nil
	}
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, dst); err != nil {
		return "", fmt.Errorf("sqlite vacuum backup: %w", err)
	}
	_ = os.Chmod(dst, 0o600)
	return dst, nil
}

func sanitizeVersionTag(raw string) string {
	raw = strings.TrimSpace(raw)
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// AddMemory stores a persistent memory for one chat if not already present, returning its ID and whether it was newly added.
func (s *Store) AddMemory(ctx context.Context, platform, chatID, content string) (int64, bool, error) {
	var existingID int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM memories WHERE platform = ? AND chat_id = ? AND content = ? ORDER BY id LIMIT 1`,
		platform, chatID, content,
	).Scan(&existingID)
	if err == nil {
		return existingID, false, nil
	}
	if err != sql.ErrNoRows {
		return 0, false, err
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO memories (platform, chat_id, content, created_at)
		VALUES (?, ?, ?, ?)
	`, platform, chatID, content, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, false, fmt.Errorf("save memory: %w", err)
	}
	id, err := res.LastInsertId()
	return id, true, err
}

// Memories returns one chat's persistent memories ordered by ID.
func (s *Store) Memories(ctx context.Context, platform, chatID string) ([]Memory, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, content FROM memories WHERE platform = ? AND chat_id = ? ORDER BY id`,
		platform, chatID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Memory
	for rows.Next() {
		var m Memory
		if err := rows.Scan(&m.ID, &m.Content); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteMemory deletes a single memory belonging to the given chat and returns its content if found.
func (s *Store) DeleteMemory(ctx context.Context, platform, chatID string, id int64) (string, bool, error) {
	var content string
	err := s.db.QueryRowContext(ctx,
		`SELECT content FROM memories WHERE id = ? AND platform = ? AND chat_id = ?`,
		id, platform, chatID,
	).Scan(&content)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM memories WHERE id = ? AND platform = ? AND chat_id = ?`,
		id, platform, chatID,
	)
	if err != nil {
		return "", false, err
	}
	n, err := res.RowsAffected()
	return content, n > 0, err
}

// ClearMemories deletes all persistent memories for one chat and returns the count removed.
func (s *Store) ClearMemories(ctx context.Context, platform, chatID string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM memories WHERE platform = ? AND chat_id = ?`, platform, chatID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// AllMemories returns all persistent memories across shared IM platforms (excluding chat-isolated desktop chats) ordered by ID.
func (s *Store) AllMemories(ctx context.Context) ([]Memory, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, content FROM memories WHERE platform <> 'desktop' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Memory
	for rows.Next() {
		var m Memory
		if err := rows.Scan(&m.ID, &m.Content); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// AddGlobalMemory stores a persistent memory shared across IM platforms (excluding desktop) if not already present.
func (s *Store) AddGlobalMemory(ctx context.Context, platform, chatID, content string) (int64, bool, error) {
	var existingID int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM memories WHERE platform <> 'desktop' AND content = ? ORDER BY id LIMIT 1`,
		content,
	).Scan(&existingID)
	if err == nil {
		return existingID, false, nil
	}
	if err != sql.ErrNoRows {
		return 0, false, err
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO memories (platform, chat_id, content, created_at)
		VALUES (?, ?, ?, ?)
	`, platform, chatID, content, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, false, fmt.Errorf("save memory: %w", err)
	}
	id, err := res.LastInsertId()
	return id, true, err
}

// DeleteMemoryByID deletes a single memory by ID across shared IM platforms (excluding desktop) and returns its content if found.
func (s *Store) DeleteMemoryByID(ctx context.Context, id int64) (string, bool, error) {
	var content string
	err := s.db.QueryRowContext(ctx, `SELECT content FROM memories WHERE id = ? AND platform <> 'desktop'`, id).Scan(&content)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM memories WHERE id = ? AND platform <> 'desktop'`, id)
	if err != nil {
		return "", false, err
	}
	n, err := res.RowsAffected()
	return content, n > 0, err
}

// ClearAllMemories deletes all persistent memories across shared IM platforms (excluding desktop) and returns the count removed.
func (s *Store) ClearAllMemories(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM memories WHERE platform <> 'desktop'`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

const maxSavedSessionsPerChat = 20

// SaveSessionHistory records or updates a session in the chat's session history.
// When overwriteTitle is false and an entry already has a non-empty title, the existing title is kept.
func (s *Store) SaveSessionHistory(ctx context.Context, platform, chatID, sessionID, title, model, sandbox string, overwriteTitle bool) (int64, error) {
	if sessionID == "" {
		return 0, nil
	}
	if model == "" {
		model = s.DefaultModel()
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	var id int64
	var existingTitle string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, title FROM sessions WHERE platform = ? AND chat_id = ? AND session_id = ?`,
		platform, chatID, sessionID,
	).Scan(&id, &existingTitle)
	if err == nil {
		finalTitle := existingTitle
		if overwriteTitle && title != "" {
			finalTitle = title
		} else if finalTitle == "" {
			finalTitle = title
		}
		_, err = s.db.ExecContext(ctx,
			`UPDATE sessions SET title = ?, model = ?, sandbox = ?, updated_at = ? WHERE id = ?`,
			finalTitle, model, sandbox, nowStr, id,
		)
		return id, err
	}
	if err != sql.ErrNoRows {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO sessions (platform, chat_id, session_id, title, model, sandbox, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, platform, chatID, sessionID, title, model, sandbox, nowStr)
	if err != nil {
		return 0, fmt.Errorf("save session history: %w", err)
	}
	id, err = res.LastInsertId()
	if err != nil {
		return 0, err
	}
	// Keep only the most recent maxSavedSessionsPerChat entries per chat.
	_, _ = s.db.ExecContext(ctx, `
		DELETE FROM sessions
		WHERE platform = ? AND chat_id = ? AND id NOT IN (
			SELECT id FROM sessions WHERE platform = ? AND chat_id = ?
			ORDER BY updated_at DESC, id DESC LIMIT ?
		)
	`, platform, chatID, platform, chatID, maxSavedSessionsPerChat)
	return id, nil
}

// Sessions lists saved sessions for one chat, most recently active first.
func (s *Store) Sessions(ctx context.Context, platform, chatID string) ([]SavedSession, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, platform, chat_id, session_id, title, model, sandbox, updated_at FROM sessions WHERE platform = ? AND chat_id = ? ORDER BY updated_at DESC, id DESC`,
		platform, chatID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SavedSession
	for rows.Next() {
		var item SavedSession
		var rawTime string
		if err := rows.Scan(&item.ID, &item.Platform, &item.ChatID, &item.SessionID, &item.Title, &item.Model, &item.Sandbox, &rawTime); err != nil {
			return nil, err
		}
		if t, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
			item.UpdatedAt = t
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// AllSessions lists saved sessions across all platforms/chats deduplicated by session_id
// (keeping the most recently active entry for each Codex session), up to maxSavedSessionsPerChat.
func (s *Store) AllSessions(ctx context.Context) ([]SavedSession, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, platform, chat_id, session_id, title, model, sandbox, updated_at FROM sessions ORDER BY updated_at DESC, id DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SavedSession
	seen := make(map[string]int) // session_id -> index in out
	for rows.Next() {
		var item SavedSession
		var rawTime string
		if err := rows.Scan(&item.ID, &item.Platform, &item.ChatID, &item.SessionID, &item.Title, &item.Model, &item.Sandbox, &rawTime); err != nil {
			return nil, err
		}
		if t, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
			item.UpdatedAt = t
		}
		if idx, exists := seen[item.SessionID]; exists {
			if out[idx].Title == "" && item.Title != "" {
				out[idx].Title = item.Title
			}
			continue
		}
		if len(out) >= maxSavedSessionsPerChat {
			continue
		}
		seen[item.SessionID] = len(out)
		out = append(out, item)
	}
	return out, rows.Err()
}

// SessionByID loads one saved session belonging to the given chat.
func (s *Store) SessionByID(ctx context.Context, platform, chatID string, id int64) (SavedSession, bool, error) {
	var item SavedSession
	var rawTime string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, platform, chat_id, session_id, title, model, sandbox, updated_at FROM sessions WHERE id = ? AND platform = ? AND chat_id = ?`,
		id, platform, chatID,
	).Scan(&item.ID, &item.Platform, &item.ChatID, &item.SessionID, &item.Title, &item.Model, &item.Sandbox, &rawTime)
	if err == sql.ErrNoRows {
		return SavedSession{}, false, nil
	}
	if err != nil {
		return SavedSession{}, false, err
	}
	if t, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
		item.UpdatedAt = t
	}
	return item, true, nil
}

// SessionByIDAny loads one saved session by ID regardless of originating platform/chat,
// enabling cross-platform session handoff between Telegram and Discord.
func (s *Store) SessionByIDAny(ctx context.Context, id int64) (SavedSession, bool, error) {
	var item SavedSession
	var rawTime string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, platform, chat_id, session_id, title, model, sandbox, updated_at FROM sessions WHERE id = ?`,
		id,
	).Scan(&item.ID, &item.Platform, &item.ChatID, &item.SessionID, &item.Title, &item.Model, &item.Sandbox, &rawTime)
	if err == sql.ErrNoRows {
		return SavedSession{}, false, nil
	}
	if err != nil {
		return SavedSession{}, false, err
	}
	if t, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
		item.UpdatedAt = t
	}
	return item, true, nil
}

// ActivateSession switches a chat's active session, model, and sandbox to a saved session.
func (s *Store) ActivateSession(ctx context.Context, platform, chatID string, saved SavedSession) error {
	chat, _ := s.Chat(ctx, platform, chatID)
	if err := s.upsert(ctx, platform, chatID, saved.SessionID, saved.Model, saved.Sandbox, chat.LastUsage, chat.IsGroup); err != nil {
		return err
	}
	if !chat.IsGroup {
		_, _ = s.SaveSessionHistory(ctx, platform, chatID, saved.SessionID, saved.Title, saved.Model, saved.Sandbox, false)
	}
	return nil
}

// DeleteSavedSession deletes one saved session for a chat and returns its session_id if deleted.
func (s *Store) DeleteSavedSession(ctx context.Context, platform, chatID string, id int64) (string, bool, error) {
	var sessionID string
	err := s.db.QueryRowContext(ctx,
		`SELECT session_id FROM sessions WHERE id = ? AND platform = ? AND chat_id = ?`,
		id, platform, chatID,
	).Scan(&sessionID)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM sessions WHERE id = ? AND platform = ? AND chat_id = ?`,
		id, platform, chatID,
	)
	if err != nil {
		return "", false, err
	}
	n, err := res.RowsAffected()
	return sessionID, n > 0, err
}

// DeleteSavedSessionByID deletes a saved session by ID across platforms (removing all history
// entries sharing that session_id and detaching any other chat pointing to it).
func (s *Store) DeleteSavedSessionByID(ctx context.Context, id int64) (string, bool, error) {
	var sessionID string
	err := s.db.QueryRowContext(ctx, `SELECT session_id FROM sessions WHERE id = ?`, id).Scan(&sessionID)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE session_id = ?`, sessionID)
	if err != nil {
		return "", false, err
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM chat_turns WHERE session_id = ?`, sessionID)
	_, _ = s.db.ExecContext(ctx, `UPDATE chats SET session_id = '', sandbox = '', last_usage = '' WHERE session_id = ?`, sessionID)
	n, err := res.RowsAffected()
	return sessionID, n > 0, err
}

// KnownChats returns previously active private (non-group) chat IDs on a platform ordered by most recent update.
func (s *Store) KnownChats(ctx context.Context, platform string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT chat_id FROM chats WHERE platform = ? AND is_group = 0 ORDER BY updated_at DESC`,
		platform,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if IsPlatformGroupChatID(platform, id) || s.isRegisteredGroup(platform, id) {
			continue
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Store) queryTasks(ctx context.Context, clause string, args ...any) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, platform, chat_id, user_id, spec, prompt, summary, next_run, paused, script, mode, target_platform, target_chat_id, target_thread_id, target_label, target_goals FROM tasks `+clause,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		var t Task
		var next string
		var paused int
		var rawGoals string
		if err := rows.Scan(
			&t.ID, &t.Platform, &t.ChatID, &t.UserID, &t.Spec, &t.Prompt, &t.Summary,
			&next, &paused, &t.Script, &t.Mode, &t.TargetPlatform, &t.TargetChatID, &t.TargetThreadID, &t.TargetLabel, &rawGoals,
		); err != nil {
			return nil, err
		}
		t.Paused = paused != 0
		t.Mode = NormalizeTaskMode(t.Mode)
		t.TargetGoals = UnmarshalTaskGoals(rawGoals)
		t.NextRun, err = time.Parse(runLayout, next)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// AddBgTask inserts a new background task record and returns its assigned ID.
func (s *Store) AddBgTask(ctx context.Context, t BgTask) (int64, error) {
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	status := strings.TrimSpace(t.Status)
	if status == "" {
		status = "running"
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO bg_tasks (platform, chat_id, user_id, reply_to_msg_id, session_id, model, sandbox, prompt, summary, status, last_activity, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, t.Platform, t.ChatID, t.UserID, t.ReplyToMsgID, t.SessionID, t.Model, t.Sandbox, t.Prompt, t.Summary, status, t.LastActivity, nowStr, nowStr)
	if err != nil {
		return 0, fmt.Errorf("save bg task: %w", err)
	}
	return res.LastInsertId()
}

// UpdateBgTaskSession persists the live session ID, model, and sandbox for a background task.
func (s *Store) UpdateBgTaskSession(ctx context.Context, id int64, sessionID, model, sandbox string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE bg_tasks SET session_id = ?, model = ?, sandbox = ?, updated_at = ? WHERE id = ?
	`, strings.TrimSpace(sessionID), strings.TrimSpace(model), strings.TrimSpace(sandbox), time.Now().UTC().Format(time.RFC3339Nano), id)
	return err
}

// UpdateBgTaskActivity updates the last observed tool activity for a background task.
func (s *Store) UpdateBgTaskActivity(ctx context.Context, id int64, activity string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE bg_tasks SET last_activity = ?, updated_at = ? WHERE id = ?
	`, strings.TrimSpace(activity), time.Now().UTC().Format(time.RFC3339Nano), id)
	return err
}

// UpdateBgTaskStatus updates the lifecycle status (and optional last activity summary) of a background task.
func (s *Store) UpdateBgTaskStatus(ctx context.Context, id int64, status, activity string) error {
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if strings.TrimSpace(activity) != "" {
		_, err := s.db.ExecContext(ctx, `
			UPDATE bg_tasks SET status = ?, last_activity = ?, updated_at = ? WHERE id = ?
		`, strings.TrimSpace(status), strings.TrimSpace(activity), nowStr, id)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE bg_tasks SET status = ?, updated_at = ? WHERE id = ?
	`, strings.TrimSpace(status), nowStr, id)
	return err
}

// UpdateBgTaskPromptAndStatus moves an existing background task back into a new run with an updated prompt.
func (s *Store) UpdateBgTaskPromptAndStatus(ctx context.Context, id int64, prompt, replyToMsgID, status, activity string) error {
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
		UPDATE bg_tasks SET prompt = ?, reply_to_msg_id = CASE WHEN ? != '' THEN ? ELSE reply_to_msg_id END, status = ?, last_activity = ?, updated_at = ? WHERE id = ?
	`, prompt, replyToMsgID, replyToMsgID, strings.TrimSpace(status), strings.TrimSpace(activity), nowStr, id)
	return err
}

// BgTaskByID loads a single background task by ID.
func (s *Store) BgTaskByID(ctx context.Context, id int64) (BgTask, bool, error) {
	items, err := s.queryBgTasks(ctx, `WHERE id = ?`, id)
	if err != nil || len(items) == 0 {
		return BgTask{}, false, err
	}
	return items[0], true, nil
}

// BgTasksByChat lists recent background tasks for one chat, newest first.
func (s *Store) BgTasksByChat(ctx context.Context, platform, chatID string, limit int) ([]BgTask, error) {
	if limit <= 0 {
		limit = 10
	}
	return s.queryBgTasks(ctx, `WHERE platform = ? AND chat_id = ? ORDER BY CASE WHEN status = 'running' THEN 0 ELSE 1 END, id DESC LIMIT ?`, platform, chatID, limit)
}

// RunningBgTasks returns all background tasks still marked as "running" (used on startup crash recovery).
func (s *Store) RunningBgTasks(ctx context.Context) ([]BgTask, error) {
	return s.queryBgTasks(ctx, `WHERE status = 'running' ORDER BY id ASC`)
}

func (s *Store) queryBgTasks(ctx context.Context, clause string, args ...any) ([]BgTask, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, platform, chat_id, user_id, reply_to_msg_id, session_id, model, sandbox, prompt, summary, status, last_activity, created_at, updated_at FROM bg_tasks `+clause,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BgTask
	for rows.Next() {
		var t BgTask
		var createdRaw, updatedRaw string
		if err := rows.Scan(
			&t.ID, &t.Platform, &t.ChatID, &t.UserID, &t.ReplyToMsgID,
			&t.SessionID, &t.Model, &t.Sandbox, &t.Prompt, &t.Summary,
			&t.Status, &t.LastActivity, &createdRaw, &updatedRaw,
		); err != nil {
			return nil, err
		}
		if ts, parseErr := time.Parse(time.RFC3339Nano, createdRaw); parseErr == nil {
			t.CreatedAt = ts
		}
		if ts, parseErr := time.Parse(time.RFC3339Nano, updatedRaw); parseErr == nil {
			t.UpdatedAt = ts
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

const (
	maxTurnsPerSession = 200
	maxAuditEntries    = 3000
)

// PutPreset inserts or updates a custom role/mode preset.
func (s *Store) PutPreset(ctx context.Context, p CustomPreset) error {
	name := strings.ToLower(strings.TrimSpace(p.Name))
	title := strings.TrimSpace(p.Title)
	prompt := strings.TrimSpace(p.Prompt)
	if name == "" || prompt == "" {
		return fmt.Errorf("preset name and prompt are required")
	}
	if title == "" {
		title = name
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO presets (name, title, prompt, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET
			title = excluded.title,
			prompt = excluded.prompt,
			updated_at = excluded.updated_at
	`, name, title, prompt, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// Presets lists all custom presets ordered by name.
func (s *Store) Presets(ctx context.Context) ([]CustomPreset, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, title, prompt, updated_at FROM presets ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CustomPreset
	for rows.Next() {
		var p CustomPreset
		var rawTime string
		if err := rows.Scan(&p.Name, &p.Title, &p.Prompt, &rawTime); err != nil {
			return nil, err
		}
		if ts, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
			p.UpdatedAt = ts
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PresetByName loads one custom preset by name.
func (s *Store) PresetByName(ctx context.Context, name string) (CustomPreset, bool, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return CustomPreset{}, false, nil
	}
	var p CustomPreset
	var rawTime string
	err := s.db.QueryRowContext(ctx, `SELECT name, title, prompt, updated_at FROM presets WHERE name = ?`, name).
		Scan(&p.Name, &p.Title, &p.Prompt, &rawTime)
	if err == sql.ErrNoRows {
		return CustomPreset{}, false, nil
	}
	if err != nil {
		return CustomPreset{}, false, err
	}
	if ts, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
		p.UpdatedAt = ts
	}
	return p, true, nil
}

// DeletePreset deletes a custom preset by name.
func (s *Store) DeletePreset(ctx context.Context, name string) (bool, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM presets WHERE name = ?`, name)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// PutProject inserts or updates a registered project workspace alias.
func (s *Store) PutProject(ctx context.Context, p Project) error {
	name := strings.ToLower(strings.TrimSpace(p.Name))
	path := strings.TrimSpace(p.Path)
	mode := strings.ToLower(strings.TrimSpace(p.Mode))
	if name == "" || path == "" || (mode != "ro" && mode != "rw") {
		return fmt.Errorf("invalid project definition")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO projects (name, path, mode, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET
			path = excluded.path,
			mode = excluded.mode,
			updated_at = excluded.updated_at
	`, name, path, mode, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// Projects lists all registered projects ordered by name.
func (s *Store) Projects(ctx context.Context) ([]Project, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, path, mode, updated_at FROM projects ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		var p Project
		var rawTime string
		if err := rows.Scan(&p.Name, &p.Path, &p.Mode, &rawTime); err != nil {
			return nil, err
		}
		if ts, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
			p.UpdatedAt = ts
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ProjectByName loads one registered project by alias.
func (s *Store) ProjectByName(ctx context.Context, name string) (Project, bool, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return Project{}, false, nil
	}
	var p Project
	var rawTime string
	err := s.db.QueryRowContext(ctx, `SELECT name, path, mode, updated_at FROM projects WHERE name = ?`, name).
		Scan(&p.Name, &p.Path, &p.Mode, &rawTime)
	if err == sql.ErrNoRows {
		return Project{}, false, nil
	}
	if err != nil {
		return Project{}, false, err
	}
	if ts, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
		p.UpdatedAt = ts
	}
	return p, true, nil
}

// DeleteProject removes a registered project alias.
func (s *Store) DeleteProject(ctx context.Context, name string) (bool, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM projects WHERE name = ?`, name)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// AddChatTurn appends one redacted conversation turn to chat_turns and trims older turns beyond maxTurnsPerSession.
func (s *Store) AddChatTurn(ctx context.Context, t ChatTurn) error {
	sid := strings.TrimSpace(t.SessionID)
	if sid == "" {
		return nil
	}
	ts := t.CreatedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chat_turns (platform, chat_id, session_id, engine, model, user_prompt, assistant_reply, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, strings.TrimSpace(t.Platform), strings.TrimSpace(t.ChatID), sid, strings.TrimSpace(t.Engine),
		strings.TrimSpace(t.Model), t.UserPrompt, t.AssistantReply, ts.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return err
	}
	_, _ = s.db.ExecContext(ctx, `
		DELETE FROM chat_turns
		WHERE session_id = ? AND id NOT IN (
			SELECT id FROM chat_turns WHERE session_id = ? ORDER BY id DESC LIMIT ?
		)
	`, sid, sid, maxTurnsPerSession)
	return nil
}

// ChatTurnsBySession returns all recorded turns for sessionID in chronological order.
func (s *Store) ChatTurnsBySession(ctx context.Context, sessionID string) ([]ChatTurn, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, platform, chat_id, session_id, engine, model, user_prompt, assistant_reply, created_at FROM chat_turns WHERE session_id = ? ORDER BY id ASC`,
		sessionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatTurn
	for rows.Next() {
		var t ChatTurn
		var rawTime string
		if err := rows.Scan(&t.ID, &t.Platform, &t.ChatID, &t.SessionID, &t.Engine, &t.Model, &t.UserPrompt, &t.AssistantReply, &rawTime); err != nil {
			return nil, err
		}
		if ts, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
			t.CreatedAt = ts
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SessionBySessionID looks up saved session metadata by underlying CLI session_id.
func (s *Store) SessionBySessionID(ctx context.Context, sessionID string) (SavedSession, bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return SavedSession{}, false, nil
	}
	var item SavedSession
	var rawTime string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, platform, chat_id, session_id, title, model, sandbox, updated_at FROM sessions WHERE session_id = ? ORDER BY updated_at DESC LIMIT 1`,
		sessionID,
	).Scan(&item.ID, &item.Platform, &item.ChatID, &item.SessionID, &item.Title, &item.Model, &item.Sandbox, &rawTime)
	if err == sql.ErrNoRows {
		return SavedSession{}, false, nil
	}
	if err != nil {
		return SavedSession{}, false, err
	}
	if ts, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
		item.UpdatedAt = ts
	}
	return item, true, nil
}

// AddAudit records one redacted operational event and prunes old rows beyond maxAuditEntries.
func (s *Store) AddAudit(ctx context.Context, e AuditEntry) error {
	ts := e.CreatedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO audit_logs (platform, chat_id, user_id, session_id, category, action, target, detail, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, strings.TrimSpace(e.Platform), strings.TrimSpace(e.ChatID), strings.TrimSpace(e.UserID),
		strings.TrimSpace(e.SessionID), strings.TrimSpace(e.Category), strings.TrimSpace(e.Action),
		strings.TrimSpace(e.Target), strings.TrimSpace(e.Detail), ts.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return err
	}
	_, _ = s.db.ExecContext(ctx, `
		DELETE FROM audit_logs
		WHERE id NOT IN (SELECT id FROM audit_logs ORDER BY id DESC LIMIT ?)
	`, maxAuditEntries)
	return nil
}

// AuditLogs queries recent audit events (newest first), optionally filtered by category and/or a minimum timestamp.
func (s *Store) AuditLogs(ctx context.Context, category string, since time.Time, limit int) ([]AuditEntry, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 500 {
		limit = 500
	}
	var clauses []string
	var args []any
	if cat := strings.TrimSpace(category); cat != "" {
		clauses = append(clauses, `category = ?`)
		args = append(args, cat)
	}
	if !since.IsZero() {
		clauses = append(clauses, `created_at >= ?`)
		args = append(args, since.UTC().Format(time.RFC3339Nano))
	}
	where := ""
	if len(clauses) > 0 {
		where = "WHERE " + strings.Join(clauses, " AND ") + " "
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, platform, chat_id, user_id, session_id, category, action, target, detail, created_at FROM audit_logs `+where+`ORDER BY id DESC LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var rawTime string
		if err := rows.Scan(&e.ID, &e.Platform, &e.ChatID, &e.UserID, &e.SessionID, &e.Category, &e.Action, &e.Target, &e.Detail, &rawTime); err != nil {
			return nil, err
		}
		if ts, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
			e.CreatedAt = ts
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ScopedDirs returns directory grants scoped to (platform, scopeKey), ordered by path.
func (s *Store) ScopedDirs(ctx context.Context, platform, scopeKey string) ([]Dir, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT path, mode FROM scoped_dirs WHERE platform = ? AND scope_key = ? ORDER BY path`,
		platform, scopeKey,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Dir
	for rows.Next() {
		var d Dir
		if err := rows.Scan(&d.Path, &d.Mode); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// PutScopedDir adds or updates a directory grant for (platform, scopeKey).
func (s *Store) PutScopedDir(ctx context.Context, platform, scopeKey, path, mode string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO scoped_dirs (platform, scope_key, path, mode, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (platform, scope_key, path) DO UPDATE SET mode = excluded.mode
	`, platform, scopeKey, path, mode, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("save scoped dir: %w", err)
	}
	return nil
}

// ReplaceScopedDirs atomically replaces all directory grants for (platform, scopeKey).
func (s *Store) ReplaceScopedDirs(ctx context.Context, platform, scopeKey string, paths []string, mode string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM scoped_dirs WHERE platform = ? AND scope_key = ?`, platform, scopeKey); err != nil {
		return err
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	for _, p := range paths {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO scoped_dirs (platform, scope_key, path, mode, created_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (platform, scope_key, path) DO UPDATE SET mode = excluded.mode
		`, platform, scopeKey, p, mode, nowStr); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteScopedDir removes one scoped directory grant and reports whether it existed.
func (s *Store) DeleteScopedDir(ctx context.Context, platform, scopeKey, path string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM scoped_dirs WHERE platform = ? AND scope_key = ? AND path = ?`, platform, scopeKey, path)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// PutChatContext stores or updates project binding and shared background for one chat.
func (s *Store) PutChatContext(ctx context.Context, cc ChatContext) error {
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chat_contexts (platform, chat_id, project_id, project_name, work_dir, background, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (platform, chat_id) DO UPDATE SET
			project_id = excluded.project_id,
			project_name = excluded.project_name,
			work_dir = excluded.work_dir,
			background = excluded.background,
			updated_at = excluded.updated_at
	`, cc.Platform, cc.ChatID, cc.ProjectID, cc.ProjectName, cc.WorkDir, cc.Background, nowStr)
	return err
}

// ChatContext loads the project binding and shared background for one chat, if configured.
func (s *Store) ChatContext(ctx context.Context, platform, chatID string) (ChatContext, bool, error) {
	var cc ChatContext
	var rawUpdated string
	err := s.db.QueryRowContext(ctx, `
		SELECT platform, chat_id, project_id, project_name, work_dir, background, updated_at
		FROM chat_contexts
		WHERE platform = ? AND chat_id = ?
	`, platform, chatID).Scan(&cc.Platform, &cc.ChatID, &cc.ProjectID, &cc.ProjectName, &cc.WorkDir, &cc.Background, &rawUpdated)
	if err == sql.ErrNoRows {
		return ChatContext{}, false, nil
	}
	if err != nil {
		return ChatContext{}, false, err
	}
	if ts, parseErr := time.Parse(time.RFC3339Nano, rawUpdated); parseErr == nil {
		cc.UpdatedAt = ts
	}
	return cc, true, nil
}

// DeleteChatContext removes the stored project binding for one chat.
func (s *Store) DeleteChatContext(ctx context.Context, platform, chatID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM chat_contexts WHERE platform = ? AND chat_id = ?`, platform, chatID)
	return err
}

// AppendDesktopEvent appends an ordered event to the desktop event log and returns it with its assigned seq_id.
func (s *Store) AppendDesktopEvent(ctx context.Context, chatID, eventType string, payload json.RawMessage) (DesktopEvent, error) {
	now := time.Now().UTC()
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO desktop_events (chat_id, event_type, payload_json, created_at)
		VALUES (?, ?, ?, ?)
	`, chatID, eventType, string(payload), now.Format(time.RFC3339Nano))
	if err != nil {
		return DesktopEvent{}, fmt.Errorf("append desktop event: %w", err)
	}
	seqID, err := res.LastInsertId()
	if err != nil {
		return DesktopEvent{}, err
	}
	return DesktopEvent{
		SeqID:     seqID,
		ChatID:    chatID,
		Type:      eventType,
		Payload:   payload,
		CreatedAt: now,
	}, nil
}

// ListDesktopEvents returns persisted desktop events with seq_id > afterSeq, optionally filtered by chatID.
func (s *Store) ListDesktopEvents(ctx context.Context, afterSeq int64, chatID string, limit int) ([]DesktopEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	var (
		rows *sql.Rows
		err  error
	)
	if strings.TrimSpace(chatID) != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT seq_id, chat_id, event_type, payload_json, created_at
			FROM desktop_events
			WHERE seq_id > ? AND chat_id = ?
			ORDER BY seq_id ASC
			LIMIT ?
		`, afterSeq, strings.TrimSpace(chatID), limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT seq_id, chat_id, event_type, payload_json, created_at
			FROM desktop_events
			WHERE seq_id > ?
			ORDER BY seq_id ASC
			LIMIT ?
		`, afterSeq, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DesktopEvent
	for rows.Next() {
		var (
			ev         DesktopEvent
			rawPayload string
			rawTime    string
		)
		if err := rows.Scan(&ev.SeqID, &ev.ChatID, &ev.Type, &rawPayload, &rawTime); err != nil {
			return nil, err
		}
		ev.Payload = json.RawMessage(rawPayload)
		if ts, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
			ev.CreatedAt = ts
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// LatestDesktopSeq returns the highest persisted desktop event seq_id (0 when empty).
func (s *Store) LatestDesktopSeq(ctx context.Context) (int64, error) {
	var seq sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(seq_id) FROM desktop_events`).Scan(&seq); err != nil {
		return 0, err
	}
	if !seq.Valid {
		return 0, nil
	}
	return seq.Int64, nil
}

// ClaimDesktopIdempotency atomically records an idempotency key and returns true on first use,
// or false when the same key was already processed (preventing duplicate button/message execution).
func (s *Store) ClaimDesktopIdempotency(ctx context.Context, key, chatID string) (bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return true, nil
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO desktop_idempotency (idem_key, chat_id, created_at)
		VALUES (?, ?, ?)
	`, key, chatID, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
