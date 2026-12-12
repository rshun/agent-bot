package winsetup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rshun/agent-bot/internal/platform/desktop"
	"github.com/rshun/agent-bot/internal/procutil"
)

// AutoStarter manages per-user OS login autostart entries without administrator elevation.
type AutoStarter interface {
	Set(entryName, exePath string, enable bool) error
	Get(entryName string) (exePath string, enabled bool, err error)
}

// AutoStartEntryName returns the canonical HKCU Run value name for an engine short ID.
func AutoStartEntryName(shortID string) string {
	return "AgentBot-" + strings.ToLower(strings.TrimSpace(shortID))
}

// DefaultInstallRoot returns `%LOCALAPPDATA%\AgentBot` on Windows (or `~/.local/share/agent-bot` elsewhere).
func DefaultInstallRoot() string {
	if runtime.GOOS == "windows" {
		if lad := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); lad != "" {
			return filepath.Join(lad, "AgentBot")
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, "AppData", "Local", "AgentBot")
		}
		return `C:\AgentBot`
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "share", "agent-bot-instances")
	}
	return filepath.Join(os.TempDir(), "agent-bot-instances")
}

// DiscoveryManifestPath returns the fixed well-known discovery manifest path (`%LOCALAPPDATA%\AgentBot\instances.json`)
// read by desktop management clients to auto-discover all installed local bots.
func DiscoveryManifestPath() string {
	return filepath.Join(DefaultInstallRoot(), "instances.json")
}

// GenerateDesktopToken produces a cryptographically random local Bearer token.
func GenerateDesktopToken() string {
	var buf [18]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("ab_local_%d", time.Now().UnixNano())
	}
	return "ab_local_" + hex.EncodeToString(buf[:])
}

// EngineSelection represents one user-checked AI engine in the setup request.
type EngineSelection struct {
	ID      string `json:"id"`       // "codex", "agy", "opencode", "grok"
	BinPath string `json:"bin_path"` // optional custom CLI binary path
	Port    int    `json:"port"`     // local loopback port (defaults to spec.DefaultPort)
}

// InstallRequest describes the desired multi-AI deployment layout submitted from the setup UI.
type InstallRequest struct {
	InstallRoot  string            `json:"install_root"`
	DesktopToken string            `json:"desktop_token"`
	HTTPSProxy   string            `json:"https_proxy,omitempty"`
	AutoStart    bool              `json:"auto_start"`
	StartNow     bool              `json:"start_now"`
	Selections   []EngineSelection `json:"selections"`
}

// InstanceRecord is persisted in `instances.json` for desktop client auto-discovery.
// Note: Secrets/tokens are intentionally excluded from this manifest; desktop clients read
// DESKTOP_TOKEN from `EnvPath` (mode 0600).
type InstanceRecord struct {
	ID          string `json:"id"`
	Engine      string `json:"engine"`
	DisplayName string `json:"display_name"`
	BotHandle   string `json:"bot_handle"`
	Dir         string `json:"dir"`
	ExePath     string `json:"exe_path"`
	EnvPath     string `json:"env_path"`
	DataDir     string `json:"data_dir"`
	LogPath     string `json:"log_path"`
	Listen      string `json:"listen"`
	AutoStart   bool   `json:"auto_start"`
	UpdatedAt   string `json:"updated_at"`
}

// InstancesManifest is the root schema of `instances.json`.
type InstancesManifest struct {
	SchemaVersion int              `json:"schema_version"`
	InstallRoot   string           `json:"install_root"`
	GroupBusDir   string           `json:"group_bus_dir"`
	UpdatedAt     string           `json:"updated_at"`
	Instances     []InstanceRecord `json:"instances"`
}

// InstalledItemResult reports the per-engine deployment outcome back to the setup UI.
type InstalledItemResult struct {
	ID           string `json:"id"`
	DisplayName  string `json:"display_name"`
	Dir          string `json:"dir"`
	ExePath      string `json:"exe_path"`
	EnvPath      string `json:"env_path"`
	EnvBackup    string `json:"env_backup,omitempty"`
	LogPath      string `json:"log_path"`
	Listen       string `json:"listen"`
	AutoStart    bool   `json:"auto_start"`
	Running      bool   `json:"running"`
	StartWarning string `json:"start_warning,omitempty"`
}

// InstallResult summarizes a completed setup deployment.
type InstallResult struct {
	InstallRoot  string                `json:"install_root"`
	GroupBusDir  string                `json:"group_bus_dir"`
	ManifestPath string                `json:"manifest_path"`
	Items        []InstalledItemResult `json:"items"`
}

// Installer executes directory creation, binary copying/renaming, .env writing,
// autostart registration, manifest persistence, and headless background startup.
type Installer struct {
	SourceExe    string
	GOOS         string
	GOARCH       string
	ManifestPath string
	AutoStarter  AutoStarter
	StartProcess func(exePath, workDir string) error
	HTTPClient   *http.Client
	Now          func() time.Time
}

// NewInstaller constructs an Installer using the running executable as the source binary.
func NewInstaller() (*Installer, error) {
	exe, err := os.Executable()
	if err != nil || strings.TrimSpace(exe) == "" {
		return nil, fmt.Errorf("无法定位当前可执行文件路径: %w", err)
	}
	if real, evalErr := filepath.EvalSymlinks(exe); evalErr == nil && real != "" {
		exe = real
	}
	return &Installer{
		SourceExe:    exe,
		GOOS:         runtime.GOOS,
		GOARCH:       runtime.GOARCH,
		ManifestPath: DiscoveryManifestPath(),
		AutoStarter:  NewSystemAutoStarter(),
		StartProcess: defaultStartHeadlessProcess,
		HTTPClient:   &http.Client{Timeout: 1500 * time.Millisecond},
		Now:          time.Now,
	}, nil
}

// Install validates req and deploys each selected AI bot instance.
func (ins *Installer) Install(ctx context.Context, req InstallRequest) (InstallResult, error) {
	if ins == nil {
		return InstallResult{}, errors.New("installer is nil")
	}
	if strings.TrimSpace(ins.SourceExe) == "" || !fileExistsRegular(ins.SourceExe) {
		return InstallResult{}, fmt.Errorf("源程序文件不存在: %s", ins.SourceExe)
	}
	if len(req.Selections) == 0 {
		return InstallResult{}, errors.New("请至少勾选一个要部署的 AI 引擎")
	}

	root := strings.TrimSpace(req.InstallRoot)
	if root == "" {
		root = DefaultInstallRoot()
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return InstallResult{}, fmt.Errorf("无效的安装目录 %q: %w", root, err)
	}

	token := strings.TrimSpace(req.DesktopToken)
	if token == "" {
		token = existingDesktopTokenInRoot(absRoot)
	}
	if token == "" {
		token = GenerateDesktopToken()
	}
	if strings.ContainsAny(token, "\r\n") {
		return InstallResult{}, errors.New("DESKTOP_TOKEN 不能包含换行符")
	}

	goos := ins.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := ins.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}

	// Validate selections and guard against duplicate engines or duplicate ports.
	usedEngines := make(map[string]bool)
	usedPorts := make(map[int]string)
	type resolvedItem struct {
		spec    EngineSpec
		binPath string
		port    int
		listen  string
	}
	var plan []resolvedItem
	for _, sel := range req.Selections {
		spec, ok := EngineSpecByID(sel.ID)
		if !ok {
			return InstallResult{}, fmt.Errorf("未知的 AI 引擎标识: %q", sel.ID)
		}
		if usedEngines[spec.ID] {
			continue
		}
		usedEngines[spec.ID] = true

		port := sel.Port
		if port <= 0 {
			port = spec.DefaultPort
		}
		if port < 1024 || port > 65535 {
			return InstallResult{}, fmt.Errorf("%s 端口号 %d 超出有效范围 (1024-65535)", spec.DisplayName, port)
		}
		if other, dup := usedPorts[port]; dup {
			return InstallResult{}, fmt.Errorf("%s 与 %s 使用了相同的本地端口 %d，请分配不同端口", other, spec.DisplayName, port)
		}
		usedPorts[port] = spec.DisplayName

		listen := fmt.Sprintf("127.0.0.1:%d", port)
		if err := desktop.ValidateLoopbackAddr(listen); err != nil {
			return InstallResult{}, err
		}

		binPath := strings.TrimSpace(sel.BinPath)
		if binPath == "" {
			binPath = spec.DefaultBin
		}
		if strings.ContainsAny(binPath, "\r\n") {
			return InstallResult{}, fmt.Errorf("%s 的 CLI 路径包含非法换行符", spec.DisplayName)
		}
		plan = append(plan, resolvedItem{
			spec:    spec,
			binPath: binPath,
			port:    port,
			listen:  listen,
		})
	}

	groupBusDir := filepath.Join(absRoot, "group-bus")
	if err := os.MkdirAll(groupBusDir, 0o750); err != nil {
		return InstallResult{}, fmt.Errorf("创建共享群聊目录 %s 失败: %w", groupBusDir, err)
	}

	nowFn := ins.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	nowISO := nowFn().Format(time.RFC3339)

	var (
		results      []InstalledItemResult
		records      []InstanceRecord
		startedIndex []int
	)
	for _, item := range plan {
		instDir := filepath.Join(absRoot, item.spec.FolderName)
		dataDir := filepath.Join(instDir, "data")
		if err := os.MkdirAll(dataDir, 0o750); err != nil {
			return InstallResult{}, fmt.Errorf("创建目录 %s 失败: %w", dataDir, err)
		}

		exeName := TargetBinaryName(item.spec, goos, goarch)
		targetExe := filepath.Join(instDir, exeName)
		envPath := filepath.Join(instDir, ".env")
		logPath := filepath.Join(dataDir, "bot.log")

		// If a previous instance is running in this directory, gracefully request shutdown before replacing binary.
		oldEnv := readSimpleEnvMap(envPath)
		if oldListen := strings.TrimSpace(oldEnv["DESKTOP_LISTEN"]); oldListen != "" {
			ins.tryGracefulShutdown(ctx, oldListen, strings.TrimSpace(oldEnv["DESKTOP_TOKEN"]))
		}

		if err := copyExecutableAtomically(ins.SourceExe, targetExe); err != nil {
			return InstallResult{}, fmt.Errorf("复制可执行文件到 %s 失败: %w", targetExe, err)
		}

		backupPath, err := writeInstanceEnvWithBackup(envPath, oldEnv, envRenderParams{
			Spec:         item.spec,
			DataDir:      dataDir,
			BinPath:      item.binPath,
			Listen:       item.listen,
			DesktopToken: token,
			GroupBusDir:  groupBusDir,
			HTTPSProxy:   strings.TrimSpace(req.HTTPSProxy),
		})
		if err != nil {
			return InstallResult{}, fmt.Errorf("写入配置文件 %s 失败: %w", envPath, err)
		}

		autoEnabled := false
		var warnings []string
		if ins.AutoStarter != nil {
			if err := ins.AutoStarter.Set(AutoStartEntryName(item.spec.ID), targetExe, req.AutoStart); err != nil {
				if req.AutoStart {
					warnings = append(warnings, "自启动设置警告："+err.Error())
				}
			} else {
				autoEnabled = req.AutoStart
			}
		}

		startedOK := false
		if req.StartNow {
			starter := ins.StartProcess
			if starter == nil {
				starter = defaultStartHeadlessProcess
			}
			if err := starter(targetExe, instDir); err != nil {
				warnings = append(warnings, "后台启动失败："+err.Error())
			} else {
				startedOK = true
			}
		}

		idx := len(results)
		if startedOK {
			startedIndex = append(startedIndex, idx)
		}
		results = append(results, InstalledItemResult{
			ID:           item.spec.ID,
			DisplayName:  item.spec.DisplayName,
			Dir:          instDir,
			ExePath:      targetExe,
			EnvPath:      envPath,
			EnvBackup:    backupPath,
			LogPath:      logPath,
			Listen:       item.listen,
			AutoStart:    autoEnabled,
			Running:      false,
			StartWarning: strings.Join(warnings, "；"),
		})
		records = append(records, InstanceRecord{
			ID:          item.spec.ID,
			Engine:      item.spec.Engine,
			DisplayName: item.spec.BotName,
			BotHandle:   strings.TrimPrefix(item.spec.BotHandle, "@"),
			Dir:         instDir,
			ExePath:     targetExe,
			EnvPath:     envPath,
			DataDir:     dataDir,
			LogPath:     logPath,
			Listen:      item.listen,
			AutoStart:   autoEnabled,
			UpdatedAt:   nowISO,
		})
	}

	// Wait concurrently up to 12 seconds for all spawned daemons to bind their ports
	// (accounting for the 5-second startup CLI default-model probe on cold starts).
	if len(startedIndex) > 0 {
		var wg sync.WaitGroup
		for _, idx := range startedIndex {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if ins.waitHealthOnline(ctx, results[i].Listen, 12*time.Second) {
					results[i].Running = true
					return
				}
				msg := "进程已拉起，等待端口就绪超时（请检查 " + results[i].LogPath + "）"
				if results[i].StartWarning != "" {
					results[i].StartWarning += "；" + msg
				} else {
					results[i].StartWarning = msg
				}
			}(idx)
		}
		wg.Wait()
	}

	manifestPath := strings.TrimSpace(ins.ManifestPath)
	if manifestPath == "" {
		manifestPath = DiscoveryManifestPath()
	}
	if err := upsertManifestFile(manifestPath, absRoot, groupBusDir, nowISO, records); err != nil {
		return InstallResult{}, fmt.Errorf("写入实例发现清单失败: %w", err)
	}
	localManifest := filepath.Join(absRoot, "instances.json")
	if !sameCleanPath(localManifest, manifestPath) {
		_ = upsertManifestFile(localManifest, absRoot, groupBusDir, nowISO, records)
	}

	return InstallResult{
		InstallRoot:  absRoot,
		GroupBusDir:  groupBusDir,
		ManifestPath: manifestPath,
		Items:        results,
	}, nil
}

// LoadManifest reads an existing `instances.json` discovery file if present.
func LoadManifest(path string) (InstancesManifest, error) {
	if strings.TrimSpace(path) == "" {
		path = DiscoveryManifestPath()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return InstancesManifest{}, err
	}
	var m InstancesManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return InstancesManifest{}, err
	}
	return m, nil
}

func upsertManifestFile(manifestPath, installRoot, groupBusDir, nowISO string, updates []InstanceRecord) error {
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0o750); err != nil {
		return err
	}
	byID := make(map[string]InstanceRecord)
	if prev, err := LoadManifest(manifestPath); err == nil {
		for _, rec := range prev.Instances {
			if rec.ID != "" && fileExistsRegular(rec.EnvPath) {
				byID[rec.ID] = rec
			}
		}
	}
	for _, rec := range updates {
		byID[rec.ID] = rec
	}

	ordered := make([]InstanceRecord, 0, len(byID))
	for _, spec := range BuiltinEngines() {
		if rec, ok := byID[spec.ID]; ok {
			ordered = append(ordered, rec)
			delete(byID, spec.ID)
		}
	}
	var extraKeys []string
	for k := range byID {
		extraKeys = append(extraKeys, k)
	}
	sort.Strings(extraKeys)
	for _, k := range extraKeys {
		ordered = append(ordered, byID[k])
	}

	m := InstancesManifest{
		SchemaVersion: 1,
		InstallRoot:   installRoot,
		GroupBusDir:   groupBusDir,
		UpdatedAt:     nowISO,
		Instances:     ordered,
	}
	encoded, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	tmp := manifestPath + ".tmp"
	if err := os.WriteFile(tmp, encoded, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, manifestPath)
}

type envRenderParams struct {
	Spec         EngineSpec
	DataDir      string
	BinPath      string
	Listen       string
	DesktopToken string
	GroupBusDir  string
	HTTPSProxy   string
}

var managedEnvKeys = map[string]bool{
	"BOT_ENGINE":         true,
	"DATA_DIR":           true,
	"DEFAULT_MODEL":      true,
	"CODEX_BIN":          true,
	"AGY_BIN":            true,
	"OPENCODE_BIN":       true,
	"GROK_BIN":           true,
	"DESKTOP_LISTEN":     true,
	"DESKTOP_TOKEN":      true,
	"DESKTOP_BOT_NAME":   true,
	"DESKTOP_BOT_HANDLE": true,
	"GROUP_BUS_DIR":      true,
	"GROUP_MODE":         true,
	"GROUP_MAX_TURNS":    true,
	"ALLOW_SHELL":        true,
	"WEB_SEARCH":         true,
	"LINK_PREFETCH":      true,
	"HTTPS_PROXY":        true,
}

func writeInstanceEnvWithBackup(envPath string, oldEnv map[string]string, p envRenderParams) (string, error) {
	var backupPath string
	if fileExistsRegular(envPath) {
		prevBytes, err := os.ReadFile(envPath)
		if err != nil {
			return "", err
		}
		backupPath = envPath + ".bak"
		if err := os.WriteFile(backupPath, prevBytes, 0o600); err != nil {
			return "", fmt.Errorf("备份原 .env 到 %s 失败: %w", backupPath, err)
		}
	}

	defaultModel := p.Spec.DefaultModel
	if prev := strings.TrimSpace(oldEnv["DEFAULT_MODEL"]); prev != "" {
		defaultModel = prev
	}
	allowShell := "false"
	if prev := strings.TrimSpace(oldEnv["ALLOW_SHELL"]); prev != "" {
		allowShell = prev
	}
	webSearch := "true"
	if prev := strings.TrimSpace(oldEnv["WEB_SEARCH"]); prev != "" {
		webSearch = prev
	}
	linkPrefetch := "true"
	if prev := strings.TrimSpace(oldEnv["LINK_PREFETCH"]); prev != "" {
		linkPrefetch = prev
	}
	groupMode := "mention"
	if prev := strings.ToLower(strings.TrimSpace(oldEnv["GROUP_MODE"])); prev == "mention" || prev == "at" {
		groupMode = "mention"
	}
	groupMaxTurns := "4"
	if prev := strings.TrimSpace(oldEnv["GROUP_MAX_TURNS"]); prev != "" {
		groupMaxTurns = prev
	}
	proxy := p.HTTPSProxy
	if proxy == "" {
		proxy = strings.TrimSpace(oldEnv["HTTPS_PROXY"])
	}

	var b strings.Builder
	b.WriteString("# Generated by agent-bot Windows setup wizard (UTF-8)\n")
	fmt.Fprintf(&b, "BOT_ENGINE=%s\n", p.Spec.Engine)
	fmt.Fprintf(&b, "DATA_DIR=%s\n", p.DataDir)
	fmt.Fprintf(&b, "DEFAULT_MODEL=%s\n", defaultModel)
	fmt.Fprintf(&b, "%s=%s\n", p.Spec.BinEnvKey, p.BinPath)
	b.WriteString("\n# Local desktop management channel (Mayflower V1)\n")
	fmt.Fprintf(&b, "DESKTOP_LISTEN=%s\n", p.Listen)
	fmt.Fprintf(&b, "DESKTOP_TOKEN=%s\n", p.DesktopToken)
	fmt.Fprintf(&b, "DESKTOP_BOT_NAME=%s\n", p.Spec.BotName)
	fmt.Fprintf(&b, "DESKTOP_BOT_HANDLE=%s\n", p.Spec.BotHandle)
	b.WriteString("\n# Multi-agent shared local group bus\n")
	fmt.Fprintf(&b, "GROUP_BUS_DIR=%s\n", p.GroupBusDir)
	fmt.Fprintf(&b, "GROUP_MODE=%s\n", groupMode)
	fmt.Fprintf(&b, "GROUP_MAX_TURNS=%s\n", groupMaxTurns)
	b.WriteString("\n# Security & network defaults\n")
	fmt.Fprintf(&b, "ALLOW_SHELL=%s\n", allowShell)
	fmt.Fprintf(&b, "WEB_SEARCH=%s\n", webSearch)
	fmt.Fprintf(&b, "LINK_PREFETCH=%s\n", linkPrefetch)
	if proxy != "" {
		fmt.Fprintf(&b, "HTTPS_PROXY=%s\n", proxy)
	}

	// Preserve any custom user-configured keys (e.g. FALLBACK_MODELS, STT_API_KEY, optional chat platforms).
	var extraKeys []string
	for k, v := range oldEnv {
		if !managedEnvKeys[k] && strings.TrimSpace(v) != "" {
			extraKeys = append(extraKeys, k)
		}
	}
	if len(extraKeys) > 0 {
		sort.Strings(extraKeys)
		b.WriteString("\n# Preserved user settings\n")
		for _, k := range extraKeys {
			fmt.Fprintf(&b, "%s=%s\n", k, oldEnv[k])
		}
	}

	tmp := envPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return backupPath, err
	}
	if err := os.Rename(tmp, envPath); err != nil {
		_ = os.Remove(tmp)
		return backupPath, err
	}
	return backupPath, nil
}

func copyExecutableAtomically(srcPath, dstPath string) error {
	if sameCleanPath(srcPath, dstPath) {
		return nil
	}
	if srcInfo, err1 := os.Stat(srcPath); err1 == nil {
		if dstInfo, err2 := os.Stat(dstPath); err2 == nil && os.SameFile(srcInfo, dstInfo) {
			return nil
		}
	}

	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()

	tmpPath := dstPath + ".staging"
	_ = os.Remove(tmpPath)
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, copyErr := io.Copy(out, in); copyErr != nil {
		_ = out.Close()
		_ = os.Remove(tmpPath)
		return copyErr
	}
	if closeErr := out.Close(); closeErr != nil {
		_ = os.Remove(tmpPath)
		return closeErr
	}

	// Try direct atomic rename first; if Windows locks an active .exe, rename existing to .prev first.
	if err := os.Rename(tmpPath, dstPath); err == nil {
		return nil
	}
	prevPath := dstPath + ".prev"
	_ = os.Remove(prevPath)
	if fileExistsRegular(dstPath) {
		if renErr := os.Rename(dstPath, prevPath); renErr != nil {
			_ = os.Remove(tmpPath)
			return renErr
		}
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		if fileExistsRegular(prevPath) {
			_ = os.Rename(prevPath, dstPath)
		}
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func defaultStartHeadlessProcess(exePath, workDir string) error {
	cmd := exec.Command(exePath)
	cmd.Dir = workDir
	procutil.HideWindow(cmd)
	return cmd.Start()
}

func (ins *Installer) tryGracefulShutdown(ctx context.Context, listenAddr, token string) {
	if strings.TrimSpace(listenAddr) == "" || strings.TrimSpace(token) == "" {
		return
	}
	if err := desktop.ValidateLoopbackAddr(listenAddr); err != nil {
		return
	}
	client := ins.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 1200 * time.Millisecond}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://"+listenAddr+"/api/v1/lifecycle/shutdown", nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()

	// Wait briefly for the port to close so file handles are released cleanly.
	deadline := time.Now().Add(1800 * time.Millisecond)
	for time.Now().Before(deadline) {
		conn, dialErr := net.DialTimeout("tcp", listenAddr, 150*time.Millisecond)
		if dialErr != nil {
			return
		}
		_ = conn.Close()
		time.Sleep(120 * time.Millisecond)
	}
}

func (ins *Installer) waitHealthOnline(ctx context.Context, listenAddr string, maxWait time.Duration) bool {
	client := ins.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 800 * time.Millisecond}
	}
	deadline := time.Now().Add(maxWait)
	url := "http://" + listenAddr + "/api/v1/health"
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err == nil {
			if resp, doErr := client.Do(req); doErr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return true
				}
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	return false
}

func readSimpleEnvMap(path string) map[string]string {
	out := make(map[string]string)
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if k != "" {
			out[k] = v
		}
	}
	return out
}

func existingDesktopTokenInRoot(root string) string {
	for _, spec := range BuiltinEngines() {
		envMap := readSimpleEnvMap(filepath.Join(root, spec.FolderName, ".env"))
		if tok := strings.TrimSpace(envMap["DESKTOP_TOKEN"]); tok != "" {
			return tok
		}
	}
	return ""
}

// ExistingEngineState summarizes any pre-existing installation under root for UI prefilling
// without exposing stored secret values.
type ExistingEngineState struct {
	Installed bool   `json:"installed"`
	BinPath   string `json:"bin_path,omitempty"`
	Port      int    `json:"port,omitempty"`
	AutoStart bool   `json:"auto_start"`
	Running   bool   `json:"running"`
}

// InspectExistingRoot checks root for previously installed engine folders and autostart status.
func InspectExistingRoot(ctx context.Context, root string, auto AutoStarter) (states map[string]ExistingEngineState, hasExistingToken bool) {
	states = make(map[string]ExistingEngineState)
	if strings.TrimSpace(root) == "" {
		return states, false
	}
	client := &http.Client{Timeout: 400 * time.Millisecond}
	for _, spec := range BuiltinEngines() {
		envPath := filepath.Join(root, spec.FolderName, ".env")
		if !fileExistsRegular(envPath) {
			continue
		}
		envMap := readSimpleEnvMap(envPath)
		if strings.TrimSpace(envMap["DESKTOP_TOKEN"]) != "" {
			hasExistingToken = true
		}
		st := ExistingEngineState{
			Installed: true,
			BinPath:   strings.TrimSpace(envMap[spec.BinEnvKey]),
			Port:      spec.DefaultPort,
		}
		if listen := strings.TrimSpace(envMap["DESKTOP_LISTEN"]); listen != "" {
			if _, portStr, err := net.SplitHostPort(listen); err == nil {
				if p, pErr := strconv.Atoi(portStr); pErr == nil && p > 0 {
					st.Port = p
				}
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listen+"/api/v1/health", nil)
			if err == nil {
				if resp, doErr := client.Do(req); doErr == nil {
					_ = resp.Body.Close()
					st.Running = resp.StatusCode == http.StatusOK
				}
			}
		}
		if auto != nil {
			_, enabled, _ := auto.Get(AutoStartEntryName(spec.ID))
			st.AutoStart = enabled
		}
		states[spec.ID] = st
	}
	return states, hasExistingToken
}

func sameCleanPath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}
