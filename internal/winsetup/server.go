package winsetup

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed ui.html
var embeddedSetupHTML []byte

// WizardServer hosts the local setup UI on a random 127.0.0.1 loopback port.
type WizardServer struct {
	Version        string
	Detector       *Detector
	Installer      *Installer
	SessionToken   string
	SuggestedToken string
	OpenWindow     func(url string) (<-chan struct{}, error)

	mu             sync.Mutex
	clientSeen     bool
	lastHeartbeat  time.Time
	closeRequested time.Time
	busyOps        atomic.Int32
	doneOnce       sync.Once
	doneCh         chan struct{}
}

// NewWizardServer constructs a local setup wizard server with a random session token.
func NewWizardServer(version string, det *Detector, ins *Installer) (*WizardServer, error) {
	if det == nil {
		det = NewDetector()
	}
	if ins == nil {
		var err error
		ins, err = NewInstaller()
		if err != nil {
			return nil, err
		}
	}
	var tokBuf [24]byte
	if _, err := rand.Read(tokBuf[:]); err != nil {
		return nil, err
	}
	return &WizardServer{
		Version:        version,
		Detector:       det,
		Installer:      ins,
		SessionToken:   hex.EncodeToString(tokBuf[:]),
		SuggestedToken: GenerateDesktopToken(),
		OpenWindow:     openSetupAppWindow,
		lastHeartbeat:  time.Now(),
		doneCh:         make(chan struct{}),
	}, nil
}

var (
	iconOnce      sync.Once
	cachedIconPNG []byte
	cachedIconICO []byte
)

func loadCachedIcons() ([]byte, []byte) {
	iconOnce.Do(func() {
		cachedIconPNG, _ = RenderAppIconPNG(128)
		cachedIconICO, _ = BuildAppICO()
	})
	return cachedIconPNG, cachedIconICO
}

// HTTPHandler returns the authenticated mux for the setup wizard (also usable in unit tests).
func (ws *WizardServer) HTTPHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", ws.handleIndex)
	mux.HandleFunc("/favicon.ico", ws.handleFavicon)
	mux.HandleFunc("/icon.png", ws.handleIconPNG)
	mux.HandleFunc("/api/state", ws.requireToken(ws.handleState))
	mux.HandleFunc("/api/install", ws.requireToken(ws.handleInstall))
	mux.HandleFunc("/api/heartbeat", ws.requireToken(ws.handleHeartbeat))
	mux.HandleFunc("/api/close", ws.requireToken(ws.handleClose))
	return mux
}

// Run binds a random 127.0.0.1 port, launches the Edge App setup window, and blocks until
// the user closes the wizard or ctx is cancelled.
func (ws *WizardServer) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("启动本地配置向导端口失败: %w", err)
	}
	url := fmt.Sprintf("http://%s/?s=%s", ln.Addr().String(), ws.SessionToken)
	slog.Info("setup wizard listening", "url", fmt.Sprintf("http://%s/", ln.Addr().String()))

	srv := &http.Server{
		Handler:           ws.HTTPHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	var windowExitCh <-chan struct{}
	opener := ws.OpenWindow
	if opener == nil {
		opener = openSetupAppWindow
	}
	if ch, openErr := opener(url); openErr != nil {
		slog.Warn("failed to auto-open setup window; open URL manually", "err", openErr)
	} else {
		windowExitCh = ch
	}

	startedAt := time.Now()
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
			<-errCh
			return nil
		case err := <-errCh:
			return err
		case <-windowExitCh:
			windowExitCh = nil
			// Only treat immediate process exit as window closure if it lived long enough
			// to own the isolated Edge App window (rather than delegating over IPC).
			if time.Since(startedAt) >= 1500*time.Millisecond && ws.busyOps.Load() == 0 {
				shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				_ = srv.Shutdown(shutCtx)
				<-errCh
				return nil
			}
		case <-ws.doneCh:
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
			<-errCh
			return nil
		case now := <-ticker.C:
			if ws.shouldAutoExit(now, startedAt) {
				shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				_ = srv.Shutdown(shutCtx)
				<-errCh
				return nil
			}
		}
	}
}

func (ws *WizardServer) shouldAutoExit(now, startedAt time.Time) bool {
	if ws.busyOps.Load() > 0 {
		return false
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()

	if !ws.clientSeen {
		return now.Sub(startedAt) > 45*time.Second
	}
	if !ws.closeRequested.IsZero() && now.Sub(ws.closeRequested) >= 1200*time.Millisecond {
		return true
	}
	return now.Sub(ws.lastHeartbeat) > 90*time.Second
}

func (ws *WizardServer) touchHeartbeat() {
	ws.mu.Lock()
	ws.clientSeen = true
	ws.lastHeartbeat = time.Now()
	ws.closeRequested = time.Time{}
	ws.mu.Unlock()
}

func (ws *WizardServer) checkSessionToken(r *http.Request) bool {
	tok := strings.TrimSpace(r.Header.Get("X-Setup-Token"))
	if tok == "" {
		tok = strings.TrimSpace(r.URL.Query().Get("s"))
	}
	if tok == "" || len(tok) != len(ws.SessionToken) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(tok), []byte(ws.SessionToken)) == 1
}

func (ws *WizardServer) requireToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			if !strings.HasPrefix(origin, "http://127.0.0.1:") && !strings.HasPrefix(origin, "http://localhost:") {
				writeSetupJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden origin"})
				return
			}
		}
		if !ws.checkSessionToken(r) {
			writeSetupJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized setup session"})
			return
		}
		next(w, r)
	}
}

func (ws *WizardServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if !ws.checkSessionToken(r) {
		http.Error(w, "Unauthorized: launch setup from agent-bot executable", http.StatusUnauthorized)
		return
	}
	ws.touchHeartbeat()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(embeddedSetupHTML)
}

func (ws *WizardServer) handleFavicon(w http.ResponseWriter, r *http.Request) {
	_, ico := loadCachedIcons()
	if len(ico) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/x-icon")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(ico)
}

func (ws *WizardServer) handleIconPNG(w http.ResponseWriter, r *http.Request) {
	pngData, _ := loadCachedIcons()
	if len(pngData) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pngData)
}

func (ws *WizardServer) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeSetupJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	ws.touchHeartbeat()
	ws.busyOps.Add(1)
	defer ws.busyOps.Add(-1)

	defaultRoot := DefaultInstallRoot()
	inspectRoot := strings.TrimSpace(r.URL.Query().Get("root"))
	if inspectRoot == "" {
		inspectRoot = defaultRoot
	}
	var auto AutoStarter
	if ws.Installer != nil {
		auto = ws.Installer.AutoStarter
	}
	engines := ws.Detector.DetectAll(r.Context())
	existing, hasExistingTok := InspectExistingRoot(r.Context(), inspectRoot, auto)

	writeSetupJSON(w, http.StatusOK, map[string]any{
		"version":            ws.Version,
		"default_root":       defaultRoot,
		"suggested_token":    ws.SuggestedToken,
		"has_existing_token": hasExistingTok,
		"engines":            engines,
		"existing":           existing,
	})
}

func (ws *WizardServer) handleInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeSetupJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	ws.touchHeartbeat()
	ws.busyOps.Add(1)
	defer ws.busyOps.Add(-1)

	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeSetupJSON(w, http.StatusBadRequest, map[string]any{"error": "读取请求内容失败"})
		return
	}
	var req InstallRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeSetupJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式无效: " + err.Error()})
		return
	}
	res, err := ws.Installer.Install(r.Context(), req)
	if err != nil {
		writeSetupJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	ws.touchHeartbeat()
	writeSetupJSON(w, http.StatusOK, res)
}

func (ws *WizardServer) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	ws.touchHeartbeat()
	writeSetupJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (ws *WizardServer) handleClose(w http.ResponseWriter, r *http.Request) {
	ws.mu.Lock()
	ws.closeRequested = time.Now()
	ws.mu.Unlock()
	writeSetupJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeSetupJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// openSetupAppWindow launches the setup wizard UI in an isolated window.
// IMPORTANT: Never set HideWindow (SW_HIDE) on GUI browser processes (`msedge.exe` / `rundll32.exe`);
// when no prior browser process is running, Windows passes STARTUPINFO.wShowWindow=SW_HIDE to the
// new primary browser process, causing the window to open completely invisible in the background.
func openSetupAppWindow(url string) (<-chan struct{}, error) {
	switch runtime.GOOS {
	case "windows":
		if edge := findWindowsEdgeBinary(); edge != "" {
			profileDir := filepath.Join(os.TempDir(), "agent-bot-setup-ui")
			_ = os.MkdirAll(profileDir, 0o700)
			cmd := exec.Command(
				edge,
				"--user-data-dir="+profileDir,
				"--no-first-run",
				"--no-default-browser-check",
				"--disable-extensions",
				"--window-size=840,780",
				"--app="+url,
			)
			if err := cmd.Start(); err == nil {
				exited := make(chan struct{})
				go func() {
					_ = cmd.Wait()
					close(exited)
				}()
				return exited, nil
			}
		}
		cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
		return nil, cmd.Start()
	case "darwin":
		return nil, exec.Command("open", url).Start()
	default:
		return nil, exec.Command("xdg-open", url).Start()
	}
}

func findWindowsEdgeBinary() string {
	if p, err := exec.LookPath("msedge.exe"); err == nil && p != "" {
		return p
	}
	candidates := []string{
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "Microsoft", "Edge", "Application", "msedge.exe"),
		filepath.Join(os.Getenv("ProgramFiles"), "Microsoft", "Edge", "Application", "msedge.exe"),
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Microsoft", "Edge", "Application", "msedge.exe"),
	}
	for _, c := range candidates {
		if fileExistsRegular(c) {
			return c
		}
	}
	return ""
}
