// Package winsetup implements AI CLI auto-discovery, per-engine directory and .env
// provisioning, binary copying/renaming, Windows HKCU autostart registration,
// desktop client instance discovery manifests, and a local Edge-App setup wizard.
package winsetup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/procutil"
)

// EngineSpec defines one supported AI backend in the setup catalog.
// Adding a future engine (such as WorkBuddy) only requires appending an entry to BuiltinEngines.
type EngineSpec struct {
	ID           string `json:"id"`            // short slug used in folder/binary prefix: "codex", "agy", "opencode", "grok"
	Engine       string `json:"engine"`        // BOT_ENGINE value: "codex", "antigravity", "opencode", "grok"
	DisplayName  string `json:"display_name"`  // UI title
	Description  string `json:"description"`   // concise capability summary
	FolderName   string `json:"folder_name"`   // e.g. "codex-bot", "agy-bot"
	BinaryPrefix string `json:"binary_prefix"` // e.g. "codex-bot", "agy-bot"
	BinEnvKey    string `json:"bin_env_key"`   // e.g. "CODEX_BIN", "AGY_BIN"
	DefaultBin   string `json:"default_bin"`   // e.g. "codex", "agy"
	DefaultModel string `json:"default_model"` // e.g. "auto"
	DefaultPort  int    `json:"default_port"`  // e.g. 18791..18794
	BotName      string `json:"bot_name"`      // DESKTOP_BOT_NAME
	BotHandle    string `json:"bot_handle"`    // DESKTOP_BOT_HANDLE
	InstallCmd   string `json:"install_cmd"`   // official Windows CLI install command hint
	InstallNote  string `json:"install_note"`  // brief setup hint when CLI is missing
}

// BuiltinEngines returns the ordered catalog of supported AI engines.
func BuiltinEngines() []EngineSpec {
	return []EngineSpec{
		{
			ID:           "codex",
			Engine:       "codex",
			DisplayName:  "OpenAI Codex",
			Description:  "驱动 OpenAI Codex 官方独立命令行引擎 (@openai/codex)",
			FolderName:   "codex-bot",
			BinaryPrefix: "codex-bot",
			BinEnvKey:    "CODEX_BIN",
			DefaultBin:   "codex",
			DefaultModel: "auto",
			DefaultPort:  18791,
			BotName:      "Codex",
			BotHandle:    "@codex",
			InstallCmd:   "npm install -g @openai/codex",
			InstallNote:  "请通过 npm 安装官方独立 @openai/codex CLI 并完成登录（或配置 OPENAI_API_KEY）。",
		},
		{
			ID:           "agy",
			Engine:       "antigravity",
			DisplayName:  "Google Antigravity",
			Description:  "驱动 Google Antigravity 官方终端引擎 (agy CLI)",
			FolderName:   "agy-bot",
			BinaryPrefix: "agy-bot",
			BinEnvKey:    "AGY_BIN",
			DefaultBin:   "agy",
			DefaultModel: "auto",
			DefaultPort:  18792,
			BotName:      "Antigravity",
			BotHandle:    "@antigravity",
			InstallCmd:   "irm https://antigravity.google/cli/install.ps1 | iex",
			InstallNote:  "图形版 Antigravity 不含无头 CLI，请在 PowerShell 运行上方官方脚本安装并执行一次 agy 完成登录。",
		},
		{
			ID:           "opencode",
			Engine:       "opencode",
			DisplayName:  "OpenCode",
			Description:  "支持 DeepSeek、Kimi、GLM、Claude、Ollama 等 75+ 模型供应商 (opencode CLI)",
			FolderName:   "opencode-bot",
			BinaryPrefix: "opencode-bot",
			BinEnvKey:    "OPENCODE_BIN",
			DefaultBin:   "opencode",
			DefaultModel: "auto",
			DefaultPort:  18793,
			BotName:      "OpenCode",
			BotHandle:    "@opencode",
			InstallCmd:   "npm install -g @opencode/cli@latest",
			InstallNote:  "安装后在终端运行一次 opencode auth login 配置所需模型供应商。",
		},
		{
			ID:           "grok",
			Engine:       "grok",
			DisplayName:  "xAI Grok",
			Description:  "驱动 xAI Grok 官方命令行引擎 (grok CLI)",
			FolderName:   "grok-bot",
			BinaryPrefix: "grok-bot",
			BinEnvKey:    "GROK_BIN",
			DefaultBin:   "grok",
			DefaultModel: "auto",
			DefaultPort:  18794,
			BotName:      "Grok",
			BotHandle:    "@grok",
			InstallCmd:   "npm install -g @xai/grok",
			InstallNote:  "需安装官方 grok CLI 并完成一次账号登录。",
		},
	}
}

// TargetBinaryName builds the renamed per-AI executable filename, such as
// "agy-bot-windows-amd64.exe" or "codex-bot-windows-amd64.exe".
func TargetBinaryName(spec EngineSpec, goos, goarch string) string {
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	prefix := strings.TrimSpace(spec.BinaryPrefix)
	if prefix == "" {
		prefix = spec.ID + "-bot"
	}
	name := fmt.Sprintf("%s-%s-%s", prefix, strings.ToLower(goos), strings.ToLower(goarch))
	if strings.EqualFold(goos, "windows") {
		name += ".exe"
	}
	return name
}

// EngineSpecByID looks up a catalog entry by short ID ("agy") or BOT_ENGINE name ("antigravity").
func EngineSpecByID(idOrEngine string) (EngineSpec, bool) {
	key := strings.ToLower(strings.TrimSpace(idOrEngine))
	for _, s := range BuiltinEngines() {
		if s.ID == key || s.Engine == key || s.FolderName == key {
			return s, true
		}
	}
	return EngineSpec{}, false
}

// DetectedEngine summarizes discovery results for one catalog entry on the host machine.
type DetectedEngine struct {
	Spec           EngineSpec `json:"spec"`
	Found          bool       `json:"found"`
	BinPath        string     `json:"bin_path"`
	Version        string     `json:"version,omitempty"`
	Source         string     `json:"source,omitempty"`
	DesktopAppOnly bool       `json:"desktop_app_only,omitempty"`
	Note           string     `json:"note,omitempty"`
	TargetBinary   string     `json:"target_binary"`
}

// Detector probes the host environment for installed AI CLIs.
type Detector struct {
	GOOS         string
	GOARCH       string
	HomeDir      string
	LocalAppData string
	AppData      string
	ProgramFiles string
	LookPath     func(file string) (string, error)
	ProbeVersion func(ctx context.Context, binPath string) string
}

// NewDetector returns a Detector initialized from the current host environment.
func NewDetector() *Detector {
	home, _ := os.UserHomeDir()
	localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
	if localAppData == "" && home != "" && runtime.GOOS == "windows" {
		localAppData = filepath.Join(home, "AppData", "Local")
	}
	appData := strings.TrimSpace(os.Getenv("APPDATA"))
	if appData == "" && home != "" && runtime.GOOS == "windows" {
		appData = filepath.Join(home, "AppData", "Roaming")
	}
	progFiles := strings.TrimSpace(os.Getenv("ProgramFiles"))
	return &Detector{
		GOOS:         runtime.GOOS,
		GOARCH:       runtime.GOARCH,
		HomeDir:      home,
		LocalAppData: localAppData,
		AppData:      appData,
		ProgramFiles: progFiles,
		LookPath:     exec.LookPath,
		ProbeVersion: defaultProbeVersion,
	}
}

// DetectAll scans all built-in AI engines concurrently so UI startup stays snappy.
func (d *Detector) DetectAll(ctx context.Context) []DetectedEngine {
	if d == nil {
		d = NewDetector()
	}
	specs := BuiltinEngines()
	results := make([]DetectedEngine, len(specs))
	var wg sync.WaitGroup
	for i, spec := range specs {
		wg.Add(1)
		go func(idx int, sp EngineSpec) {
			defer wg.Done()
			results[idx] = d.detectOne(ctx, sp)
		}(i, spec)
	}
	wg.Wait()
	return results
}

type candidateBin struct {
	path   string
	source string
}

func (d *Detector) detectOne(ctx context.Context, spec EngineSpec) DetectedEngine {
	goos := d.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := d.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	out := DetectedEngine{
		Spec:         spec,
		TargetBinary: TargetBinaryName(spec, goos, goarch),
	}

	probe := d.ProbeVersion
	if probe == nil {
		probe = defaultProbeVersion
	}

	var matched []candidateBin
	seenPaths := make(map[string]bool)
	addMatch := func(p, src string) {
		key := strings.ToLower(filepath.Clean(p))
		if seenPaths[key] {
			return
		}
		seenPaths[key] = true
		matched = append(matched, candidateBin{path: filepath.Clean(p), source: src})
	}

	look := d.LookPath
	if look != nil {
		if p, err := look(spec.DefaultBin); err == nil && strings.TrimSpace(p) != "" {
			if abs, absErr := filepath.Abs(p); absErr == nil {
				p = abs
			}
			addMatch(p, "系统 PATH")
		}
	}

	for _, cand := range d.candidatesFor(spec.ID) {
		if fileExistsRegular(cand.path) {
			addMatch(cand.path, cand.source)
			if len(matched) >= 4 {
				break
			}
		}
	}

	if len(matched) > 0 {
		best := matched[0]
		bestVer := strings.TrimSpace(probe(ctx, best.path))
		// When multiple bundled/installed copies exist (e.g. Microsoft Store AppX vs legacy LocalCache
		// vs VS Code extension), prefer the candidate reporting the highest semantic version.
		for _, cand := range matched[1:] {
			ver := strings.TrimSpace(probe(ctx, cand.path))
			if ver == "" {
				continue
			}
			if bestVer == "" {
				best = cand
				bestVer = ver
				continue
			}
			if cmp, ok := engine.CompareSemver(ver, bestVer); ok && cmp > 0 {
				best = cand
				bestVer = ver
			}
		}
		out.Found = true
		out.BinPath = best.path
		out.Source = best.source
		out.Version = bestVer
		return out
	}

	// Check if a GUI-only installation is present so we can show a tailored hint.
	if spec.ID == "agy" && d.hasAntigravityDesktopApp() {
		out.DesktopAppOnly = true
		out.Note = "已检测到 Antigravity 图形桌面版，但尚未安装终端 CLI (agy.exe)。执行官方安装命令后点击“重新检测”即可勾选。"
	} else {
		out.Note = spec.InstallNote
	}
	return out
}

func (d *Detector) hasAntigravityDesktopApp() bool {
	var paths []string
	if d.LocalAppData != "" {
		paths = append(paths, filepath.Join(d.LocalAppData, "Programs", "antigravity", "Antigravity.exe"))
	}
	if d.ProgramFiles != "" {
		paths = append(paths, filepath.Join(d.ProgramFiles, "Antigravity", "Antigravity.exe"))
	}
	for _, p := range paths {
		if fileExistsRegular(p) {
			return true
		}
	}
	return false
}

func (d *Detector) candidatesFor(id string) []candidateBin {
	var list []candidateBin
	add := func(p, src string) {
		if strings.TrimSpace(p) != "" {
			list = append(list, candidateBin{path: filepath.Clean(p), source: src})
		}
	}

	switch id {
	case "codex":
		if d.AppData != "" {
			add(filepath.Join(d.AppData, "npm", "codex.cmd"), "npm 全局目录")
			add(filepath.Join(d.AppData, "npm", "codex.exe"), "npm 全局目录")
		}
		if d.LocalAppData != "" {
			add(filepath.Join(d.LocalAppData, "Programs", "codex", "codex.exe"), "本地程序目录")
		}
		if d.HomeDir != "" {
			add(filepath.Join(d.HomeDir, ".npm-global", "bin", "codex.cmd"), "npm 用户目录")
			add(filepath.Join(d.HomeDir, ".npm-global", "bin", "codex"), "npm 用户目录")
			add(filepath.Join(d.HomeDir, "scoop", "shims", "codex.exe"), "Scoop")
			add(filepath.Join(d.HomeDir, "scoop", "shims", "codex.cmd"), "Scoop")
		}

	case "agy":
		if d.LocalAppData != "" {
			add(filepath.Join(d.LocalAppData, "agy", "bin", "agy.exe"), "Antigravity CLI 官方目录")
			add(filepath.Join(d.LocalAppData, "agy", "bin", "agy.cmd"), "Antigravity CLI 官方目录")
		}
		if d.HomeDir != "" {
			add(filepath.Join(d.HomeDir, ".local", "bin", "agy.exe"), "用户 .local/bin")
			add(filepath.Join(d.HomeDir, ".local", "bin", "agy"), "用户 .local/bin")
		}
		if d.AppData != "" {
			add(filepath.Join(d.AppData, "npm", "agy.cmd"), "npm 全局目录")
		}

	case "opencode":
		if d.AppData != "" {
			add(filepath.Join(d.AppData, "npm", "opencode.cmd"), "npm 全局目录")
			add(filepath.Join(d.AppData, "npm", "opencode.exe"), "npm 全局目录")
		}
		if d.LocalAppData != "" {
			add(filepath.Join(d.LocalAppData, "opencode", "bin", "opencode.exe"), "OpenCode 本地目录")
			add(filepath.Join(d.LocalAppData, "Programs", "opencode", "opencode.exe"), "本地程序目录")
		}
		if d.HomeDir != "" {
			add(filepath.Join(d.HomeDir, ".opencode", "bin", "opencode.exe"), "用户 .opencode/bin")
			add(filepath.Join(d.HomeDir, ".opencode", "bin", "opencode"), "用户 .opencode/bin")
			add(filepath.Join(d.HomeDir, "scoop", "shims", "opencode.exe"), "Scoop")
			add(filepath.Join(d.HomeDir, ".npm-global", "bin", "opencode"), "npm 用户目录")
		}

	case "grok":
		if d.AppData != "" {
			add(filepath.Join(d.AppData, "npm", "grok.cmd"), "npm 全局目录")
			add(filepath.Join(d.AppData, "npm", "grok.exe"), "npm 全局目录")
		}
		if d.LocalAppData != "" {
			add(filepath.Join(d.LocalAppData, "grok", "bin", "grok.exe"), "Grok 本地目录")
		}
		if d.HomeDir != "" {
			add(filepath.Join(d.HomeDir, ".local", "bin", "grok.exe"), "用户 .local/bin")
			add(filepath.Join(d.HomeDir, ".local", "bin", "grok"), "用户 .local/bin")
			add(filepath.Join(d.HomeDir, ".npm-global", "bin", "grok"), "npm 用户目录")
		}
	}
	return list
}

func defaultProbeVersion(ctx context.Context, binPath string) string {
	if strings.TrimSpace(binPath) == "" {
		return ""
	}
	runCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, binPath, "--version")
	procutil.HideWindow(cmd)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil && out.Len() == 0 {
		return ""
	}
	line := strings.TrimSpace(out.String())
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	if len(line) > 80 {
		line = line[:80]
	}
	return line
}

func fileExistsRegular(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}
