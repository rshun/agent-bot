// Package desktop implements a local HTTP + WebSocket platform adapter for the Mayflower
// multi-bot desktop workbench. V1 binds strictly to loopback (127.0.0.1 / localhost / ::1)
// with Bearer token and Origin validation while using standard WebSocket + HTTP framing
// so V2 remote servers can reuse the exact same protocol.
package desktop

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rshun/agent-bot/internal/group"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/store"
)

const (
	// ProtocolVersion identifies the wire contract spoken by this desktop adapter.
	ProtocolVersion = "mayflower/v1"

	// MaxFileBytes is the maximum file size accepted or sent over the local desktop adapter (50 MiB).
	MaxFileBytes = 50 << 20

	// DefaultUserID is used when V1 runs in local single-user mode without an explicit user ID.
	DefaultUserID = "local-user"

	maxJSONBodyBytes = 2 << 20
	wsWriteWait      = 10 * time.Second
	wsPongWait       = 60 * time.Second
	wsPingPeriod     = 25 * time.Second
)

// Handler is the inbound message callback matching core.Service.Handle.
type Handler func(ctx context.Context, in platform.Inbound, out platform.Replier)

// BotMeta describes this agent-bot instance to desktop clients.
type BotMeta struct {
	Protocol        string `json:"protocol"`
	AgentID         string `json:"agent_id"`
	DisplayName     string `json:"display_name"`
	BotHandle       string `json:"bot_handle"`
	Engine          string `json:"engine"`
	Version         string `json:"version"`
	GroupBusEnabled bool   `json:"group_bus_enabled"`
	LatestSeq       int64  `json:"latest_seq"`
}

// ContextSyncRequest updates a chat/requirement's bound project context and group settings.
type ContextSyncRequest struct {
	ProjectID     string   `json:"project_id"`
	ProjectName   string   `json:"project_name"`
	WorkDir       string   `json:"work_dir"`
	Background    string   `json:"background"`
	WriteDirs     []string `json:"write_dirs"`
	IsGroup       bool     `json:"is_group"`
	GroupMember   *bool    `json:"group_member,omitempty"`
	GroupEnabled  *bool    `json:"group_enabled,omitempty"`
	GroupMode     string   `json:"group_mode,omitempty"`
	GroupMaxTurns int      `json:"group_max_turns,omitempty"`
}

// ContextSyncResponse is returned after syncing a chat's context and group state.
type ContextSyncResponse struct {
	Context   store.ChatContext `json:"context"`
	WriteDirs []string          `json:"write_dirs"`
	Room      *group.RoomState  `json:"room,omitempty"`
}

// UpgradeCheckInfo reports current and latest versions for both agent-bot and its backend CLI.
type UpgradeCheckInfo struct {
	BotCurrent     string `json:"bot_current"`
	BotLatest      string `json:"bot_latest,omitempty"`
	BotUpdateReady bool   `json:"bot_update_available"`
	BotWritable    bool   `json:"bot_writable"`
	BotIsDev       bool   `json:"bot_is_dev"`
	BotTargetPath  string `json:"bot_target_path,omitempty"`
	BotReleaseURL  string `json:"bot_release_url,omitempty"`
	BotWriteHint   string `json:"bot_write_hint,omitempty"`
	BotError       string `json:"bot_error,omitempty"`
	CLIDisplay     string `json:"cli_display"`
	CLISupported   bool   `json:"cli_supported"`
	CLICurrent     string `json:"cli_current,omitempty"`
	CLILatest      string `json:"cli_latest,omitempty"`
	CLIUpdateReady bool   `json:"cli_update_available"`
	CLIWritable    bool   `json:"cli_writable"`
	CLIPath        string `json:"cli_path,omitempty"`
	CLIWriteHint   string `json:"cli_write_hint,omitempty"`
	CLIError       string `json:"cli_error,omitempty"`
	AutoUpgrade    bool   `json:"auto_upgrade"`
	AutoClock      string `json:"auto_clock,omitempty"`
}

// UpgradeRunRequest specifies which components to upgrade via the desktop API.
type UpgradeRunRequest struct {
	Target      string `json:"target,omitempty"`
	ExpectedTag string `json:"expected_tag,omitempty"`
}

// UpgradeRunInfo reports the outcome of a triggered upgrade.
type UpgradeRunInfo struct {
	Target     string `json:"target"`
	BotChanged bool   `json:"bot_changed"`
	BotOldVer  string `json:"bot_old_version,omitempty"`
	BotNewVer  string `json:"bot_new_version,omitempty"`
	CLIChanged bool   `json:"cli_changed"`
	CLIOldVer  string `json:"cli_old_version,omitempty"`
	CLINewVer  string `json:"cli_new_version,omitempty"`
	Restarting bool   `json:"restarting"`
	Summary    string `json:"summary"`
}

// Options configures a Desktop Adapter instance.
type Options struct {
	ListenAddr     string
	Token          string
	AllowedOrigins []string
	DefaultUserID  string
	Store          *store.Store
	AttachmentDir  string
	Meta           BotMeta
	OnCancel       func(ctx context.Context, chatID string, isGroup bool) bool
	OnSyncContext  func(ctx context.Context, chatID string, req ContextSyncRequest) (ContextSyncResponse, error)
	OnGetContext   func(ctx context.Context, chatID string) (ContextSyncResponse, error)
	OnShutdown     func()
	OnRestart      func() error
	OnCheckUpgrade func(ctx context.Context) (UpgradeCheckInfo, error)
	OnRunUpgrade   func(ctx context.Context, req UpgradeRunRequest) (UpgradeRunInfo, func(), error)
}

// ProjectFileRef references a file inside a bound project workspace using portable relative paths.
type ProjectFileRef struct {
	ProjectID string `json:"project_id"`
	RelPath   string `json:"rel_path"`
}

// AttachmentMeta describes one stored temporary chat attachment.
type AttachmentMeta struct {
	ID         string          `json:"attachment_id"`
	Name       string          `json:"name"`
	MIME       string          `json:"mime"`
	Size       int64           `json:"size"`
	SHA256     string          `json:"sha256"`
	IsImage    bool            `json:"is_image"`
	URL        string          `json:"url"`
	ProjectRef *ProjectFileRef `json:"project_ref,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
}

// ButtonDTO is the wire representation of an interactive inline button.
type ButtonDTO struct {
	Label   string `json:"label"`
	Command string `json:"command"`
	Style   string `json:"style"`
}

// EventEnvelope is pushed over WebSocket and returned from HTTP catch-up queries.
type EventEnvelope struct {
	SeqID     int64           `json:"seq_id"`
	ChatID    string          `json:"chat_id,omitempty"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
}

// InboundRequest is sent by desktop clients over HTTP POST /api/v1/messages or WS send_message.
type InboundRequest struct {
	ChatID            string           `json:"chat_id"`
	MessageID         string           `json:"message_id"`
	IdempotencyKey    string           `json:"idempotency_key,omitempty"`
	UserID            string           `json:"user_id,omitempty"`
	SenderName        string           `json:"sender_name,omitempty"`
	IsGroup           bool             `json:"is_group"`
	Text              string           `json:"text"`
	ReplyToText       string           `json:"reply_to_text,omitempty"`
	Mentions          []string         `json:"mentions,omitempty"`
	DirectBotCallback bool             `json:"direct_bot_callback,omitempty"`
	AttachmentIDs     []string         `json:"attachment_ids,omitempty"`
	ProjectFiles      []ProjectFileRef `json:"project_files,omitempty"`
}

// ValidateLoopbackAddr verifies that addr binds strictly to a loopback host (127.0.0.1, localhost, or ::1).
func ValidateLoopbackAddr(addr string) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return errors.New("desktop listen address is empty")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("desktop listen address must be host:port (got %q): %w", addr, err)
	}
	if port == "" {
		return fmt.Errorf("desktop listen address missing port: %q", addr)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("V1 desktop adapter only allows loopback addresses (127.0.0.1, ::1, localhost), got %q", host)
	}
	return nil
}

// Bot implements the Mayflower desktop channel over local HTTP + WebSocket.
type Bot struct {
	listenAddr     string
	token          string
	allowedOrigins []string
	defaultUserID  string
	store          *store.Store
	attachmentDir  string
	meta           BotMeta

	onCancel       func(ctx context.Context, chatID string, isGroup bool) bool
	onSyncContext  func(ctx context.Context, chatID string, req ContextSyncRequest) (ContextSyncResponse, error)
	onGetContext   func(ctx context.Context, chatID string) (ContextSyncResponse, error)
	onShutdown     func()
	onRestart      func() error
	onCheckUpgrade func(ctx context.Context) (UpgradeCheckInfo, error)
	onRunUpgrade   func(ctx context.Context, req UpgradeRunRequest) (UpgradeRunInfo, func(), error)

	mu        sync.RWMutex
	handler   Handler
	clients   map[*wsClient]struct{}
	upgrader  websocket.Upgrader
	memSeq    int64
	memEvents []EventEnvelope
	memIdem   map[string]struct{}

	listenerMu sync.Mutex
	boundAddr  string
}

type wsClient struct {
	conn       *websocket.Conn
	send       chan []byte
	done       chan struct{}
	writerDone chan struct{}
	stopOnce   sync.Once
	closeOnce  sync.Once
}

func (c *wsClient) stop() {
	c.stopOnce.Do(func() {
		close(c.done)
	})
}

func (c *wsClient) close() {
	c.stop()
	c.closeOnce.Do(func() {
		_ = c.conn.Close()
	})
}

// New constructs a validated Desktop Bot adapter.
func New(opts Options) (*Bot, error) {
	if err := ValidateLoopbackAddr(opts.ListenAddr); err != nil {
		return nil, err
	}
	token := strings.TrimSpace(opts.Token)
	if token == "" {
		return nil, errors.New("DESKTOP_TOKEN is required when DESKTOP_LISTEN is set")
	}
	userID := strings.TrimSpace(opts.DefaultUserID)
	if userID == "" {
		userID = DefaultUserID
	}
	meta := opts.Meta
	meta.Protocol = ProtocolVersion
	if meta.BotHandle == "" {
		meta.BotHandle = strings.ToLower(strings.TrimSpace(meta.AgentID))
	}
	if opts.AttachmentDir != "" {
		if err := os.MkdirAll(opts.AttachmentDir, 0o750); err != nil {
			return nil, fmt.Errorf("create desktop attachment dir: %w", err)
		}
	}
	b := &Bot{
		listenAddr:     strings.TrimSpace(opts.ListenAddr),
		token:          token,
		allowedOrigins: opts.AllowedOrigins,
		defaultUserID:  userID,
		store:          opts.Store,
		attachmentDir:  strings.TrimSpace(opts.AttachmentDir),
		meta:           meta,
		onCancel:       opts.OnCancel,
		onSyncContext:  opts.OnSyncContext,
		onGetContext:   opts.OnGetContext,
		onShutdown:     opts.OnShutdown,
		onRestart:      opts.OnRestart,
		onCheckUpgrade: opts.OnCheckUpgrade,
		onRunUpgrade:   opts.OnRunUpgrade,
		clients:        make(map[*wsClient]struct{}),
		memIdem:        make(map[string]struct{}),
	}
	b.upgrader = websocket.Upgrader{
		ReadBufferSize:  8192,
		WriteBufferSize: 8192,
		CheckOrigin:     b.isOriginAllowed,
	}
	return b, nil
}

// ListenAddr returns the actual bound address once Run has started, or the configured address.
func (b *Bot) ListenAddr() string {
	b.listenerMu.Lock()
	defer b.listenerMu.Unlock()
	if b.boundAddr != "" {
		return b.boundAddr
	}
	return b.listenAddr
}

// Username returns the canonical desktop bot handle used for @mentions and peer discovery.
func (b *Bot) Username() string {
	return b.meta.BotHandle
}

// UserID returns the canonical desktop bot agent identifier.
func (b *Bot) UserID() string {
	return b.meta.AgentID
}

// ProgressPolicy disables throttling so desktop clients receive instant eager progress updates.
func (b *Bot) ProgressPolicy() (bool, time.Duration) {
	return true, 0
}

// FileLimit returns the maximum file size supported by the local desktop adapter.
func (b *Bot) FileLimit() int64 {
	return MaxFileBytes
}

// Handler returns the HTTP handler for this adapter (useful for tests and custom embedding).
func (b *Bot) HTTPHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", b.handleHealth)
	mux.HandleFunc("/api/v1/meta", b.requireAuth(b.handleMeta))
	mux.HandleFunc("/api/v1/events", b.requireAuth(b.handleEvents))
	mux.HandleFunc("/api/v1/messages", b.requireAuth(b.handleMessages))
	mux.HandleFunc("/api/v1/attachments", b.requireAuth(b.handleUploadAttachment))
	mux.HandleFunc("/api/v1/attachments/", b.requireAuth(b.handleGetAttachment))
	mux.HandleFunc("/api/v1/chats/", b.requireAuth(b.handleChatRoutes))
	mux.HandleFunc("/api/v1/lifecycle/shutdown", b.requireAuth(b.handleLifecycleShutdown))
	mux.HandleFunc("/api/v1/lifecycle/restart", b.requireAuth(b.handleLifecycleRestart))
	mux.HandleFunc("/api/v1/upgrade/check", b.requireAuth(b.handleUpgradeCheck))
	mux.HandleFunc("/api/v1/upgrade/run", b.requireAuth(b.handleUpgradeRun))
	mux.HandleFunc("/api/v1/ws", b.handleWS)
	return b.corsMiddleware(mux)
}

// SetHandler sets the inbound message handler (normally called by Run).
func (b *Bot) SetHandler(h Handler) {
	b.mu.Lock()
	b.handler = h
	b.mu.Unlock()
}

// Run starts the local HTTP + WebSocket server until ctx is cancelled.
func (b *Bot) Run(ctx context.Context, handler Handler) error {
	b.SetHandler(handler)
	ln, err := net.Listen("tcp", b.listenAddr)
	if err != nil {
		return fmt.Errorf("desktop listen %s: %w", b.listenAddr, err)
	}
	b.listenerMu.Lock()
	b.boundAddr = ln.Addr().String()
	b.listenerMu.Unlock()

	srv := &http.Server{
		Handler:           b.HTTPHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		b.closeAllClients()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		<-errCh
		return nil
	case err := <-errCh:
		b.closeAllClients()
		return err
	}
}

func (b *Bot) closeAllClients() {
	b.mu.Lock()
	list := make([]*wsClient, 0, len(b.clients))
	for c := range b.clients {
		list = append(list, c)
	}
	b.clients = make(map[*wsClient]struct{})
	b.mu.Unlock()
	for _, c := range list {
		c.stop()
	}
	flushCtx, flushCancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer flushCancel()
	for _, c := range list {
		if c.writerDone == nil {
			continue
		}
		select {
		case <-c.writerDone:
		case <-flushCtx.Done():
		}
	}
	for _, c := range list {
		c.close()
	}
}

func (b *Bot) checkToken(r *http.Request) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	var candidate string
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		candidate = strings.TrimSpace(auth[7:])
	} else if q := strings.TrimSpace(r.URL.Query().Get("token")); q != "" {
		candidate = q
	}
	if candidate == "" || len(candidate) != len(b.token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(b.token)) == 1
}

func (b *Bot) isOriginAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		// Native clients, curl, and non-browser desktop callers omit Origin.
		return true
	}
	for _, allowed := range b.allowedOrigins {
		if strings.EqualFold(strings.TrimSpace(allowed), origin) {
			return true
		}
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	switch scheme {
	case "tauri":
		return host == "localhost"
	case "http", "https":
		return host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "tauri.localhost"
	default:
		return false
	}
}

func (b *Bot) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if origin != "" {
			if !b.isOriginAllowed(r) {
				http.Error(w, "origin not allowed", http.StatusForbidden)
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (b *Bot) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !b.checkToken(r) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

func (b *Bot) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"protocol": ProtocolVersion,
	})
}

func (b *Bot) handleMeta(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	meta := b.currentMeta(r.Context())
	writeJSON(w, http.StatusOK, meta)
}

func (b *Bot) handleLifecycleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if b.onShutdown == nil {
		writeJSONError(w, http.StatusNotImplemented, "shutdown hook not configured")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"status": "shutting_down",
	})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	fn := b.onShutdown
	go func() {
		time.Sleep(120 * time.Millisecond)
		fn()
	}()
}

func (b *Bot) handleLifecycleRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if b.onRestart == nil {
		writeJSONError(w, http.StatusNotImplemented, "restart hook not configured")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"status": "restarting",
	})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	fn := b.onRestart
	go func() {
		time.Sleep(120 * time.Millisecond)
		_ = fn()
	}()
}

func (b *Bot) handleUpgradeCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if b.onCheckUpgrade == nil {
		writeJSONError(w, http.StatusNotImplemented, "upgrade check not configured")
		return
	}
	info, err := b.onCheckUpgrade(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (b *Bot) handleUpgradeRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if b.onRunUpgrade == nil {
		writeJSONError(w, http.StatusNotImplemented, "upgrade runner not configured")
		return
	}
	var req UpgradeRunRequest
	if r.Body != nil {
		defer r.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBodyBytes))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid json body")
				return
			}
		}
	}
	info, afterReply, err := b.onRunUpgrade(r.Context(), req)
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	if afterReply != nil {
		go func() {
			time.Sleep(120 * time.Millisecond)
			afterReply()
		}()
	}
}

func (b *Bot) currentMeta(ctx context.Context) BotMeta {
	meta := b.meta
	meta.LatestSeq = b.latestSeq(ctx)
	return meta
}

func (b *Bot) latestSeq(ctx context.Context) int64 {
	if b.store != nil {
		if seq, err := b.store.LatestDesktopSeq(ctx); err == nil {
			return seq
		}
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.memSeq
}

func (b *Bot) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	afterSeq, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("after_seq")), 10, 64)
	limit, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit")))
	chatID := strings.TrimSpace(r.URL.Query().Get("chat_id"))
	events, err := b.listEvents(r.Context(), afterSeq, chatID, limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to load events")
		return
	}
	if events == nil {
		events = []EventEnvelope{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"events":     events,
		"latest_seq": b.latestSeq(r.Context()),
	})
}

func (b *Bot) handleMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req InboundRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxJSONBodyBytes)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid json payload")
		return
	}
	accepted, duplicate, msgID, err := b.acceptInbound(r.Context(), req)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"accepted":   accepted,
		"duplicate":  duplicate,
		"message_id": msgID,
	})
}

func (b *Bot) handleChatRoutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/chats/")
	idx := strings.LastIndex(rest, "/")
	if idx <= 0 {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	rawChatID := rest[:idx]
	action := rest[idx+1:]
	chatID, err := url.PathUnescape(rawChatID)
	if err != nil || strings.TrimSpace(chatID) == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid chat_id")
		return
	}
	switch action {
	case "cancel":
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var body struct {
			IsGroup bool `json:"is_group"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
		hadWork := b.triggerCancel(r.Context(), chatID, body.IsGroup)
		writeJSON(w, http.StatusOK, map[string]any{
			"chat_id":  chatID,
			"status":   "cancelled",
			"had_work": hadWork,
		})
	case "context":
		switch r.Method {
		case http.MethodGet:
			if b.onGetContext == nil {
				writeJSON(w, http.StatusOK, ContextSyncResponse{})
				return
			}
			resp, err := b.onGetContext(r.Context(), chatID)
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, resp)
		case http.MethodPut:
			if b.onSyncContext == nil {
				writeJSONError(w, http.StatusNotImplemented, "context sync not configured")
				return
			}
			var req ContextSyncRequest
			if err := json.NewDecoder(io.LimitReader(r.Body, maxJSONBodyBytes)).Decode(&req); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid json payload")
				return
			}
			resp, err := b.onSyncContext(r.Context(), chatID, req)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			b.emitEvent(r.Context(), chatID, "context_updated", resp)
			writeJSON(w, http.StatusOK, resp)
		default:
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	default:
		writeJSONError(w, http.StatusNotFound, "not found")
	}
}

func (b *Bot) triggerCancel(ctx context.Context, chatID string, isGroup bool) bool {
	b.emitEvent(ctx, chatID, "cancel_status", map[string]any{
		"chat_id": chatID,
		"agent":   b.meta.AgentID,
		"status":  "cancelling",
	})
	var hadWork bool
	if b.onCancel != nil {
		hadWork = b.onCancel(ctx, chatID, isGroup)
	}
	b.emitEvent(ctx, chatID, "cancel_status", map[string]any{
		"chat_id":  chatID,
		"agent":    b.meta.AgentID,
		"status":   "cancelled",
		"had_work": hadWork,
	})
	return hadWork
}

func (b *Bot) handleWS(w http.ResponseWriter, r *http.Request) {
	if !b.checkToken(r) {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !b.isOriginAllowed(r) {
		writeJSONError(w, http.StatusForbidden, "origin not allowed")
		return
	}
	conn, err := b.upgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Warn("desktop ws upgrade failed", "err", err)
		return
	}
	client := &wsClient{
		conn:       conn,
		send:       make(chan []byte, 256),
		done:       make(chan struct{}),
		writerDone: make(chan struct{}),
	}
	b.mu.Lock()
	b.clients[client] = struct{}{}
	b.mu.Unlock()

	afterSeqParam := strings.TrimSpace(r.URL.Query().Get("after_seq"))
	chatFilter := strings.TrimSpace(r.URL.Query().Get("chat_id"))

	go b.writePump(client)

	// Send initial hello_ack and optional immediate catch-up when after_seq was supplied in query string.
	b.sendClientFrame(client, map[string]any{
		"type":       "hello_ack",
		"bot":        b.currentMeta(r.Context()),
		"latest_seq": b.latestSeq(r.Context()),
	})
	if afterSeqParam != "" {
		if afterSeq, parseErr := strconv.ParseInt(afterSeqParam, 10, 64); parseErr == nil {
			b.replayEventsToClient(r.Context(), client, afterSeq, chatFilter)
		}
	}

	b.readPump(client)
}

func (b *Bot) replayEventsToClient(ctx context.Context, client *wsClient, afterSeq int64, chatID string) {
	events, err := b.listEvents(ctx, afterSeq, chatID, 500)
	if err != nil {
		return
	}
	for _, ev := range events {
		b.sendClientFrame(client, map[string]any{
			"type":  "event",
			"event": ev,
		})
	}
	b.sendClientFrame(client, map[string]any{
		"type":       "sync_complete",
		"after_seq":  afterSeq,
		"latest_seq": b.latestSeq(ctx),
		"count":      len(events),
	})
}

func (b *Bot) readPump(client *wsClient) {
	defer func() {
		b.mu.Lock()
		delete(b.clients, client)
		b.mu.Unlock()
		client.close()
	}()
	client.conn.SetReadLimit(maxJSONBodyBytes)
	_ = client.conn.SetReadDeadline(time.Now().Add(wsPongWait))
	client.conn.SetPongHandler(func(string) error {
		return client.conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})

	for {
		_, data, err := client.conn.ReadMessage()
		if err != nil {
			return
		}
		var frame struct {
			Type     string          `json:"type"`
			AfterSeq int64           `json:"after_seq"`
			ChatID   string          `json:"chat_id"`
			IsGroup  bool            `json:"is_group"`
			Payload  json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(data, &frame); err != nil {
			continue
		}
		switch frame.Type {
		case "ping":
			b.sendClientFrame(client, map[string]any{"type": "pong", "ts": time.Now().UnixMilli()})
		case "hello", "sync":
			b.replayEventsToClient(context.Background(), client, frame.AfterSeq, frame.ChatID)
		case "send_message":
			var req InboundRequest
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				b.sendClientFrame(client, map[string]any{"type": "error", "message": "invalid send_message payload"})
				continue
			}
			accepted, duplicate, msgID, err := b.acceptInbound(context.Background(), req)
			if err != nil {
				b.sendClientFrame(client, map[string]any{"type": "error", "message": err.Error(), "chat_id": req.ChatID})
				continue
			}
			b.sendClientFrame(client, map[string]any{
				"type":       "message_ack",
				"chat_id":    req.ChatID,
				"message_id": msgID,
				"accepted":   accepted,
				"duplicate":  duplicate,
			})
		case "cancel":
			if strings.TrimSpace(frame.ChatID) != "" {
				go b.triggerCancel(context.Background(), frame.ChatID, frame.IsGroup)
			}
		}
	}
}

func (b *Bot) writePump(client *wsClient) {
	ticker := time.NewTicker(wsPingPeriod)
	defer func() {
		ticker.Stop()
		if client.writerDone != nil {
			close(client.writerDone)
		}
		client.close()
	}()
	for {
		select {
		case <-client.done:
			for {
				select {
				case msg := <-client.send:
					_ = client.conn.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
					if err := client.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
						return
					}
				default:
					return
				}
			}
		case msg := <-client.send:
			_ = client.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := client.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = client.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := client.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (b *Bot) sendClientFrame(client *wsClient, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	select {
	case <-client.done:
	case client.send <- raw:
	default:
	}
}

func (b *Bot) broadcastEvent(ev EventEnvelope) {
	raw, err := json.Marshal(map[string]any{
		"type":  "event",
		"event": ev,
	})
	if err != nil {
		return
	}
	b.mu.RLock()
	clients := make([]*wsClient, 0, len(b.clients))
	for c := range b.clients {
		clients = append(clients, c)
	}
	b.mu.RUnlock()
	for _, c := range clients {
		select {
		case <-c.done:
		case c.send <- raw:
		default:
		}
	}
}

func (b *Bot) emitEvent(ctx context.Context, chatID, eventType string, payload any) EventEnvelope {
	raw, err := json.Marshal(payload)
	if err != nil {
		raw = []byte(`{}`)
	}
	var env EventEnvelope
	if b.store != nil {
		stored, storeErr := b.store.AppendDesktopEvent(ctx, chatID, eventType, raw)
		if storeErr == nil {
			env = EventEnvelope{
				SeqID:     stored.SeqID,
				ChatID:    stored.ChatID,
				Type:      stored.Type,
				Payload:   stored.Payload,
				CreatedAt: stored.CreatedAt,
			}
			b.broadcastEvent(env)
			return env
		}
		slog.Warn("persist desktop event failed", "type", eventType, "err", storeErr)
	}
	b.mu.Lock()
	b.memSeq++
	env = EventEnvelope{
		SeqID:     b.memSeq,
		ChatID:    chatID,
		Type:      eventType,
		Payload:   raw,
		CreatedAt: time.Now().UTC(),
	}
	b.memEvents = append(b.memEvents, env)
	if len(b.memEvents) > 2000 {
		b.memEvents = b.memEvents[len(b.memEvents)-2000:]
	}
	b.mu.Unlock()
	b.broadcastEvent(env)
	return env
}

func (b *Bot) listEvents(ctx context.Context, afterSeq int64, chatID string, limit int) ([]EventEnvelope, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	if b.store != nil {
		stored, err := b.store.ListDesktopEvents(ctx, afterSeq, chatID, limit)
		if err != nil {
			return nil, err
		}
		out := make([]EventEnvelope, 0, len(stored))
		for _, ev := range stored {
			out = append(out, EventEnvelope{
				SeqID:     ev.SeqID,
				ChatID:    ev.ChatID,
				Type:      ev.Type,
				Payload:   ev.Payload,
				CreatedAt: ev.CreatedAt,
			})
		}
		return out, nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	var out []EventEnvelope
	for _, ev := range b.memEvents {
		if ev.SeqID <= afterSeq {
			continue
		}
		if chatID != "" && ev.ChatID != chatID {
			continue
		}
		out = append(out, ev)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (b *Bot) claimIdempotency(ctx context.Context, key, chatID string) (bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return true, nil
	}
	if b.store != nil {
		return b.store.ClaimDesktopIdempotency(ctx, key, chatID)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.memIdem[key]; exists {
		return false, nil
	}
	b.memIdem[key] = struct{}{}
	return true, nil
}

func (b *Bot) acceptInbound(ctx context.Context, req InboundRequest) (accepted bool, duplicate bool, msgID string, err error) {
	chatID := strings.TrimSpace(req.ChatID)
	if chatID == "" {
		return false, false, "", errors.New("chat_id is required")
	}
	msgID = strings.TrimSpace(req.MessageID)
	if msgID == "" {
		msgID = newID("msg")
	}
	idemKey := strings.TrimSpace(req.IdempotencyKey)
	if idemKey == "" && req.DirectBotCallback {
		idemKey = "cb:" + chatID + ":" + msgID
	}
	if idemKey != "" {
		fresh, claimErr := b.claimIdempotency(ctx, idemKey, chatID)
		if claimErr != nil {
			return false, false, msgID, fmt.Errorf("idempotency check failed: %w", claimErr)
		}
		if !fresh {
			return false, true, msgID, nil
		}
	}

	images, files, err := b.resolveInboundMedia(ctx, chatID, req.AttachmentIDs, req.ProjectFiles)
	if err != nil {
		return false, false, msgID, err
	}

	userID := strings.TrimSpace(req.UserID)
	if userID == "" {
		userID = b.defaultUserID
	}
	senderName := strings.TrimSpace(req.SenderName)
	if senderName == "" {
		senderName = "User"
	}

	in := platform.Inbound{
		Platform:          platform.Desktop,
		ChatID:            chatID,
		MessageID:         msgID,
		UserID:            userID,
		Text:              req.Text,
		ReplyToText:       req.ReplyToText,
		TextMessage:       true,
		Images:            images,
		Files:             files,
		IsGroup:           req.IsGroup,
		SenderName:        senderName,
		Mentions:          req.Mentions,
		DirectBotCallback: req.DirectBotCallback,
	}

	b.mu.RLock()
	h := b.handler
	b.mu.RUnlock()
	if h == nil {
		return false, false, msgID, errors.New("message handler not ready")
	}
	go h(context.Background(), in, b)
	return true, false, msgID, nil
}

func (b *Bot) resolveInboundMedia(ctx context.Context, chatID string, attachmentIDs []string, projectFiles []ProjectFileRef) ([]platform.Image, []platform.Attachment, error) {
	var (
		images []platform.Image
		files  []platform.Attachment
	)
	for _, rawID := range attachmentIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		meta, filePath, err := b.loadAttachment(id)
		if err != nil {
			return nil, nil, fmt.Errorf("attachment %q not found", id)
		}
		p := filePath
		if meta.IsImage {
			images = append(images, platform.Image{
				MIME: meta.MIME,
				Name: meta.Name,
				Size: meta.Size,
				Load: func(context.Context) ([]byte, error) {
					f, err := os.Open(p)
					if err != nil {
						return nil, err
					}
					defer f.Close()
					return platform.ReadImage(f)
				},
			})
		} else {
			files = append(files, platform.Attachment{
				MIME: meta.MIME,
				Name: meta.Name,
				Size: meta.Size,
				Load: func(context.Context) ([]byte, error) {
					f, err := os.Open(p)
					if err != nil {
						return nil, err
					}
					defer f.Close()
					return platform.ReadAttachment(f)
				},
			})
		}
	}

	if len(projectFiles) > 0 && b.store != nil {
		cc, ok, err := b.store.ChatContext(ctx, platform.Desktop, chatID)
		if err != nil || !ok || cc.WorkDir == "" {
			return nil, nil, errors.New("project_files require a bound project work_dir")
		}
		rootReal, err := filepath.EvalSymlinks(filepath.Clean(cc.WorkDir))
		if err != nil {
			return nil, nil, errors.New("bound project work_dir is inaccessible")
		}
		for _, pf := range projectFiles {
			if pf.ProjectID != "" && cc.ProjectID != "" && pf.ProjectID != cc.ProjectID {
				return nil, nil, fmt.Errorf("project_file project_id mismatch")
			}
			rel := filepath.Clean(strings.TrimSpace(pf.RelPath))
			if rel == "" || rel == "." || filepath.IsAbs(rel) || strings.HasPrefix(rel, "..") {
				return nil, nil, fmt.Errorf("invalid project relative path %q", pf.RelPath)
			}
			candidate := filepath.Join(rootReal, rel)
			realFile, err := filepath.EvalSymlinks(candidate)
			if err != nil || !isSubPath(rootReal, realFile) {
				return nil, nil, fmt.Errorf("project file %q is outside project work_dir", pf.RelPath)
			}
			info, err := os.Stat(realFile)
			if err != nil || info.IsDir() {
				return nil, nil, fmt.Errorf("project file %q not found", pf.RelPath)
			}
			name := filepath.Base(realFile)
			imgMIME := platform.ImageMIMEByName(name)
			p := realFile
			if imgMIME != "" {
				images = append(images, platform.Image{
					MIME: imgMIME,
					Name: name,
					Size: info.Size(),
					Load: func(context.Context) ([]byte, error) {
						f, err := os.Open(p)
						if err != nil {
							return nil, err
						}
						defer f.Close()
						return platform.ReadImage(f)
					},
				})
			} else {
				files = append(files, platform.Attachment{
					MIME: mime.TypeByExtension(filepath.Ext(name)),
					Name: name,
					Size: info.Size(),
					Load: func(context.Context) ([]byte, error) {
						f, err := os.Open(p)
						if err != nil {
							return nil, err
						}
						defer f.Close()
						return platform.ReadAttachment(f)
					},
				})
			}
		}
	}
	return images, files, nil
}

// --- Attachments HTTP endpoints & storage ---

func (b *Bot) handleUploadAttachment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if b.attachmentDir == "" {
		writeJSONError(w, http.StatusInternalServerError, "attachment storage unavailable")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxFileBytes+1<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid multipart upload")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "missing form field 'file'")
		return
	}
	defer file.Close()

	name := sanitizeFilename(header.Filename)
	declaredMIME := header.Header.Get("Content-Type")
	meta, err := b.saveAttachmentStream(name, declaredMIME, file, nil)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, meta)
}

func (b *Bot) handleGetAttachment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/attachments/")
	meta, filePath, err := b.loadAttachment(id)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "attachment not found")
		return
	}
	f, err := os.Open(filePath)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "attachment file missing")
		return
	}
	defer f.Close()
	ct := meta.MIME
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": meta.Name}))
	http.ServeContent(w, r, meta.Name, meta.CreatedAt, f)
}

func (b *Bot) saveAttachmentStream(name, declaredMIME string, r io.Reader, projRef *ProjectFileRef) (AttachmentMeta, error) {
	if b.attachmentDir == "" {
		return AttachmentMeta{}, errors.New("attachment storage disabled")
	}
	if err := os.MkdirAll(b.attachmentDir, 0o750); err != nil {
		return AttachmentMeta{}, err
	}
	name = sanitizeFilename(name)
	id := newID("att")
	dataPath := filepath.Join(b.attachmentDir, id+".bin")
	metaPath := filepath.Join(b.attachmentDir, id+".json")

	out, err := os.OpenFile(dataPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return AttachmentMeta{}, err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, h), io.LimitReader(r, MaxFileBytes+1))
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil || n > MaxFileBytes {
		_ = os.Remove(dataPath)
		if n > MaxFileBytes {
			return AttachmentMeta{}, errors.New("file exceeds 50MB desktop limit")
		}
		if copyErr != nil {
			return AttachmentMeta{}, copyErr
		}
		return AttachmentMeta{}, closeErr
	}

	imgMIME := platform.ImageMIME(declaredMIME)
	if imgMIME == "" {
		imgMIME = platform.ImageMIMEByName(name)
	}
	isImg := imgMIME != ""
	finalMIME := imgMIME
	if finalMIME == "" {
		finalMIME = strings.TrimSpace(strings.SplitN(declaredMIME, ";", 2)[0])
		if finalMIME == "" || finalMIME == "application/octet-stream" {
			if byExt := mime.TypeByExtension(filepath.Ext(name)); byExt != "" {
				finalMIME = strings.TrimSpace(strings.SplitN(byExt, ";", 2)[0])
			}
		}
		if finalMIME == "" {
			finalMIME = "application/octet-stream"
		}
	}

	meta := AttachmentMeta{
		ID:         id,
		Name:       name,
		MIME:       finalMIME,
		Size:       n,
		SHA256:     hex.EncodeToString(h.Sum(nil)),
		IsImage:    isImg,
		URL:        "/api/v1/attachments/" + id,
		ProjectRef: projRef,
		CreatedAt:  time.Now().UTC(),
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		_ = os.Remove(dataPath)
		return AttachmentMeta{}, err
	}
	if err := os.WriteFile(metaPath, metaBytes, 0o600); err != nil {
		_ = os.Remove(dataPath)
		return AttachmentMeta{}, err
	}
	return meta, nil
}

func (b *Bot) loadAttachment(id string) (AttachmentMeta, string, error) {
	id = strings.TrimSpace(id)
	if !isSafeID(id) || b.attachmentDir == "" {
		return AttachmentMeta{}, "", os.ErrNotExist
	}
	metaPath := filepath.Join(b.attachmentDir, id+".json")
	dataPath := filepath.Join(b.attachmentDir, id+".bin")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return AttachmentMeta{}, "", err
	}
	var meta AttachmentMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return AttachmentMeta{}, "", err
	}
	if _, err := os.Stat(dataPath); err != nil {
		return AttachmentMeta{}, "", err
	}
	return meta, dataPath, nil
}

// --- platform.Replier, ButtonReplier, Progress, FileSender, Reactor, Receipt ---

func (b *Bot) Send(ctx context.Context, chatID, text string) error {
	b.emitEvent(ctx, chatID, "message", map[string]any{
		"message_id":   newID("botmsg"),
		"chat_id":      chatID,
		"agent_id":     b.meta.AgentID,
		"display_name": b.meta.DisplayName,
		"bot_handle":   b.meta.BotHandle,
		"text":         text,
	})
	return nil
}

func (b *Bot) SendWithButtons(ctx context.Context, chatID, text string, rows [][]platform.Button) error {
	dtoRows := make([][]ButtonDTO, 0, len(rows))
	for _, row := range rows {
		dtoRow := make([]ButtonDTO, 0, len(row))
		for _, btn := range row {
			dtoRow = append(dtoRow, ButtonDTO{
				Label:   btn.Label,
				Command: btn.Command,
				Style:   buttonStyleName(btn.Style),
			})
		}
		if len(dtoRow) > 0 {
			dtoRows = append(dtoRows, dtoRow)
		}
	}
	b.emitEvent(ctx, chatID, "message", map[string]any{
		"message_id":   newID("botmsg"),
		"chat_id":      chatID,
		"agent_id":     b.meta.AgentID,
		"display_name": b.meta.DisplayName,
		"bot_handle":   b.meta.BotHandle,
		"text":         text,
		"buttons":      dtoRows,
	})
	return nil
}

func (b *Bot) MarkReceived(ctx context.Context, in platform.Inbound) error {
	b.emitEvent(ctx, in.ChatID, "receipt", map[string]any{
		"chat_id":    in.ChatID,
		"message_id": in.MessageID,
		"agent_id":   b.meta.AgentID,
	})
	return nil
}

func (b *Bot) React(ctx context.Context, in platform.Inbound, emoji string) error {
	b.emitEvent(ctx, in.ChatID, "reaction", map[string]any{
		"chat_id":    in.ChatID,
		"message_id": in.MessageID,
		"agent_id":   b.meta.AgentID,
		"emoji":      emoji,
	})
	return nil
}

func (b *Bot) StartProgress(ctx context.Context, in platform.Inbound, text string) (platform.ProgressHandle, error) {
	progressID := newID("prog")
	b.emitEvent(ctx, in.ChatID, "progress_start", map[string]any{
		"progress_id":  progressID,
		"chat_id":      in.ChatID,
		"reply_to":     in.MessageID,
		"agent_id":     b.meta.AgentID,
		"display_name": b.meta.DisplayName,
		"bot_handle":   b.meta.BotHandle,
		"text":         text,
	})
	return &progressHandle{
		bot:        b,
		chatID:     in.ChatID,
		progressID: progressID,
		replyTo:    in.MessageID,
	}, nil
}

type progressHandle struct {
	bot        *Bot
	chatID     string
	progressID string
	replyTo    string
}

func (h *progressHandle) Update(ctx context.Context, text string) error {
	h.bot.emitEvent(ctx, h.chatID, "progress_update", map[string]any{
		"progress_id":  h.progressID,
		"chat_id":      h.chatID,
		"agent_id":     h.bot.meta.AgentID,
		"display_name": h.bot.meta.DisplayName,
		"text":         text,
	})
	return nil
}

func (h *progressHandle) Finish(ctx context.Context, text string) error {
	h.bot.emitEvent(ctx, h.chatID, "progress_finish", map[string]any{
		"progress_id":  h.progressID,
		"message_id":   newID("botmsg"),
		"chat_id":      h.chatID,
		"reply_to":     h.replyTo,
		"agent_id":     h.bot.meta.AgentID,
		"display_name": h.bot.meta.DisplayName,
		"bot_handle":   h.bot.meta.BotHandle,
		"text":         text,
	})
	return nil
}

func (h *progressHandle) Delete(ctx context.Context) error {
	h.bot.emitEvent(ctx, h.chatID, "progress_delete", map[string]any{
		"progress_id": h.progressID,
		"chat_id":     h.chatID,
		"agent_id":    h.bot.meta.AgentID,
	})
	return nil
}

func (b *Bot) SendFile(ctx context.Context, chatID, replyTo string, f platform.OutFile) error {
	r, _, err := f.Open()
	if err != nil {
		return err
	}
	defer r.Close()

	var projRef *ProjectFileRef
	if f.SourcePath != "" && b.store != nil {
		if cc, ok, ctxErr := b.store.ChatContext(ctx, platform.Desktop, chatID); ctxErr == nil && ok && cc.WorkDir != "" && cc.ProjectID != "" {
			if rootReal, err1 := filepath.EvalSymlinks(filepath.Clean(cc.WorkDir)); err1 == nil {
				if fileReal, err2 := filepath.EvalSymlinks(filepath.Clean(f.SourcePath)); err2 == nil && isSubPath(rootReal, fileReal) {
					if rel, err3 := filepath.Rel(rootReal, fileReal); err3 == nil && rel != "." && !strings.HasPrefix(rel, "..") {
						projRef = &ProjectFileRef{
							ProjectID: cc.ProjectID,
							RelPath:   filepath.ToSlash(rel),
						}
					}
				}
			}
		}
	}

	meta, err := b.saveAttachmentStream(f.Name, "", r, projRef)
	if err != nil {
		return err
	}
	b.emitEvent(ctx, chatID, "file", map[string]any{
		"message_id":   newID("botfile"),
		"chat_id":      chatID,
		"reply_to":     replyTo,
		"agent_id":     b.meta.AgentID,
		"display_name": b.meta.DisplayName,
		"bot_handle":   b.meta.BotHandle,
		"caption":      f.Caption,
		"attachment":   meta,
	})
	return nil
}

// --- Helpers ---

func buttonStyleName(s platform.ButtonStyle) string {
	switch s {
	case platform.ButtonPrimary:
		return "primary"
	case platform.ButtonSuccess:
		return "success"
	case platform.ButtonDanger:
		return "danger"
	default:
		return "secondary"
	}
}

func sanitizeFilename(name string) string {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "file.bin"
	}
	return base
}

func isSafeID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func isSubPath(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func newID(prefix string) string {
	var buf [12]byte
	_, _ = rand.Read(buf[:])
	return prefix + "_" + hex.EncodeToString(buf[:])
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}
