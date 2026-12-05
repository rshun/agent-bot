// Package sandbox writes the grok sandbox profile that limits which directories Grok can touch.
package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// ProfileName is the custom profile passed to grok with --sandbox.
const ProfileName = "agentbot"

// marker is the first line of a profile file the bot owns and may rewrite.
const marker = "# managed by agent-bot; do not edit"

var legacyMarkers = []string{
	marker,
	"# managed by grok-bot; do not edit",
	"# managed by codex-bot; do not edit",
}

func hasManagedMarker(raw string) bool {
	for _, m := range legacyMarkers {
		if strings.HasPrefix(raw, m+"\n") || strings.HasPrefix(raw, m+"\r\n") {
			return true
		}
	}
	return false
}

// ErrUnmanaged means the profile file exists but was not written by the bot.
var ErrUnmanaged = errors.New("sandbox.toml 不是 bot 生成的")

// ErrDenyUnavailable means grok cannot enforce the deny list here, so the
// profile was written without it and file tools must stay off.
var ErrDenyUnavailable = errors.New("deny list cannot be enforced")

// BwrapAvailable reports whether grok can enforce a deny list: on Linux it needs bubblewrap.
func BwrapAvailable() bool {
	if runtime.GOOS != "linux" {
		return true
	}
	_, err := exec.LookPath("bwrap")
	return err == nil
}

// systemPaths may never be granted, nor any directory above or below them.
var systemPaths = []string{"/etc", "/proc", "/sys", "/dev", "/boot", "/root"}

// Policy holds the paths that must stay out of Grok's reach.
// MediaDir is an optional bot-managed subdirectory (e.g. <DATA_DIR>/media) whose regular
// media files may be sent to chats while keeping the rest of DataDir (bot.db, inbox, workspace) sealed.
type Policy struct {
	Home        string
	EngineHome  string
	DataDir     string
	MediaDir    string
	GroupBusDir string
	EnvFile     string
	AuthPath    string
	BotBin      string
}

// EngineDirs returns all CLI state directories guarded by the sandbox policy.
func (p Policy) EngineDirs() []string {
	var dirs []string
	if p.EngineHome != "" {
		dirs = append(dirs, p.EngineHome)
	}
	if p.Home != "" {
		dirs = append(dirs,
			filepath.Join(p.Home, ".grok"),
			filepath.Join(p.Home, ".codex"),
			filepath.Join(p.Home, ".gemini"),
			filepath.Join(p.Home, ".opencode"),
			filepath.Join(p.Home, ".config", "opencode"),
			filepath.Join(p.Home, ".local", "share", "opencode"),
		)
	}
	return dirs
}

// Supported reports whether grok can enforce a sandbox on this OS.
func Supported() bool {
	return runtime.GOOS == "linux" || runtime.GOOS == "darwin"
}

// CheckDir validates a directory before it is granted and returns its real path.
// Error messages are meant for the chat user.
func (p Policy) CheckDir(raw string) (string, error) {
	if raw != strings.TrimSpace(raw) {
		return "", fmt.Errorf("路径首尾不能有空格。")
	}
	if !utf8.ValidString(raw) || strings.ContainsAny(raw, `"*?[`) || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("路径里不能有引号、通配符或控制字符。")
	}
	if !filepath.IsAbs(raw) {
		return "", fmt.Errorf("请写绝对路径，例如 /srv/notes。")
	}
	real, err := filepath.EvalSymlinks(filepath.Clean(raw))
	if err != nil {
		return "", fmt.Errorf("找不到这个目录。")
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", fmt.Errorf("找不到这个目录。")
	}
	if !info.IsDir() {
		return "", fmt.Errorf("这不是目录。")
	}
	if real == string(filepath.Separator) || real == filepath.VolumeName(real)+string(filepath.Separator) {
		return "", fmt.Errorf("不能开放根目录。")
	}
	guarded := append([]string(nil), systemPaths...)
	guarded = append(guarded, p.EngineDirs()...)
	guarded = append(guarded, filepath.Join(p.Home, ".ssh"), p.DataDir, p.GroupBusDir)
	for _, item := range guarded {
		if item == "" {
			continue
		}
		item = resolve(item)
		if within(real, item) || within(item, real) {
			return "", fmt.Errorf("不能开放 %s 及其上下级目录。", item)
		}
	}
	// The env file and bot executable only block the directories that contain them.
	if p.EnvFile != "" && within(resolve(p.EnvFile), real) {
		return "", fmt.Errorf("这个目录包含 bot 的环境文件，不能开放。")
	}
	if p.BotBin != "" && within(resolve(p.BotBin), real) {
		return "", fmt.Errorf("这个目录包含 bot 的程序文件，不能开放。")
	}
	return real, nil
}

// Deny lists what Grok may not read: paths, plus "**/" patterns that match by
// file name anywhere. The sandbox profile and CheckSendable both use it, so the
// bot never sends a file the sandbox would refuse to read.
func (p Policy) Deny() []string {
	all := []string{
		p.AuthPath,
		filepath.Join(p.Home, ".ssh"),
		p.EnvFile,
		filepath.Join(p.DataDir, "bot.db"),
		filepath.Join(p.DataDir, "bot.db-wal"),
		filepath.Join(p.DataDir, "bot.db-shm"),
		"**/.env",
		"**/*.pem",
	}
	if p.GroupBusDir != "" {
		all = append(all,
			filepath.Join(p.GroupBusDir, "group.db"),
			filepath.Join(p.GroupBusDir, "group.db-wal"),
			filepath.Join(p.GroupBusDir, "group.db-shm"),
		)
	}
	deny := all[:0]
	for _, item := range all {
		if item != "" {
			deny = append(deny, item)
		}
	}
	return deny
}

// resolve follows symlinks when the path exists so comparisons use real paths.
func resolve(path string) string {
	path = filepath.Clean(path)
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

// within reports whether path is dir or below it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// Render returns the full sandbox.toml content. Grok may read whatever the
// service user can read, minus deny, and write only to readWrite.
func Render(readWrite []string, p Policy) string {
	return render(readWrite, p, true)
}

// render leaves out the deny list when grok cannot enforce it; grok refuses
// to start a profile whose deny list it cannot apply.
func render(readWrite []string, p Policy, withDeny bool) string {
	rw := append([]string(nil), readWrite...)
	if p.MediaDir != "" {
		found := false
		for _, item := range rw {
			if item == p.MediaDir {
				found = true
				break
			}
		}
		if !found {
			rw = append(rw, p.MediaDir)
		}
	}
	var b strings.Builder
	b.WriteString(marker + "\n")
	b.WriteString("[profiles." + ProfileName + "]\n")
	b.WriteString("extends = \"read-only\"\n")
	// MCP servers run as child processes and still need the network.
	b.WriteString("restrict_network = false\n")
	b.WriteString("read_write = " + tomlList(rw) + "\n")
	if withDeny {
		b.WriteString("deny = " + tomlList(p.Deny()) + "\n")
	}
	return b.String()
}

func tomlList(items []string) string {
	quoted := make([]string, 0, len(items))
	for _, item := range items {
		if item == "" {
			continue
		}
		item = strings.ReplaceAll(item, `\`, `\\`)
		item = strings.ReplaceAll(item, `"`, `\"`)
		quoted = append(quoted, `"`+item+`"`)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// Manager keeps the profile file in step with the granted directories.
type Manager struct {
	Path    string
	Policy  Policy
	Enabled bool
	// DenyAvailable reports whether grok can enforce the deny list; nil means it can.
	DenyAvailable func() bool

	mu sync.Mutex
}

// Sync rewrites the profile file. It refuses to replace a file the bot did not write.
func (m *Manager) Sync(readWrite []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	current, err := os.ReadFile(m.Path)
	switch {
	case err == nil:
		if !hasManagedMarker(string(current)) {
			return ErrUnmanaged
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	withDeny := m.DenyAvailable == nil || m.DenyAvailable()
	content := render(readWrite, m.Policy, withDeny)
	if string(current) != content {
		if err := m.write(content); err != nil {
			return err
		}
	}
	if !withDeny {
		return ErrDenyUnavailable
	}
	return nil
}

// write replaces the profile file atomically.
func (m *Manager) write(content string) error {
	if err := os.MkdirAll(filepath.Dir(m.Path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(m.Path), ".sandbox-*.toml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), m.Path)
}
