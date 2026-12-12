package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/sandbox"
	"github.com/rshun/agent-bot/internal/store"
)

const dirUsage = `用法：
/dir
    查看可写目录
/dir add rw /绝对路径
    允许写入目录
/dir del /绝对路径
    取消写入权限
也可以直接说"允许写入 /srv/out"或"取消 /srv/out 的写入权限"。`

const readNotNeeded = "读取由系统权限控制，不需要开放。"

const resetReminder = "提示：这个聊天的会话创建于开启文件功能之前，发送 /reset 后才能读写本机文件（会清空这个聊天的上下文）。"

func (s *Service) dirCommand(ctx context.Context, in platform.Inbound, arg string) (string, error) {
	if arg == "" || arg == "list" {
		return s.dirList(ctx, in)
	}
	fields := strings.SplitN(arg, " ", 3)
	switch {
	case fields[0] == "add" && len(fields) == 3 && fields[1] == "ro":
		return readNotNeeded, nil
	case fields[0] == "add" && len(fields) == 3 && fields[1] == "rw":
		path, err := s.grantDirForChat(ctx, in.Platform, in.ChatID, fields[2])
		if err != nil {
			return err.Error(), nil
		}
		s.recordAudit(ctx, in, "", "perm", "dir_grant", path, "rw")
		reply := fmt.Sprintf("已添加 %s（可读写）。", path)
		if ready, _, _, reason := s.fileAccessForChat(ctx, in.Platform, in.ChatID); !ready {
			reply += "\n文件功能当前不可用：" + reason
		}
		return reply, nil
	case fields[0] == "del" && len(fields) >= 2:
		path := strings.TrimSpace(strings.TrimPrefix(arg, "del"))
		removed, err := s.revokeDirForChat(ctx, in.Platform, in.ChatID, path)
		if err != nil {
			return "", err
		}
		if !removed {
			return "名单里没有 " + path + "。", nil
		}
		s.recordAudit(ctx, in, "", "perm", "dir_revoke", path, "del")
		return "已移除 " + path + "。", nil
	default:
		return dirUsage, nil
	}
}

func (s *Service) dirList(ctx context.Context, in platform.Inbound) (string, error) {
	rw, err := s.writeDirsForChat(ctx, in.Platform, in.ChatID)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("读取由系统权限控制。\n")
	if len(rw) == 0 {
		b.WriteString("还没有可写目录。")
	} else {
		b.WriteString("可写目录：\n")
		for _, path := range rw {
			fmt.Fprintf(&b, "- %s\n", path)
		}
	}
	ready, _, _, reason := s.fileAccessForChat(ctx, in.Platform, in.ChatID)
	if !ready {
		b.WriteString("\n文件功能当前不可用：" + reason)
	}
	return strings.TrimSpace(b.String()), nil
}

// applyGrants grants and revokes write access named in the user's own message
// and returns the confirmation lines for the reply.
func (s *Service) applyGrants(ctx context.Context, text string) []string {
	return s.applyGrantsForInbound(ctx, platform.Inbound{}, text)
}

func (s *Service) applyGrantsForChat(ctx context.Context, plat, chatID, text string) []string {
	return s.applyGrantsForInbound(ctx, platform.Inbound{Platform: plat, ChatID: chatID}, text)
}

func (s *Service) applyGrantsForInbound(ctx context.Context, in platform.Inbound, text string) []string {
	plat, chatID := in.Platform, in.ChatID
	grant, revoke := parseGrants(text)
	var notes []string
	for _, raw := range revoke {
		removed, err := s.revokeDirForChat(ctx, plat, chatID, raw)
		switch {
		case err != nil:
			slog.Error("revoke dir", "err", err)
			notes = append(notes, "取消 "+raw+" 的写入权限失败。")
		case removed:
			s.recordAudit(ctx, in, "", "perm", "dir_revoke", raw, "natural_language")
			notes = append(notes, "已取消 "+raw+" 的写入权限。")
		default:
			notes = append(notes, raw+" 本来就没有写入权限。")
		}
	}
	for _, raw := range grant {
		path, err := s.grantDirForChat(ctx, plat, chatID, raw)
		if err != nil {
			notes = append(notes, "没有允许写入 "+raw+"："+err.Error())
			continue
		}
		s.recordAudit(ctx, in, "", "perm", "dir_grant", path, "natural_language")
		notes = append(notes, "已允许写入 "+path+"。")
	}
	if len(grant) > 0 {
		if ready, _, _, reason := s.fileAccessForChat(ctx, plat, chatID); !ready {
			notes = append(notes, "文件功能当前不可用："+reason)
		}
	}
	if mode, ok := parseShellToggle(text); ok {
		if err := s.Store.PutSetting(ctx, "allow_shell", mode); err != nil {
			slog.Error("save allow_shell", "err", err)
			notes = append(notes, "保存命令执行开关失败。")
		} else if mode == "true" {
			s.recordAudit(ctx, in, "", "perm", "shell_on", "allow_shell=true", "natural_language")
			notes = append(notes, "已开启服务器命令执行权限。")
		} else {
			s.recordAudit(ctx, in, "", "perm", "shell_off", "allow_shell=false", "natural_language")
			notes = append(notes, "已关闭服务器命令执行权限。")
		}
	}
	return notes
}

func parseShellToggle(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	for _, on := range []string{"开启命令执行", "允许执行命令", "打开命令执行"} {
		if strings.Contains(trimmed, on) {
			return "true", true
		}
	}
	for _, off := range []string{"关闭命令执行", "禁止执行命令", "取消命令执行"} {
		if strings.Contains(trimmed, off) {
			return "false", true
		}
	}
	return "", false
}

func (s *Service) shellEnabled(ctx context.Context) bool {
	if s.Store != nil {
		if val, ok, err := s.Store.Setting(ctx, "allow_shell"); err == nil && ok {
			return val == "true"
		}
	}
	return s.AllowShell
}

func (s *Service) shellCommand(ctx context.Context, arg string) (string, [][]platform.Button, error) {
	return s.shellCommandForInbound(ctx, platform.Inbound{}, arg)
}

func (s *Service) shellCommandForInbound(ctx context.Context, in platform.Inbound, arg string) (string, [][]platform.Button, error) {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "":
		enabled := s.shellEnabled(ctx)
		state := "已关闭"
		if enabled {
			state = "已开启"
		}
		return "当前服务器命令执行：" + state + "。\n用法：/shell on 开启，/shell off 关闭（或直接点击下方按钮切换）。", shellButtons(enabled), nil
	case "on", "true", "1", "enable":
		if err := s.Store.PutSetting(ctx, "allow_shell", "true"); err != nil {
			return "", nil, err
		}
		s.recordAudit(ctx, in, "", "perm", "shell_on", "allow_shell=true", "/shell on")
		return "已开启服务器命令执行权限。", shellButtons(true), nil
	case "off", "false", "0", "disable":
		if err := s.Store.PutSetting(ctx, "allow_shell", "false"); err != nil {
			return "", nil, err
		}
		s.recordAudit(ctx, in, "", "perm", "shell_off", "allow_shell=false", "/shell off")
		return "已关闭服务器命令执行权限。", shellButtons(false), nil
	default:
		return "用法：/shell on 开启，/shell off 关闭。", shellButtons(s.shellEnabled(ctx)), nil
	}
}

// grantDir checks a path and records it as writable. Errors are for the chat user.
func (s *Service) grantDir(ctx context.Context, raw string) (string, error) {
	if s.Sandbox == nil {
		return "", errors.New("没有配置沙箱，不能允许写入。")
	}
	path, err := s.Sandbox.Policy.CheckDir(raw)
	if err != nil {
		return "", err
	}
	if err := s.Store.PutDir(ctx, path, "rw"); err != nil {
		slog.Error("save dir", "err", err)
		return "", errors.New("保存失败。")
	}
	return path, nil
}

// revokeDir removes a writable directory, matching the stored real path when needed,
// and rewrites the profile so the change reaches the next codex run.
func (s *Service) revokeDir(ctx context.Context, raw string) (bool, error) {
	candidates := []string{raw, filepath.Clean(raw)}
	if real, err := filepath.EvalSymlinks(filepath.Clean(raw)); err == nil {
		candidates = append(candidates, real)
	}
	for _, path := range candidates {
		removed, err := s.Store.DeleteDir(ctx, path)
		if err != nil {
			return false, err
		}
		if removed {
			s.fileAccess(ctx)
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) writeDirs(ctx context.Context) ([]string, error) {
	dirs, err := s.Store.Dirs(ctx)
	if err != nil {
		return nil, err
	}
	var rw []string
	for _, d := range dirs {
		if d.Mode == "rw" {
			rw = append(rw, d.Path)
		}
	}
	return rw, nil
}

// fileAccess syncs the sandbox profile and reports whether file tools can be offered,
// the sandbox profile to pass to codex (empty when bubblewrap is missing), and the writable dirs.
func (s *Service) fileAccess(ctx context.Context) (ready bool, profile string, rw []string, reason string) {
	if s.Sandbox == nil {
		return false, "", nil, "没有配置沙箱。"
	}
	if !s.Sandbox.Enabled {
		return false, "", nil, "这台机器的系统不支持沙箱（只支持 Linux 和 macOS）。"
	}
	rw, err := s.writeDirs(ctx)
	if err != nil {
		slog.Error("load dirs", "err", err)
		return false, "", nil, "读取目录名单失败。"
	}
	syncRW := rw
	if unionRW, uErr := s.allAuthorizedWriteDirsUnion(ctx); uErr == nil {
		syncRW = unionRW
	}
	profile = sandbox.ProfileName
	if err := s.Sandbox.Sync(syncRW); err != nil {
		if errors.Is(err, sandbox.ErrUnmanaged) {
			slog.Error("sandbox profile is not managed by the bot", "path", s.Sandbox.Path)
			return false, "", nil, s.Sandbox.Path + " 不是 bot 生成的，请管理员手动合并 codexbot 配置。"
		}
		if !errors.Is(err, sandbox.ErrDenyUnavailable) {
			slog.Error("write sandbox profile", "err", err)
			return false, "", nil, "写入沙箱配置失败。"
		}
		profile = ""
	}
	return true, profile, rw, ""
}

// isScopedDirPlatform reports whether writable directory permissions are isolated by project/chat scope.
func isScopedDirPlatform(plat string) bool {
	return plat == platform.Desktop
}

func (s *Service) dirScopeKey(ctx context.Context, plat, chatID string) string {
	if s.Store != nil && strings.TrimSpace(chatID) != "" {
		if cc, ok, err := s.Store.ChatContext(ctx, plat, chatID); err == nil && ok && strings.TrimSpace(cc.ProjectID) != "" {
			return "project:" + strings.TrimSpace(cc.ProjectID)
		}
	}
	return "chat:" + strings.TrimSpace(chatID)
}

func (s *Service) grantDirForChat(ctx context.Context, plat, chatID, raw string) (string, error) {
	if !isScopedDirPlatform(plat) {
		return s.grantDir(ctx, raw)
	}
	if s.Sandbox == nil {
		return "", errors.New("没有配置沙箱，不能允许写入。")
	}
	path, err := s.Sandbox.Policy.CheckDir(raw)
	if err != nil {
		return "", err
	}
	scopeKey := s.dirScopeKey(ctx, plat, chatID)
	if err := s.Store.PutScopedDir(ctx, plat, scopeKey, path, "rw"); err != nil {
		slog.Error("save scoped dir", "err", err)
		return "", errors.New("保存失败。")
	}
	return path, nil
}

func (s *Service) revokeDirForChat(ctx context.Context, plat, chatID, raw string) (bool, error) {
	if !isScopedDirPlatform(plat) {
		return s.revokeDir(ctx, raw)
	}
	scopeKey := s.dirScopeKey(ctx, plat, chatID)
	candidates := []string{raw, filepath.Clean(raw)}
	if real, err := filepath.EvalSymlinks(filepath.Clean(raw)); err == nil {
		candidates = append(candidates, real)
	}
	for _, path := range candidates {
		removed, err := s.Store.DeleteScopedDir(ctx, plat, scopeKey, path)
		if err != nil {
			return false, err
		}
		if removed {
			_, _, _, _ = s.fileAccessForChat(ctx, plat, chatID)
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) writeDirsForChat(ctx context.Context, plat, chatID string) ([]string, error) {
	if !isScopedDirPlatform(plat) {
		return s.writeDirs(ctx)
	}
	if s.Store == nil {
		return nil, nil
	}
	scopeKey := s.dirScopeKey(ctx, plat, chatID)
	dirs, err := s.Store.ScopedDirs(ctx, plat, scopeKey)
	if err != nil {
		return nil, err
	}
	var rw []string
	for _, d := range dirs {
		if d.Mode == "rw" {
			rw = append(rw, d.Path)
		}
	}
	return rw, nil
}

// fileAccessForChat computes effective writable dirs and sandbox profile for one chat.
// Non-desktop platforms continue to use process-global directory grants.
func (s *Service) fileAccessForChat(ctx context.Context, plat, chatID string) (ready bool, profile string, rw []string, reason string) {
	if !isScopedDirPlatform(plat) {
		return s.fileAccess(ctx)
	}
	if s.Sandbox == nil {
		return false, "", nil, "没有配置沙箱。"
	}
	rw, err := s.writeDirsForChat(ctx, plat, chatID)
	if err != nil {
		slog.Error("load scoped dirs", "err", err)
		return false, "", nil, "读取项目目录权限失败。"
	}
	if !s.Sandbox.Enabled {
		// On Windows where bwrap/sandbox.toml is unavailable, still pass validated scoped WriteDirs
		// to the engine so project-scoped file boundaries are enforced by engine policies/hooks.
		return true, "", rw, ""
	}
	profile = sandbox.ProfileName
	if err := s.Sandbox.Sync(rw); err != nil {
		if errors.Is(err, sandbox.ErrUnmanaged) {
			slog.Error("sandbox profile is not managed by the bot", "path", s.Sandbox.Path)
			return false, "", nil, s.Sandbox.Path + " 不是 bot 生成的，请管理员手动合并 codexbot 配置。"
		}
		if !errors.Is(err, sandbox.ErrDenyUnavailable) {
			slog.Error("write sandbox profile", "err", err)
			return false, "", nil, "写入沙箱配置失败。"
		}
		profile = ""
	}
	return true, profile, rw, ""
}

// SyncDesktopChatContext validates and persists project workspace binding and scoped writable directories
// for one desktop chat/requirement.
func (s *Service) SyncDesktopChatContext(ctx context.Context, chatID, projectID, projectName, workDir, background string, writeDirs []string) (store.ChatContext, []string, error) {
	if s.Store == nil {
		return store.ChatContext{}, nil, errors.New("store unavailable")
	}
	cleanWorkDir := strings.TrimSpace(workDir)
	if cleanWorkDir != "" && s.Sandbox != nil {
		checked, err := s.Sandbox.Policy.CheckDir(cleanWorkDir)
		if err != nil {
			return store.ChatContext{}, nil, fmt.Errorf("work_dir invalid: %w", err)
		}
		cleanWorkDir = checked
	}
	cc := store.ChatContext{
		Platform:    platform.Desktop,
		ChatID:      strings.TrimSpace(chatID),
		ProjectID:   strings.TrimSpace(projectID),
		ProjectName: strings.TrimSpace(projectName),
		WorkDir:     cleanWorkDir,
		Background:  strings.TrimSpace(background),
	}
	if err := s.Store.PutChatContext(ctx, cc); err != nil {
		return store.ChatContext{}, nil, err
	}
	var validated []string
	seen := map[string]struct{}{}
	for _, raw := range writeDirs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		p := raw
		if s.Sandbox != nil {
			checked, err := s.Sandbox.Policy.CheckDir(raw)
			if err != nil {
				return store.ChatContext{}, nil, fmt.Errorf("write_dir %q invalid: %w", raw, err)
			}
			p = checked
		}
		if _, dup := seen[p]; !dup {
			seen[p] = struct{}{}
			validated = append(validated, p)
		}
	}
	if writeDirs != nil {
		scopeKey := s.dirScopeKey(ctx, platform.Desktop, chatID)
		if err := s.Store.ReplaceScopedDirs(ctx, platform.Desktop, scopeKey, validated, "rw"); err != nil {
			return store.ChatContext{}, nil, err
		}
	} else {
		var err error
		validated, err = s.writeDirsForChat(ctx, platform.Desktop, chatID)
		if err != nil {
			return store.ChatContext{}, nil, err
		}
	}
	return cc, validated, nil
}

// newSessionOptions fills the sandbox and shell fields for a brand-new session and returns the profile to record.
func (s *Service) newSessionOptions(ctx context.Context, opts *engine.ReplyOptions) string {
	return s.newSessionOptionsForChat(ctx, "", "", opts)
}

func (s *Service) newSessionOptionsForChat(ctx context.Context, plat, chatID string, opts *engine.ReplyOptions) string {
	opts.ShellTools = s.shellEnabled(ctx)
	ready, profile, rw, _ := s.fileAccessForChat(ctx, plat, chatID)
	if !ready {
		return ""
	}
	opts.Sandbox = profile
	opts.FileTools = true
	if len(opts.WriteDirs) == 0 {
		opts.WriteDirs = rw
	}
	return profile
}

// applyTurnProjectAccess overlays the active /project ReadDirs and WriteDirs for a specific chat/topic.
func (s *Service) applyTurnProjectAccess(ctx context.Context, plat, chatID string, extraReadDirs []string, opts *engine.ReplyOptions) {
	readDirs, writeDirs := s.turnDirectories(ctx, plat, chatID, extraReadDirs)
	if len(readDirs) > 0 {
		opts.ReadDirs = readDirs
	}
	if opts.FileTools && len(writeDirs) > 0 {
		opts.WriteDirs = writeDirs
	}
}
