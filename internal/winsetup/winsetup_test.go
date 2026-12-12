package winsetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeAutoStarter struct {
	entries map[string]string
}

func newFakeAutoStarter() *fakeAutoStarter {
	return &fakeAutoStarter{entries: make(map[string]string)}
}

func (f *fakeAutoStarter) Set(entryName, exePath string, enable bool) error {
	if enable {
		f.entries[entryName] = exePath
	} else {
		delete(f.entries, entryName)
	}
	return nil
}

func (f *fakeAutoStarter) Get(entryName string) (string, bool, error) {
	v, ok := f.entries[entryName]
	return v, ok && v != "", nil
}

func TestDetectorWindowsLocationsAndTargetNames(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	localApp := filepath.Join(tmp, "LocalAppData")
	appData := filepath.Join(tmp, "AppData")

	// 1. Official standalone npm Codex CLI is detected, while bundled Store/VSCode extension paths are ignored for compliance.
	codexNPM := filepath.Join(appData, "npm", "codex.cmd")
	if err := os.MkdirAll(filepath.Dir(codexNPM), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexNPM, []byte("@echo off"), 0o755); err != nil {
		t.Fatal(err)
	}
	codexVSCodeExt := filepath.Join(home, ".vscode", "extensions", "openai.chatgpt-1.0.0", "bin", "windows-x86_64", "codex.exe")
	if err := os.MkdirAll(filepath.Dir(codexVSCodeExt), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexVSCodeExt, []byte("MZ-ext-codex"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 2. Simulate GUI-only Antigravity desktop app (no agy.exe yet)
	agyGUI := filepath.Join(localApp, "Programs", "antigravity", "Antigravity.exe")
	if err := os.MkdirAll(filepath.Dir(agyGUI), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agyGUI, []byte("MZ-fake-agy-gui"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 3. Simulate npm global OpenCode CLI
	ocBin := filepath.Join(appData, "npm", "opencode.cmd")
	if err := os.MkdirAll(filepath.Dir(ocBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ocBin, []byte("@echo off"), 0o755); err != nil {
		t.Fatal(err)
	}

	det := &Detector{
		GOOS:         "windows",
		GOARCH:       "amd64",
		HomeDir:      home,
		LocalAppData: localApp,
		AppData:      appData,
		LookPath: func(file string) (string, error) {
			return "", errors.New("not in PATH")
		},
		ProbeVersion: func(ctx context.Context, binPath string) string {
			if binPath == codexNPM {
				return "codex-cli 0.177.1"
			}
			return "1.0.0"
		},
	}

	found := det.DetectAll(context.Background())
	if len(found) != 4 {
		t.Fatalf("expected 4 catalog entries, got %d", len(found))
	}

	byID := make(map[string]DetectedEngine)
	for _, item := range found {
		byID[item.Spec.ID] = item
	}

	if c := byID["codex"]; !c.Found || c.BinPath != codexNPM || c.Version != "codex-cli 0.177.1" || c.TargetBinary != "codex-bot-windows-amd64.exe" {
		t.Fatalf("unexpected codex detection (expected official npm CLI): %+v", c)
	}
	if a := byID["agy"]; a.Found || !a.DesktopAppOnly || a.TargetBinary != "agy-bot-windows-amd64.exe" {
		t.Fatalf("expected agy DesktopAppOnly=true and TargetBinary=agy-bot-windows-amd64.exe, got %+v", a)
	}
	if o := byID["opencode"]; !o.Found || o.BinPath != ocBin || o.TargetBinary != "opencode-bot-windows-amd64.exe" {
		t.Fatalf("unexpected opencode detection: %+v", o)
	}
	if g := byID["grok"]; g.Found || g.TargetBinary != "grok-bot-windows-amd64.exe" {
		t.Fatalf("expected grok Found=false, got %+v", g)
	}
}

func TestInstallerDeployBackupAndManifest(t *testing.T) {
	tmp := t.TempDir()
	srcExe := filepath.Join(tmp, "agent-bot-windows-amd64.exe")
	if err := os.WriteFile(srcExe, []byte("MZ-agent-bot-binary-payload"), 0o755); err != nil {
		t.Fatal(err)
	}

	installRoot := filepath.Join(tmp, "AgentBot")
	manifestPath := filepath.Join(tmp, "discovery", "instances.json")
	auto := newFakeAutoStarter()
	var started []string

	// Stand up two local health servers simulating the newly spawned daemons on their ports.
	healthMux := http.NewServeMux()
	healthMux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	srv1 := httptest.NewServer(healthMux)
	defer srv1.Close()
	srv2 := httptest.NewServer(healthMux)
	defer srv2.Close()

	portOf := func(rawURL string) int {
		parts := strings.Split(rawURL, ":")
		var p int
		for _, ch := range parts[len(parts)-1] {
			p = p*10 + int(ch-'0')
		}
		return p
	}
	p1 := portOf(srv1.URL)
	p2 := portOf(srv2.URL)

	ins := &Installer{
		SourceExe:    srcExe,
		GOOS:         "windows",
		GOARCH:       "amd64",
		ManifestPath: manifestPath,
		AutoStarter:  auto,
		StartProcess: func(exePath, workDir string) error {
			started = append(started, exePath)
			return nil
		},
		Now: func() time.Time {
			return time.Date(2026, 12, 12, 15, 30, 0, 0, time.UTC)
		},
	}

	res, err := ins.Install(context.Background(), InstallRequest{
		InstallRoot:  installRoot,
		DesktopToken: "ab_local_unit_test_placeholder_token",
		HTTPSProxy:   "http://127.0.0.1:7890",
		AutoStart:    true,
		StartNow:     true,
		Selections: []EngineSelection{
			{ID: "codex", BinPath: `C:\Fake\codex.exe`, Port: p1},
			{ID: "agy", BinPath: `C:\Fake\agy.exe`, Port: p2},
		},
	})
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("expected 2 installed items, got %d", len(res.Items))
	}

	codexExe := filepath.Join(installRoot, "codex-bot", "codex-bot-windows-amd64.exe")
	agyExe := filepath.Join(installRoot, "agy-bot", "agy-bot-windows-amd64.exe")
	if !fileExistsRegular(codexExe) || !fileExistsRegular(agyExe) {
		t.Fatalf("expected renamed binaries at %s and %s", codexExe, agyExe)
	}
	if len(started) != 2 {
		t.Fatalf("expected 2 headless starts, got %v", started)
	}
	if !res.Items[0].Running || !res.Items[1].Running {
		t.Fatalf("expected health checks to report Running=true: %+v", res.Items)
	}

	// Verify HKCU autostart entries
	if got, ok, _ := auto.Get("AgentBot-codex"); !ok || got != codexExe {
		t.Fatalf("unexpected codex autostart entry: ok=%v path=%q", ok, got)
	}
	if got, ok, _ := auto.Get("AgentBot-agy"); !ok || got != agyExe {
		t.Fatalf("unexpected agy autostart entry: ok=%v path=%q", ok, got)
	}

	// Verify .env content
	agyEnvPath := filepath.Join(installRoot, "agy-bot", ".env")
	agyEnvMap := readSimpleEnvMap(agyEnvPath)
	if agyEnvMap["BOT_ENGINE"] != "antigravity" || agyEnvMap["AGY_BIN"] != `C:\Fake\agy.exe` || agyEnvMap["HTTPS_PROXY"] != "http://127.0.0.1:7890" {
		t.Fatalf("unexpected agy .env values: %+v", agyEnvMap)
	}

	// Append a custom user setting to agy .env and re-run install with empty DesktopToken:
	// verify .env.bak is created, existing token is preserved, and custom setting survives.
	f, err := os.OpenFile(agyEnvPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("\nFALLBACK_MODELS=gemini-4-carbon-medium\n")
	_ = f.Close()

	res2, err := ins.Install(context.Background(), InstallRequest{
		InstallRoot: installRoot,
		AutoStart:   false,
		StartNow:    false,
		Selections: []EngineSelection{
			{ID: "agy", BinPath: `C:\Fake\agy-v2.exe`, Port: p2},
		},
	})
	if err != nil {
		t.Fatalf("second Install failed: %v", err)
	}
	if res2.Items[0].EnvBackup == "" || !fileExistsRegular(res2.Items[0].EnvBackup) {
		t.Fatalf("expected .env.bak backup on overwrite, got %q", res2.Items[0].EnvBackup)
	}
	agyEnvAfter := readSimpleEnvMap(agyEnvPath)
	if agyEnvAfter["DESKTOP_TOKEN"] != "ab_local_unit_test_placeholder_token" {
		t.Fatalf("expected existing DESKTOP_TOKEN to be preserved when omitted, got %q", agyEnvAfter["DESKTOP_TOKEN"])
	}
	if agyEnvAfter["FALLBACK_MODELS"] != "gemini-4-carbon-medium" {
		t.Fatalf("expected custom FALLBACK_MODELS to be preserved, got %+v", agyEnvAfter)
	}
	if _, ok, _ := auto.Get("AgentBot-agy"); ok {
		t.Fatal("expected AgentBot-agy autostart to be removed when AutoStart=false")
	}

	// Verify discovery manifest contains both codex (from first run) and agy (updated), and zero secrets.
	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if strings.Contains(string(rawManifest), "ab_local_unit_test_placeholder_token") {
		t.Fatal("manifest must not store raw DESKTOP_TOKEN secret")
	}
	m, err := LoadManifest(manifestPath)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if len(m.Instances) != 2 || m.Instances[0].ID != "codex" || m.Instances[1].ID != "agy" {
		t.Fatalf("unexpected manifest instances: %+v", m.Instances)
	}

	// Duplicate ports must be rejected.
	_, dupErr := ins.Install(context.Background(), InstallRequest{
		InstallRoot: installRoot,
		Selections: []EngineSelection{
			{ID: "codex", Port: 18799},
			{ID: "agy", Port: 18799},
		},
	})
	if dupErr == nil {
		t.Fatal("expected error when two engines share the same local port")
	}
}

func TestWizardServerAuthAndInstallFlow(t *testing.T) {
	tmp := t.TempDir()
	srcExe := filepath.Join(tmp, "agent-bot.exe")
	if err := os.WriteFile(srcExe, []byte("MZ-wizard-test"), 0o755); err != nil {
		t.Fatal(err)
	}

	det := &Detector{
		GOOS:         "windows",
		GOARCH:       "amd64",
		LookPath:     func(string) (string, error) { return `C:\Tools\codex.exe`, nil },
		ProbeVersion: func(context.Context, string) string { return "0.128.0" },
	}
	ins := &Installer{
		SourceExe:    srcExe,
		GOOS:         "windows",
		GOARCH:       "amd64",
		ManifestPath: filepath.Join(tmp, "instances.json"),
		AutoStarter:  newFakeAutoStarter(),
		StartProcess: func(string, string) error { return nil },
	}
	ws, err := NewWizardServer("v0.8.1", det, ins)
	if err != nil {
		t.Fatalf("NewWizardServer: %v", err)
	}
	srv := httptest.NewServer(ws.HTTPHandler())
	defer srv.Close()

	// Missing token -> 401
	r1, err := http.Get(srv.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	_ = r1.Body.Close()
	if r1.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without session token, got %d", r1.StatusCode)
	}

	// Evil Origin -> 403
	evilReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/state", nil)
	evilReq.Header.Set("X-Setup-Token", ws.SessionToken)
	evilReq.Header.Set("Origin", "https://attacker.example")
	r2, err := http.DefaultClient.Do(evilReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin call, got %d", r2.StatusCode)
	}

	// Valid state fetch
	stReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/state", nil)
	stReq.Header.Set("X-Setup-Token", ws.SessionToken)
	r3, err := http.DefaultClient.Do(stReq)
	if err != nil {
		t.Fatal(err)
	}
	defer r3.Body.Close()
	if r3.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/state, got %d", r3.StatusCode)
	}

	// Valid install POST
	installBody, _ := json.Marshal(InstallRequest{
		InstallRoot:  filepath.Join(tmp, "Bots"),
		DesktopToken: "ab_local_test_only",
		AutoStart:    true,
		StartNow:     false,
		Selections: []EngineSelection{
			{ID: "codex", BinPath: `C:\Tools\codex.exe`, Port: 18791},
		},
	})
	inReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/install", bytes.NewReader(installBody))
	inReq.Header.Set("X-Setup-Token", ws.SessionToken)
	inReq.Header.Set("Content-Type", "application/json")
	r4, err := http.DefaultClient.Do(inReq)
	if err != nil {
		t.Fatal(err)
	}
	defer r4.Body.Close()
	if r4.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/install, got %d", r4.StatusCode)
	}
	var out InstallResult
	if err := json.NewDecoder(r4.Body).Decode(&out); err != nil {
		t.Fatalf("decode InstallResult: %v", err)
	}
	if len(out.Items) != 1 || out.Items[0].ID != "codex" {
		t.Fatalf("unexpected install result: %+v", out)
	}
}

func TestAppIconAndSysoGeneration(t *testing.T) {
	pngBytes, err := RenderAppIconPNG(64)
	if err != nil || len(pngBytes) < 128 {
		t.Fatalf("RenderAppIconPNG failed: len=%d err=%v", len(pngBytes), err)
	}
	icoBytes, err := BuildAppICO()
	if err != nil || len(icoBytes) < 256 {
		t.Fatalf("BuildAppICO failed: len=%d err=%v", len(icoBytes), err)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		syso, err := BuildWindowsResourceSyso(arch)
		if err != nil || len(syso) < 512 {
			t.Fatalf("BuildWindowsResourceSyso(%s) failed: len=%d err=%v", arch, len(syso), err)
		}
	}
}
