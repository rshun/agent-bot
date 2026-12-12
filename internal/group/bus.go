// Package group implements a SQLite-WAL backed local shared message bus and
// turn-taking coordinator so multiple isolated agent-bot instances (Grok, Codex,
// Antigravity) can converse with each other in Telegram groups and Discord channels
// despite Telegram's bot-to-bot visibility restriction.
package group

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	ModeRoundtable = "roundtable"
	ModeMention    = "mention"

	DefaultMaxTurns = 4
	MinMaxTurns     = 1
	MaxMaxTurns     = 12

	DefaultLeaseDuration  = 90 * time.Second
	DefaultPeerStaleAfter = 2 * time.Minute
)

var reAtHandle = regexp.MustCompile(`(?i)@([a-z0-9_.-]{2,64})`)

// PeerInfo identifies one agent-bot engine instance participating in group chats.
type PeerInfo struct {
	AgentID     string
	DisplayName string
	BotUsername string
	BotUserID   string
	UpdatedAt   time.Time
}

// RoomState holds the configuration and live turn-taking state of one group chat.
type RoomState struct {
	Platform      string
	ChatID        string
	Enabled       bool
	Mode          string
	MaxTurns      int
	TurnCount     int
	StopEpoch     int64
	ActiveSpeaker string
	LeaseUntil    time.Time
	RoundForceAll bool
}

// Message is one human or agent utterance recorded on the shared group timeline.
type Message struct {
	ID         int64
	Platform   string
	ChatID     string
	ExtMsgID   string
	SenderType string // "user" or "agent"
	SenderID   string
	SenderName string
	Content    string
	Mentions   []string
	CreatedAt  time.Time
}

// ClaimedTurn is returned when an agent wins the speaking lease for the next turn in a group.
type ClaimedTurn struct {
	Room       RoomState
	Peers      []PeerInfo
	Delta      []Message
	LatestID   int64
	LeaseToken string
}

// Bus coordinates group messages, peer discovery, speaking leases, and turn budgets.
type Bus struct {
	db             *sql.DB
	dir            string
	PeerStaleAfter time.Duration
	Now            func() time.Time
}

// Open opens or initializes the shared SQLite WAL group bus inside dir.
func Open(dir string) (*Bus, error) {
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	if cleanDir == "" || cleanDir == "." {
		return nil, errors.New("group bus directory is empty")
	}
	if err := os.MkdirAll(cleanDir, 0o770); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(cleanDir, "group.db")
	dsn := "file:" + dbPath + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	b := &Bus{
		db:             db,
		dir:            cleanDir,
		PeerStaleAfter: DefaultPeerStaleAfter,
	}
	if err := b.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	// Best-effort group read/write permissions so sibling service users in a shared unix group can access WAL files.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(dbPath+suffix, 0o660)
	}
	return b, nil
}

// Close closes the underlying SQLite connection.
func (b *Bus) Close() error {
	if b == nil || b.db == nil {
		return nil
	}
	return b.db.Close()
}

// Dir returns the filesystem directory backing this group bus.
func (b *Bus) Dir() string {
	if b == nil {
		return ""
	}
	return b.dir
}

// KnownChatIDs returns all group/guild chat IDs ever recorded in group_rooms or group_peers,
// keyed by platform name, regardless of whether a room is currently enabled or paused.
func (b *Bus) KnownChatIDs(ctx context.Context) (map[string][]string, error) {
	if b == nil || b.db == nil {
		return nil, nil
	}
	return queryKnownGroupChatIDs(ctx, b.db)
}

// KnownRoomChatIDs reads all group/guild chat IDs recorded in an existing group.db inside dir
// without creating directories or files when group.db does not exist yet.
func KnownRoomChatIDs(ctx context.Context, dir string) (map[string][]string, error) {
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	if cleanDir == "" || cleanDir == "." {
		return nil, nil
	}
	dbPath := filepath.Join(cleanDir, "group.db")
	info, err := os.Stat(dbPath)
	if err != nil || info.IsDir() {
		return nil, nil
	}
	dsn := "file:" + dbPath + "?_pragma=busy_timeout(3000)&_pragma=query_only(ON)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	return queryKnownGroupChatIDs(ctx, db)
}

func queryKnownGroupChatIDs(ctx context.Context, db *sql.DB) (map[string][]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT DISTINCT platform, chat_id FROM (
			SELECT platform, chat_id FROM group_rooms
			UNION
			SELECT platform, chat_id FROM group_peers WHERE chat_id <> '*' AND chat_id <> ''
		)
		WHERE platform <> '' AND chat_id <> ''
		ORDER BY platform, chat_id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string][]string)
	for rows.Next() {
		var plat, chatID string
		if err := rows.Scan(&plat, &chatID); err != nil {
			return nil, err
		}
		out[plat] = append(out[plat], chatID)
	}
	return out, rows.Err()
}

func (b *Bus) now() time.Time {
	if b != nil && b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Bus) staleCutoffMS() int64 {
	win := DefaultPeerStaleAfter
	if b != nil && b.PeerStaleAfter > 0 {
		win = b.PeerStaleAfter
	}
	return b.now().Add(-win).UnixMilli()
}

func (b *Bus) migrate() error {
	_, err := b.db.Exec(`
		CREATE TABLE IF NOT EXISTS group_rooms (
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 0,
			mode TEXT NOT NULL DEFAULT 'roundtable',
			max_turns INTEGER NOT NULL DEFAULT 4,
			turn_count INTEGER NOT NULL DEFAULT 0,
			stop_epoch INTEGER NOT NULL DEFAULT 0,
			active_speaker TEXT NOT NULL DEFAULT '',
			lease_token TEXT NOT NULL DEFAULT '',
			lease_until_ms INTEGER NOT NULL DEFAULT 0,
			round_force_all INTEGER NOT NULL DEFAULT 0,
			updated_ms INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (platform, chat_id)
		);
		CREATE TABLE IF NOT EXISTS group_peers (
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			agent_id TEXT NOT NULL,
			display_name TEXT NOT NULL DEFAULT '',
			bot_username TEXT NOT NULL DEFAULT '',
			bot_user_id TEXT NOT NULL DEFAULT '',
			updated_ms INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (platform, chat_id, agent_id)
		);
		CREATE TABLE IF NOT EXISTS group_messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			ext_msg_id TEXT NOT NULL DEFAULT '',
			sender_type TEXT NOT NULL,
			sender_id TEXT NOT NULL,
			sender_name TEXT NOT NULL DEFAULT '',
			content TEXT NOT NULL,
			mentions_json TEXT NOT NULL DEFAULT '[]',
			created_ms INTEGER NOT NULL
		);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_group_messages_ext
			ON group_messages (platform, chat_id, ext_msg_id)
			WHERE ext_msg_id <> '';
		CREATE INDEX IF NOT EXISTS idx_group_messages_room_id
			ON group_messages (platform, chat_id, id);
		CREATE TABLE IF NOT EXISTS group_cursors (
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			agent_id TEXT NOT NULL,
			last_seen_id INTEGER NOT NULL DEFAULT 0,
			last_replied_id INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (platform, chat_id, agent_id)
		);
		CREATE TABLE IF NOT EXISTS group_cmd_claims (
			platform TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			ext_msg_id TEXT NOT NULL,
			agent_id TEXT NOT NULL,
			created_ms INTEGER NOT NULL,
			PRIMARY KEY (platform, chat_id, ext_msg_id)
		);
	`)
	return err
}

func normalizeMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case ModeMention, "at":
		return ModeMention
	default:
		return ModeRoundtable
	}
}

func clampMaxTurns(n int) int {
	if n <= 0 {
		return DefaultMaxTurns
	}
	if n < MinMaxTurns {
		return MinMaxTurns
	}
	if n > MaxMaxTurns {
		return MaxMaxTurns
	}
	return n
}

// txConn wraps a single *sql.Conn inside an explicit BEGIN IMMEDIATE transaction.
type txConn struct {
	conn *sql.Conn
	ctx  context.Context
}

func (t *txConn) Exec(query string, args ...any) (sql.Result, error) {
	return t.conn.ExecContext(t.ctx, query, args...)
}

func (t *txConn) Query(query string, args ...any) (*sql.Rows, error) {
	return t.conn.QueryContext(t.ctx, query, args...)
}

func (t *txConn) QueryRow(query string, args ...any) *sql.Row {
	return t.conn.QueryRowContext(t.ctx, query, args...)
}

// RegisterPeer records or refreshes an agent's presence in a specific group room
// (or globally under chat_id = "*" when chatID is empty).
func (b *Bus) RegisterPeer(ctx context.Context, platform, chatID string, peer PeerInfo) error {
	agentID := strings.ToLower(strings.TrimSpace(peer.AgentID))
	if platform == "" || agentID == "" {
		return nil
	}
	if chatID == "" {
		chatID = "*"
	}
	display := strings.TrimSpace(peer.DisplayName)
	if display == "" {
		display = agentID
	}
	username := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(peer.BotUsername)), "@")
	nowMS := b.now().UnixMilli()
	_, err := b.db.ExecContext(ctx, `
		INSERT INTO group_peers (platform, chat_id, agent_id, display_name, bot_username, bot_user_id, updated_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (platform, chat_id, agent_id) DO UPDATE SET
			display_name = excluded.display_name,
			bot_username = CASE WHEN excluded.bot_username <> '' THEN excluded.bot_username ELSE group_peers.bot_username END,
			bot_user_id  = CASE WHEN excluded.bot_user_id <> '' THEN excluded.bot_user_id ELSE group_peers.bot_user_id END,
			updated_ms   = excluded.updated_ms
	`, platform, chatID, agentID, display, username, strings.TrimSpace(peer.BotUserID), nowMS)
	return err
}

// UnregisterPeer removes an agent from a specific group room so it stops participating in future turns.
func (b *Bus) UnregisterPeer(ctx context.Context, platform, chatID, agentID string) error {
	agentID = strings.ToLower(strings.TrimSpace(agentID))
	if b == nil || b.db == nil || platform == "" || chatID == "" || agentID == "" {
		return nil
	}
	_, err := b.db.ExecContext(ctx, `
		DELETE FROM group_peers WHERE platform = ? AND chat_id = ? AND agent_id = ?
	`, platform, chatID, agentID)
	return err
}

// RoomState loads the current room state without creating a new row when missing.
func (b *Bus) RoomState(ctx context.Context, platform, chatID string) (RoomState, bool, error) {
	if b == nil || b.db == nil {
		return RoomState{}, false, nil
	}
	var (
		st    RoomState
		found bool
	)
	err := b.withRawTx(ctx, func(tx *txConn) error {
		loaded, err := b.loadRoomTx(tx, platform, chatID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		st = loaded
		found = true
		return nil
	})
	return st, found, err
}

// Heartbeat refreshes all rooms where this agent is already registered plus the global "*" slot.
func (b *Bus) Heartbeat(ctx context.Context, platform string, peer PeerInfo) error {
	if err := b.RegisterPeer(ctx, platform, "*", peer); err != nil {
		return err
	}
	agentID := strings.ToLower(strings.TrimSpace(peer.AgentID))
	if platform == "" || agentID == "" {
		return nil
	}
	nowMS := b.now().UnixMilli()
	_, err := b.db.ExecContext(ctx, `
		UPDATE group_peers
		SET updated_ms = ?,
		    display_name = CASE WHEN ? <> '' THEN ? ELSE display_name END,
		    bot_username = CASE WHEN ? <> '' THEN ? ELSE bot_username END
		WHERE platform = ? AND agent_id = ?
	`, nowMS, strings.TrimSpace(peer.DisplayName), strings.TrimSpace(peer.DisplayName),
		strings.TrimPrefix(strings.ToLower(strings.TrimSpace(peer.BotUsername)), "@"),
		strings.TrimPrefix(strings.ToLower(strings.TrimSpace(peer.BotUsername)), "@"),
		platform, agentID)
	return err
}

// EnsureRoom loads a group's state, creating a default row if missing.
// When defaultEnabled is true (e.g. pre-authorized via ALLOWED_GROUP_IDS), a newly created room starts enabled.
func (b *Bus) EnsureRoom(ctx context.Context, platform, chatID string, defaultEnabled bool, defaultMode string, defaultMaxTurns int) (RoomState, error) {
	var st RoomState
	err := b.withRawTx(ctx, func(tx *txConn) error {
		var err error
		st, err = b.ensureRoomTx(tx, platform, chatID, defaultEnabled, defaultMode, defaultMaxTurns)
		return err
	})
	return st, err
}

func (b *Bus) withRawTx(ctx context.Context, fn func(*txConn) error) error {
	conn, err := b.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	if err := fn(&txConn{conn: conn, ctx: ctx}); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

func (b *Bus) ensureRoomTx(tx *txConn, platform, chatID string, defaultEnabled bool, defaultMode string, defaultMaxTurns int) (RoomState, error) {
	mode := normalizeMode(defaultMode)
	maxTurns := clampMaxTurns(defaultMaxTurns)
	en := 0
	if defaultEnabled {
		en = 1
	}
	nowMS := b.now().UnixMilli()
	if _, err := tx.Exec(`
		INSERT INTO group_rooms (platform, chat_id, enabled, mode, max_turns, updated_ms)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (platform, chat_id) DO NOTHING
	`, platform, chatID, en, mode, maxTurns, nowMS); err != nil {
		return RoomState{}, err
	}
	return b.loadRoomTx(tx, platform, chatID)
}

func (b *Bus) loadRoomTx(tx *txConn, platform, chatID string) (RoomState, error) {
	var (
		en, forceAll int
		leaseMS      int64
		st           RoomState
	)
	st.Platform = platform
	st.ChatID = chatID
	err := tx.QueryRow(`
		SELECT enabled, mode, max_turns, turn_count, stop_epoch, active_speaker, lease_until_ms, round_force_all
		FROM group_rooms
		WHERE platform = ? AND chat_id = ?
	`, platform, chatID).Scan(&en, &st.Mode, &st.MaxTurns, &st.TurnCount, &st.StopEpoch, &st.ActiveSpeaker, &leaseMS, &forceAll)
	if err != nil {
		return RoomState{}, err
	}
	st.Enabled = en != 0
	st.Mode = normalizeMode(st.Mode)
	st.MaxTurns = clampMaxTurns(st.MaxTurns)
	st.RoundForceAll = forceAll != 0
	if leaseMS > 0 {
		st.LeaseUntil = time.UnixMilli(leaseMS)
	}
	return st, nil
}

// SetRoomEnabled turns multi-agent group chat on or off for a room.
func (b *Bus) SetRoomEnabled(ctx context.Context, platform, chatID string, enabled bool, defaultMode string, defaultMaxTurns int) (RoomState, error) {
	var st RoomState
	err := b.withRawTx(ctx, func(tx *txConn) error {
		if _, err := b.ensureRoomTx(tx, platform, chatID, enabled, defaultMode, defaultMaxTurns); err != nil {
			return err
		}
		en := 0
		if enabled {
			en = 1
		}
		if _, err := tx.Exec(`
			UPDATE group_rooms
			SET enabled = ?, active_speaker = '', lease_token = '', lease_until_ms = 0, updated_ms = ?
			WHERE platform = ? AND chat_id = ?
		`, en, b.now().UnixMilli(), platform, chatID); err != nil {
			return err
		}
		var err error
		st, err = b.loadRoomTx(tx, platform, chatID)
		return err
	})
	return st, err
}

// SetRoomMode switches a group between "roundtable" and "mention" modes.
func (b *Bus) SetRoomMode(ctx context.Context, platform, chatID, mode string, defaultMaxTurns int) (RoomState, error) {
	var st RoomState
	err := b.withRawTx(ctx, func(tx *txConn) error {
		if _, err := b.ensureRoomTx(tx, platform, chatID, false, mode, defaultMaxTurns); err != nil {
			return err
		}
		norm := normalizeMode(mode)
		if _, err := tx.Exec(`
			UPDATE group_rooms SET mode = ?, updated_ms = ? WHERE platform = ? AND chat_id = ?
		`, norm, b.now().UnixMilli(), platform, chatID); err != nil {
			return err
		}
		var err error
		st, err = b.loadRoomTx(tx, platform, chatID)
		return err
	})
	return st, err
}

// SetRoomMaxTurns configures the maximum automatic agent turns per human message.
func (b *Bus) SetRoomMaxTurns(ctx context.Context, platform, chatID string, maxTurns int) (RoomState, error) {
	var st RoomState
	err := b.withRawTx(ctx, func(tx *txConn) error {
		if _, err := b.ensureRoomTx(tx, platform, chatID, false, ModeRoundtable, maxTurns); err != nil {
			return err
		}
		clamped := clampMaxTurns(maxTurns)
		if _, err := tx.Exec(`
			UPDATE group_rooms SET max_turns = ?, updated_ms = ? WHERE platform = ? AND chat_id = ?
		`, clamped, b.now().UnixMilli(), platform, chatID); err != nil {
			return err
		}
		var err error
		st, err = b.loadRoomTx(tx, platform, chatID)
		return err
	})
	return st, err
}

// ExtendBudget grants extra agent relay turns for the ongoing topic (e.g. "/group continue 3").
func (b *Bus) ExtendBudget(ctx context.Context, platform, chatID string, extra int) (RoomState, error) {
	if extra < 1 {
		extra = 3
	}
	if extra > MaxMaxTurns {
		extra = MaxMaxTurns
	}
	var st RoomState
	err := b.withRawTx(ctx, func(tx *txConn) error {
		cur, err := b.ensureRoomTx(tx, platform, chatID, false, ModeRoundtable, DefaultMaxTurns)
		if err != nil {
			return err
		}
		newMax := cur.MaxTurns
		if extra > newMax {
			newMax = extra
		}
		newCount := newMax - extra
		if newCount < 0 {
			newCount = 0
		}
		// Insert a lightweight synthetic continuation marker from user so agents may take another round cleanly.
		nowMS := b.now().UnixMilli()
		if _, err := tx.Exec(`
			INSERT INTO group_messages (platform, chat_id, ext_msg_id, sender_type, sender_id, sender_name, content, mentions_json, created_ms)
			VALUES (?, ?, '', 'user', 'system', '主持人', '（请各位继续深入讨论或补充不同观点；若已达成共识无新内容请回复 [[NO_REPLY]]）', '[]', ?)
		`, platform, chatID, nowMS); err != nil {
			return err
		}
		if _, err := tx.Exec(`
			UPDATE group_rooms
			SET max_turns = ?, turn_count = ?, round_force_all = 1, updated_ms = ?
			WHERE platform = ? AND chat_id = ?
		`, newMax, newCount, nowMS, platform, chatID); err != nil {
			return err
		}
		st, err = b.loadRoomTx(tx, platform, chatID)
		return err
	})
	return st, err
}

// StopRoom increments stop_epoch, releases any active lease, and exhausts the current turn budget
// so all peer instances immediately halt ongoing and pending group turns.
func (b *Bus) StopRoom(ctx context.Context, platform, chatID string) (RoomState, bool, error) {
	var (
		st      RoomState
		hadWork bool
	)
	err := b.withRawTx(ctx, func(tx *txConn) error {
		cur, err := b.ensureRoomTx(tx, platform, chatID, false, ModeRoundtable, DefaultMaxTurns)
		if err != nil {
			return err
		}
		nowMS := b.now().UnixMilli()
		hadWork = (cur.ActiveSpeaker != "" && cur.LeaseUntil.UnixMilli() > nowMS) || (cur.Enabled && cur.TurnCount < cur.MaxTurns)
		if _, err := tx.Exec(`
			UPDATE group_rooms
			SET stop_epoch = stop_epoch + 1,
			    turn_count = max_turns,
			    active_speaker = '',
			    lease_token = '',
			    lease_until_ms = 0,
			    round_force_all = 0,
			    updated_ms = ?
			WHERE platform = ? AND chat_id = ?
		`, nowMS, platform, chatID); err != nil {
			return err
		}
		st, err = b.loadRoomTx(tx, platform, chatID)
		return err
	})
	return st, hadWork, err
}

// ClaimCommandOnce ensures a shared slash command broadcast to all bots in a group (e.g. /group, /stop, /discuss)
// is answered by only one bot instance for a given platform message ID.
func (b *Bus) ClaimCommandOnce(ctx context.Context, platform, chatID, extMsgID, agentID string) (bool, error) {
	extMsgID = strings.TrimSpace(extMsgID)
	if extMsgID == "" {
		return true, nil
	}
	res, err := b.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO group_cmd_claims (platform, chat_id, ext_msg_id, agent_id, created_ms)
		VALUES (?, ?, ?, ?, ?)
	`, platform, chatID, extMsgID, strings.ToLower(strings.TrimSpace(agentID)), b.now().UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// RoomPeers returns the active agent peers known in this groupchat, ordered deterministically by AgentID.
func (b *Bus) RoomPeers(ctx context.Context, platform, chatID string) ([]PeerInfo, error) {
	var peers []PeerInfo
	err := b.withRawTx(ctx, func(tx *txConn) error {
		var err error
		peers, err = b.loadPeersTx(tx, platform, chatID)
		return err
	})
	return peers, err
}

func (b *Bus) loadPeersTx(tx *txConn, platform, chatID string) ([]PeerInfo, error) {
	cutoff := b.staleCutoffMS()
	rows, err := tx.Query(`
		SELECT agent_id, display_name, bot_username, bot_user_id, updated_ms
		FROM group_peers
		WHERE platform = ? AND chat_id = ? AND updated_ms >= ?
		ORDER BY agent_id ASC
	`, platform, chatID, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var peers []PeerInfo
	for rows.Next() {
		var p PeerInfo
		var ms int64
		if err := rows.Scan(&p.AgentID, &p.DisplayName, &p.BotUsername, &p.BotUserID, &ms); err != nil {
			return nil, err
		}
		p.UpdatedAt = time.UnixMilli(ms)
		peers = append(peers, p)
	}
	return peers, rows.Err()
}

// ListEnabledRooms returns all currently enabled rooms where this agent is registered (or any enabled room).
func (b *Bus) ListEnabledRooms(ctx context.Context) ([]RoomState, error) {
	rows, err := b.db.QueryContext(ctx, `
		SELECT platform, chat_id, enabled, mode, max_turns, turn_count, stop_epoch, active_speaker, lease_until_ms, round_force_all
		FROM group_rooms
		WHERE enabled = 1
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []RoomState
	for rows.Next() {
		var (
			en, force int
			leaseMS   int64
			st        RoomState
		)
		if err := rows.Scan(&st.Platform, &st.ChatID, &en, &st.Mode, &st.MaxTurns, &st.TurnCount, &st.StopEpoch, &st.ActiveSpeaker, &leaseMS, &force); err != nil {
			return nil, err
		}
		st.Enabled = en != 0
		st.Mode = normalizeMode(st.Mode)
		st.MaxTurns = clampMaxTurns(st.MaxTurns)
		st.RoundForceAll = force != 0
		if leaseMS > 0 {
			st.LeaseUntil = time.UnixMilli(leaseMS)
		}
		list = append(list, st)
	}
	return list, rows.Err()
}

// RecordUserMessage idempotently appends a human message to the group timeline and resets the per-message turn counter.
// If another bot instance already inserted the same extMsgID without a voice transcript and content is now richer,
// RecordUserMessage updates the stored content in place.
func (b *Bus) RecordUserMessage(ctx context.Context, platform, chatID, extMsgID, userID, senderName, content string, mentions []string, forceDiscuss bool) (Message, bool, error) {
	content = strings.TrimSpace(content)
	extMsgID = strings.TrimSpace(extMsgID)
	senderName = strings.TrimSpace(senderName)
	if senderName == "" {
		senderName = "User"
	}
	mentions = normalizeMentions(content, mentions)
	mentionsRaw, _ := json.Marshal(mentions)
	nowMS := b.now().UnixMilli()

	var (
		out      Message
		inserted bool
	)
	err := b.withRawTx(ctx, func(tx *txConn) error {
		if _, err := b.ensureRoomTx(tx, platform, chatID, false, ModeRoundtable, DefaultMaxTurns); err != nil {
			return err
		}
		if extMsgID != "" {
			var existingID int64
			var existingContent, existingMentionsRaw string
			err := tx.QueryRow(`
				SELECT id, content, mentions_json FROM group_messages
				WHERE platform = ? AND chat_id = ? AND ext_msg_id = ?
			`, platform, chatID, extMsgID).Scan(&existingID, &existingContent, &existingMentionsRaw)
			if err == nil {
				var existingMentions []string
				_ = json.Unmarshal([]byte(existingMentionsRaw), &existingMentions)
				mergedMentions := normalizeMentions(existingContent, append(append([]string(nil), existingMentions...), mentions...))

				// Upgrade placeholder/empty text (e.g. voice transcript) or merge per-bot @mention metadata.
				if content != "" && (existingContent == "" || (strings.HasPrefix(existingContent, "（语音消息") && !strings.HasPrefix(content, "（语音消息"))) {
					mergedMentions = normalizeMentions(content, append(mergedMentions, mentions...))
					mBytes, _ := json.Marshal(mergedMentions)
					_, _ = tx.Exec(`
						UPDATE group_messages SET content = ?, mentions_json = ? WHERE id = ?
					`, content, string(mBytes), existingID)
					existingContent = content
				} else if len(mergedMentions) > len(existingMentions) {
					mBytes, _ := json.Marshal(mergedMentions)
					_, _ = tx.Exec(`
						UPDATE group_messages SET mentions_json = ? WHERE id = ?
					`, string(mBytes), existingID)
				}
				if forceDiscuss {
					_, _ = tx.Exec(`UPDATE group_rooms SET round_force_all = 1 WHERE platform = ? AND chat_id = ?`, platform, chatID)
				}
				out = Message{
					ID:         existingID,
					Platform:   platform,
					ChatID:     chatID,
					ExtMsgID:   extMsgID,
					SenderType: "user",
					SenderID:   userID,
					SenderName: senderName,
					Content:    existingContent,
					Mentions:   mergedMentions,
					CreatedAt:  time.UnixMilli(nowMS),
				}
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		res, err := tx.Exec(`
			INSERT INTO group_messages (platform, chat_id, ext_msg_id, sender_type, sender_id, sender_name, content, mentions_json, created_ms)
			VALUES (?, ?, ?, 'user', ?, ?, ?, ?, ?)
		`, platform, chatID, extMsgID, userID, senderName, content, string(mentionsRaw), nowMS)
		if err != nil {
			return err
		}
		msgID, err := res.LastInsertId()
		if err != nil {
			return err
		}
		forceInt := 0
		if forceDiscuss {
			forceInt = 1
		}
		if _, err := tx.Exec(`
			UPDATE group_rooms
			SET turn_count = 0, round_force_all = ?, updated_ms = ?
			WHERE platform = ? AND chat_id = ?
		`, forceInt, nowMS, platform, chatID); err != nil {
			return err
		}
		inserted = true
		out = Message{
			ID:         msgID,
			Platform:   platform,
			ChatID:     chatID,
			ExtMsgID:   extMsgID,
			SenderType: "user",
			SenderID:   userID,
			SenderName: senderName,
			Content:    content,
			Mentions:   mentions,
			CreatedAt:  time.UnixMilli(nowMS),
		}
		return nil
	})
	return out, inserted, err
}

// TryAcquireTurn evaluates whether agentID should speak next in (platform, chatID) and, if so,
// atomically acquires the room's exclusive speaking lease and returns the unread message delta.
func (b *Bus) TryAcquireTurn(ctx context.Context, platform, chatID, agentID string, leaseDur time.Duration) (*ClaimedTurn, error) {
	agentID = strings.ToLower(strings.TrimSpace(agentID))
	if agentID == "" {
		return nil, nil
	}
	if leaseDur <= 0 {
		leaseDur = DefaultLeaseDuration
	}

	var claimed *ClaimedTurn
	err := b.withRawTx(ctx, func(tx *txConn) error {
		room, err := b.loadRoomTx(tx, platform, chatID)
		if errors.Is(err, sql.ErrNoRows) || !room.Enabled {
			return nil
		}
		if err != nil {
			return err
		}
		if room.TurnCount >= room.MaxTurns {
			return nil
		}
		nowMS := b.now().UnixMilli()
		if room.ActiveSpeaker != "" && room.LeaseUntil.UnixMilli() > nowMS && room.ActiveSpeaker != agentID {
			return nil
		}

		// Load latest message and most recent human message in this room.
		latest, ok, err := loadLatestMessageTx(tx, platform, chatID)
		if err != nil || !ok {
			return err
		}
		// Never reply to one's own message.
		if latest.SenderType == "agent" && strings.EqualFold(latest.SenderID, agentID) {
			return nil
		}
		// Wait if a voice message is still being transcribed by a peer (very brief window < 8s).
		if latest.SenderType == "user" && latest.Content == "" {
			return nil
		}

		lastUserMsg, hasUser, err := loadLastUserMessageTx(tx, platform, chatID)
		if err != nil || !hasUser {
			return err
		}
		lastUserID := lastUserMsg.ID

		lastSeenID, lastRepliedID, err := loadCursorTx(tx, platform, chatID, agentID)
		if err != nil {
			return err
		}
		if lastRepliedID >= latest.ID {
			return nil
		}

		peers, err := b.loadPeersTx(tx, platform, chatID)
		if err != nil {
			return err
		}
		if !containsPeer(peers, agentID) {
			peers = append(peers, PeerInfo{AgentID: agentID, DisplayName: agentID, UpdatedAt: b.now()})
			sort.Slice(peers, func(i, j int) bool { return peers[i].AgentID < peers[j].AgentID })
		}

		latestTargets := resolveMentionedAgents(latest, peers)
		userTargets := resolveMentionedAgents(lastUserMsg, peers)
		if len(latestTargets) > 0 {
			if !containsString(latestTargets, agentID) {
				return nil
			}
			// Deterministic ordering among co-mentioned agents: wait if an earlier mentioned peer hasn't evaluated latest.ID yet.
			for _, otherID := range latestTargets {
				if otherID == agentID {
					break
				}
				_, otherReplied, cErr := loadCursorTx(tx, platform, chatID, otherID)
				if cErr == nil && otherReplied < latest.ID {
					return nil
				}
			}
		} else if !room.RoundForceAll && len(userTargets) > 0 {
			// When the user's latest message explicitly @mentioned specific bot(s), restrict this round
			// strictly to those mentioned bot(s) even in roundtable mode (unless an agent reply above
			// actively @mentioned another peer in latestTargets to hand off the baton).
			if !containsString(userTargets, agentID) || lastRepliedID >= lastUserID {
				return nil
			}
			for _, otherID := range userTargets {
				if otherID == agentID {
					break
				}
				_, otherReplied, cErr := loadCursorTx(tx, platform, chatID, otherID)
				if cErr == nil && otherReplied < lastUserID {
					return nil
				}
			}
		} else {
			if room.Mode == ModeMention && !room.RoundForceAll {
				return nil
			}
			// Roundtable mode: each active peer speaks at most once per human message unless explicitly @mentioned later.
			spokeThisRound, sErr := hasSpokenSinceTx(tx, platform, chatID, agentID, lastUserID)
			if sErr != nil {
				return sErr
			}
			if spokeThisRound {
				return nil
			}
			// Deterministic turn order: let lower-ordered active peers take their turn on this round first.
			for _, p := range peers {
				if p.AgentID == agentID {
					break
				}
				otherSpoke, _ := hasSpokenSinceTx(tx, platform, chatID, p.AgentID, lastUserID)
				if otherSpoke {
					continue
				}
				_, otherReplied, _ := loadCursorTx(tx, platform, chatID, p.AgentID)
				if otherReplied < latest.ID {
					return nil
				}
			}
		}

		// Acquire lease!
		token := randomHexToken(8)
		leaseUntilMS := nowMS + leaseDur.Milliseconds()
		if _, err := tx.Exec(`
			UPDATE group_rooms
			SET active_speaker = ?, lease_token = ?, lease_until_ms = ?, updated_ms = ?
			WHERE platform = ? AND chat_id = ?
		`, agentID, token, leaseUntilMS, nowMS, platform, chatID); err != nil {
			return err
		}
		room.ActiveSpeaker = agentID
		room.LeaseUntil = time.UnixMilli(leaseUntilMS)

		// Fetch unread delta since lastSeenID (cap initial catch-up at last 20 messages so old history doesn't flood a new joiner).
		delta, err := loadDeltaMessagesTx(tx, platform, chatID, lastSeenID, latest.ID, 20)
		if err != nil {
			return err
		}
		claimed = &ClaimedTurn{
			Room:       room,
			Peers:      peers,
			Delta:      delta,
			LatestID:   latest.ID,
			LeaseToken: token,
		}
		return nil
	})
	return claimed, err
}

// RenewLease extends an active speaking lease and returns the room's current StopEpoch.
// If ok is false, the lease was lost or cancelled via /stop.
func (b *Bus) RenewLease(ctx context.Context, platform, chatID, agentID, leaseToken string, leaseDur time.Duration) (int64, bool, error) {
	if leaseDur <= 0 {
		leaseDur = DefaultLeaseDuration
	}
	var (
		epoch int64
		ok    bool
	)
	err := b.withRawTx(ctx, func(tx *txConn) error {
		var curSpeaker, curToken string
		err := tx.QueryRow(`
			SELECT stop_epoch, active_speaker, lease_token
			FROM group_rooms
			WHERE platform = ? AND chat_id = ?
		`, platform, chatID).Scan(&epoch, &curSpeaker, &curToken)
		if err != nil {
			return err
		}
		if !strings.EqualFold(curSpeaker, agentID) || curToken != leaseToken {
			return nil
		}
		until := b.now().Add(leaseDur).UnixMilli()
		if _, err := tx.Exec(`
			UPDATE group_rooms SET lease_until_ms = ?, updated_ms = ? WHERE platform = ? AND chat_id = ?
		`, until, b.now().UnixMilli(), platform, chatID); err != nil {
			return err
		}
		ok = true
		return nil
	})
	return epoch, ok, err
}

// CompleteTurn records an agent's reply (or silent pass when replyText is empty), advances cursors
// and turn_count, and releases the speaking lease.
func (b *Bus) CompleteTurn(ctx context.Context, platform, chatID, agentID, leaseToken string, seenThroughID int64, senderName, replyText string, mentions []string) (*Message, RoomState, error) {
	agentID = strings.ToLower(strings.TrimSpace(agentID))
	replyText = strings.TrimSpace(replyText)
	senderName = strings.TrimSpace(senderName)
	if senderName == "" {
		senderName = agentID
	}

	var (
		outMsg *Message
		st     RoomState
	)
	err := b.withRawTx(ctx, func(tx *txConn) error {
		nowMS := b.now().UnixMilli()
		cursorID := seenThroughID

		if replyText != "" {
			normMentions := normalizeMentions(replyText, mentions)
			mRaw, _ := json.Marshal(normMentions)
			res, err := tx.Exec(`
				INSERT INTO group_messages (platform, chat_id, ext_msg_id, sender_type, sender_id, sender_name, content, mentions_json, created_ms)
				VALUES (?, ?, '', 'agent', ?, ?, ?, ?, ?)
			`, platform, chatID, agentID, senderName, replyText, string(mRaw), nowMS)
			if err != nil {
				return err
			}
			msgID, err := res.LastInsertId()
			if err != nil {
				return err
			}
			cursorID = msgID
			outMsg = &Message{
				ID:         msgID,
				Platform:   platform,
				ChatID:     chatID,
				SenderType: "agent",
				SenderID:   agentID,
				SenderName: senderName,
				Content:    replyText,
				Mentions:   normMentions,
				CreatedAt:  time.UnixMilli(nowMS),
			}
			if _, err := tx.Exec(`
				UPDATE group_rooms
				SET turn_count = turn_count + 1,
				    active_speaker = CASE WHEN lease_token = ? THEN '' ELSE active_speaker END,
				    lease_token = CASE WHEN lease_token = ? THEN '' ELSE lease_token END,
				    lease_until_ms = CASE WHEN lease_token = ? THEN 0 ELSE lease_until_ms END,
				    updated_ms = ?
				WHERE platform = ? AND chat_id = ?
			`, leaseToken, leaseToken, leaseToken, nowMS, platform, chatID); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(`
				UPDATE group_rooms
				SET active_speaker = CASE WHEN lease_token = ? THEN '' ELSE active_speaker END,
				    lease_token = CASE WHEN lease_token = ? THEN '' ELSE lease_token END,
				    lease_until_ms = CASE WHEN lease_token = ? THEN 0 ELSE lease_until_ms END,
				    updated_ms = ?
				WHERE platform = ? AND chat_id = ?
			`, leaseToken, leaseToken, leaseToken, nowMS, platform, chatID); err != nil {
				return err
			}
		}

		if cursorID > 0 {
			if _, err := tx.Exec(`
				INSERT INTO group_cursors (platform, chat_id, agent_id, last_seen_id, last_replied_id)
				VALUES (?, ?, ?, ?, ?)
				ON CONFLICT (platform, chat_id, agent_id) DO UPDATE SET
					last_seen_id    = MAX(group_cursors.last_seen_id, excluded.last_seen_id),
					last_replied_id = MAX(group_cursors.last_replied_id, excluded.last_replied_id)
			`, platform, chatID, agentID, cursorID, cursorID); err != nil {
				return err
			}
		}

		var err error
		st, err = b.loadRoomTx(tx, platform, chatID)
		return err
	})
	return outMsg, st, err
}

// ResetRoomHistory clears cursors and timeline messages for a group (e.g. on /reset or /new in a group).
func (b *Bus) ResetRoomHistory(ctx context.Context, platform, chatID string) error {
	return b.withRawTx(ctx, func(tx *txConn) error {
		if _, err := tx.Exec(`DELETE FROM group_messages WHERE platform = ? AND chat_id = ?`, platform, chatID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM group_cursors WHERE platform = ? AND chat_id = ?`, platform, chatID); err != nil {
			return err
		}
		_, err := tx.Exec(`
			UPDATE group_rooms
			SET turn_count = 0, active_speaker = '', lease_token = '', lease_until_ms = 0, round_force_all = 0, updated_ms = ?
			WHERE platform = ? AND chat_id = ?
		`, b.now().UnixMilli(), platform, chatID)
		return err
	})
}

func loadLatestMessageTx(tx *txConn, platform, chatID string) (Message, bool, error) {
	var (
		m    Message
		mRaw string
		ms   int64
	)
	err := tx.QueryRow(`
		SELECT id, ext_msg_id, sender_type, sender_id, sender_name, content, mentions_json, created_ms
		FROM group_messages
		WHERE platform = ? AND chat_id = ?
		ORDER BY id DESC LIMIT 1
	`, platform, chatID).Scan(&m.ID, &m.ExtMsgID, &m.SenderType, &m.SenderID, &m.SenderName, &m.Content, &mRaw, &ms)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, false, nil
	}
	if err != nil {
		return Message{}, false, err
	}
	m.Platform = platform
	m.ChatID = chatID
	m.CreatedAt = time.UnixMilli(ms)
	_ = json.Unmarshal([]byte(mRaw), &m.Mentions)
	return m, true, nil
}

func loadLastUserMessageTx(tx *txConn, platform, chatID string) (Message, bool, error) {
	var (
		m    Message
		mRaw string
		ms   int64
	)
	err := tx.QueryRow(`
		SELECT id, ext_msg_id, sender_type, sender_id, sender_name, content, mentions_json, created_ms
		FROM group_messages
		WHERE platform = ? AND chat_id = ? AND sender_type = 'user'
		ORDER BY id DESC LIMIT 1
	`, platform, chatID).Scan(&m.ID, &m.ExtMsgID, &m.SenderType, &m.SenderID, &m.SenderName, &m.Content, &mRaw, &ms)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, false, nil
	}
	if err != nil {
		return Message{}, false, err
	}
	m.Platform = platform
	m.ChatID = chatID
	m.CreatedAt = time.UnixMilli(ms)
	_ = json.Unmarshal([]byte(mRaw), &m.Mentions)
	return m, true, nil
}

func loadCursorTx(tx *txConn, platform, chatID, agentID string) (lastSeen, lastReplied int64, err error) {
	err = tx.QueryRow(`
		SELECT last_seen_id, last_replied_id FROM group_cursors
		WHERE platform = ? AND chat_id = ? AND agent_id = ?
	`, platform, chatID, agentID).Scan(&lastSeen, &lastReplied)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	return lastSeen, lastReplied, err
}

func hasSpokenSinceTx(tx *txConn, platform, chatID, agentID string, sinceID int64) (bool, error) {
	var count int
	err := tx.QueryRow(`
		SELECT COUNT(1) FROM group_messages
		WHERE platform = ? AND chat_id = ? AND id > ? AND sender_type = 'agent' AND sender_id = ?
	`, platform, chatID, sinceID, agentID).Scan(&count)
	return count > 0, err
}

func loadDeltaMessagesTx(tx *txConn, platform, chatID string, afterID, upToID int64, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := tx.Query(`
		SELECT id, ext_msg_id, sender_type, sender_id, sender_name, content, mentions_json, created_ms
		FROM (
			SELECT id, ext_msg_id, sender_type, sender_id, sender_name, content, mentions_json, created_ms
			FROM group_messages
			WHERE platform = ? AND chat_id = ? AND id > ? AND id <= ?
			ORDER BY id DESC
			LIMIT ?
		)
		ORDER BY id ASC
	`, platform, chatID, afterID, upToID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var mRaw string
		var ms int64
		if err := rows.Scan(&m.ID, &m.ExtMsgID, &m.SenderType, &m.SenderID, &m.SenderName, &m.Content, &mRaw, &ms); err != nil {
			return nil, err
		}
		m.Platform = platform
		m.ChatID = chatID
		m.CreatedAt = time.UnixMilli(ms)
		_ = json.Unmarshal([]byte(mRaw), &m.Mentions)
		out = append(out, m)
	}
	return out, rows.Err()
}

// ExtractMentions scans text for @handles (lowercased, without leading @).
func ExtractMentions(text string) []string {
	matches := reAtHandle.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	var out []string
	seen := make(map[string]bool, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		tok := strings.ToLower(strings.Trim(m[1], "._-"))
		if tok != "" && !seen[tok] {
			seen[tok] = true
			out = append(out, tok)
		}
	}
	return out
}

func normalizeMentions(content string, explicit []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(s string) {
		clean := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "@")
		if clean != "" && !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	for _, e := range explicit {
		add(e)
	}
	for _, e := range ExtractMentions(content) {
		add(e)
	}
	return out
}

func resolveMentionedAgents(msg Message, peers []PeerInfo) []string {
	if len(msg.Mentions) == 0 {
		return nil
	}
	var matched []string
	seen := make(map[string]bool)
	for _, tok := range msg.Mentions {
		tok = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(tok), "@"))
		if tok == "" {
			continue
		}
		for _, p := range peers {
			if msg.SenderType == "agent" && strings.EqualFold(msg.SenderID, p.AgentID) {
				continue
			}
			if matchesPeerToken(p, tok) && !seen[p.AgentID] {
				seen[p.AgentID] = true
				matched = append(matched, p.AgentID)
			}
		}
	}
	sort.Strings(matched)
	return matched
}

func matchesPeerToken(p PeerInfo, tok string) bool {
	if tok == strings.ToLower(p.AgentID) {
		return true
	}
	if p.BotUsername != "" && tok == strings.ToLower(p.BotUsername) {
		return true
	}
	if p.BotUserID != "" && tok == strings.ToLower(p.BotUserID) {
		return true
	}
	if p.DisplayName != "" && tok == strings.ToLower(p.DisplayName) {
		return true
	}
	if p.AgentID == "antigravity" && tok == "agy" {
		return true
	}
	if p.AgentID == "opencode" && tok == "oc" {
		return true
	}
	if p.AgentID == "codex" && tok == "chatgpt" {
		return true
	}
	return false
}

func containsPeer(peers []PeerInfo, agentID string) bool {
	for _, p := range peers {
		if strings.EqualFold(p.AgentID, agentID) {
			return true
		}
	}
	return false
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if strings.EqualFold(s, target) {
			return true
		}
	}
	return false
}

func randomHexToken(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
