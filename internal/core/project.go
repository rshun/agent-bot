package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/sandbox"
	"github.com/rshun/agent-bot/internal/store"
)

const projectUsage = `用法：
/project 或 /project list
    查看当前会话/话题绑定的工作区项目及已登记项目列表（附一键切换按钮）
/project add <别名> [ro|rw] <绝对路径>
    登记常用项目别名与读写策略（默认 rw 可读写，ro 为只读；例如：/project add bot rw /srv/agent-bot）
/project use <别名> [--keep]  （或 /project <别名>）
    一键切换到指定项目工作区（默认自动归档旧会话开启干净上下文；加 --keep 保留当前上下文）
/project off
    解除当前会话/话题的项目绑定，恢复全局 /dir 目录设置
/project del <别名>
    删除已登记的项目别名`

func projectSettingKey(plat, chatID string) string {
	return "project:" + strings.TrimSpace(plat) + ":" + strings.TrimSpace(chatID)
}

func validProjectAlias(name string) bool {
	if name == "" || utf8.RuneCountInString(name) > 32 {
		return false
	}
	switch strings.ToLower(name) {
	case "list", "add", "use", "switch", "off", "clear", "none", "del", "rm", "delete", "help", "ro", "rw":
		return false
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func (s *Service) validateProjectDir(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("请提供项目目录的绝对路径。")
	}
	if s.Sandbox != nil {
		return s.Sandbox.Policy.CheckDir(raw)
	}
	var fallbackPolicy sandbox.Policy
	return fallbackPolicy.CheckDir(raw)
}

func (s *Service) activeProject(ctx context.Context, plat, chatID string) (store.Project, bool) {
	if s.Store == nil {
		return store.Project{}, false
	}
	alias, ok, err := s.Store.Setting(ctx, projectSettingKey(plat, chatID))
	if err != nil || !ok || strings.TrimSpace(alias) == "" {
		return store.Project{}, false
	}
	proj, exists, err := s.Store.ProjectByName(ctx, alias)
	if err != nil || !exists {
		_ = s.Store.DeleteSetting(ctx, projectSettingKey(plat, chatID))
		return store.Project{}, false
	}
	if info, statErr := os.Stat(proj.Path); statErr != nil || !info.IsDir() {
		return proj, true
	}
	return proj, true
}

func withProjectGuidance(prompt string, proj store.Project, active bool) string {
	if !active || strings.TrimSpace(proj.Path) == "" {
		return prompt
	}
	modeDesc := "read-only (ro: inspect/read files only; do not modify files in this project unless separately authorized)"
	if proj.Mode == "rw" {
		modeDesc = "read-write (rw: authorized for reading and modifying files within this project directory)"
	}
	return fmt.Sprintf("[Active Project Workspace]\nProject alias: %s\nPrimary directory: %s\nAccess policy: %s\nTreat %s as your primary project root for file lookups, relative references, git inspection, and commands.\n[End Active Project Workspace]\n\n%s",
		proj.Name, proj.Path, modeDesc, proj.Path, prompt)
}

// syncSandboxUnion syncs the OS sandbox profile with the union of global /dir rw paths
// and all registered rw projects so per-conversation rw project switching works seamlessly.
func (s *Service) allAuthorizedWriteDirsUnion(ctx context.Context) ([]string, error) {
	rw, err := s.writeDirs(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(rw)+4)
	var out []string
	for _, p := range rw {
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			out = append(out, p)
		}
	}
	if s.Store != nil {
		if projs, pErr := s.Store.Projects(ctx); pErr == nil {
			for _, pr := range projs {
				if pr.Mode == "rw" && strings.TrimSpace(pr.Path) != "" {
					clean := filepath.Clean(pr.Path)
					if !seen[clean] {
						seen[clean] = true
						out = append(out, pr.Path)
					}
				}
			}
		}
	}
	return out, nil
}

// turnDirectories resolves the effective ReadDirs and WriteDirs for one conversation turn,
// layering any active /project binding onto global /dir grants.
func (s *Service) turnDirectories(ctx context.Context, plat, chatID string, extraReadDirs []string) (readDirs []string, writeDirs []string) {
	readSet := make(map[string]bool)
	addRead := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" && !readSet[p] {
			readSet[p] = true
			readDirs = append(readDirs, p)
		}
	}
	for _, r := range extraReadDirs {
		addRead(r)
	}

	writeSet := make(map[string]bool)
	addWrite := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" && !writeSet[p] {
			writeSet[p] = true
			writeDirs = append(writeDirs, p)
		}
	}
	if globalRW, err := s.writeDirs(ctx); err == nil {
		for _, w := range globalRW {
			addWrite(w)
		}
	}

	if proj, ok := s.activeProject(ctx, plat, chatID); ok && strings.TrimSpace(proj.Path) != "" {
		addRead(proj.Path)
		if proj.Mode == "rw" {
			addWrite(proj.Path)
		}
	}
	return readDirs, writeDirs
}

func projectButtons(activeName string, list []store.Project) [][]platform.Button {
	var rows [][]platform.Button
	var curRow []platform.Button
	for _, p := range list {
		cmd := "/project use " + p.Name
		if len(cmd) > 64 {
			continue
		}
		badge := "📖"
		if p.Mode == "rw" {
			badge = "✏️"
		}
		label := fmt.Sprintf("%s %s (%s)", badge, shortButtonTitle(p.Name, 14), p.Mode)
		style := platform.ButtonSecondary
		if strings.EqualFold(p.Name, activeName) {
			label = "✓ " + label
			style = platform.ButtonSuccess
		}
		curRow = append(curRow, platform.Button{
			Label:   label,
			Command: cmd,
			Style:   style,
		})
		if len(curRow) == 2 {
			rows = append(rows, curRow)
			curRow = nil
		}
		if len(rows) >= 4 {
			break
		}
	}
	if len(curRow) > 0 && len(rows) < 4 {
		rows = append(rows, curRow)
	}
	if activeName != "" {
		rows = append(rows, []platform.Button{
			{Label: "❌ 解除当前项目绑定", Command: "/project off", Style: platform.ButtonDanger},
		})
	}
	return rows
}

func (s *Service) projectCommand(ctx context.Context, in platform.Inbound, arg string) (string, [][]platform.Button, error) {
	arg = strings.TrimSpace(arg)
	if s.Store == nil {
		return "存储未初始化，项目工作区功能不可用。", nil, nil
	}
	list, err := s.Store.Projects(ctx)
	if err != nil {
		return "", nil, err
	}
	cur, hasCur := s.activeProject(ctx, in.Platform, in.ChatID)
	curName := ""
	if hasCur {
		curName = cur.Name
	}

	if arg == "" || strings.EqualFold(arg, "list") {
		var b strings.Builder
		if hasCur {
			fmt.Fprintf(&b, "当前会话绑定项目：`%s` → `%s`（%s）\n\n", cur.Name, cur.Path, cur.Mode)
		} else {
			b.WriteString("当前会话绑定项目：未绑定（使用全局 `/dir` 目录配置）\n\n")
		}
		if len(list) == 0 {
			b.WriteString("还没有登记任何项目工作区。\n\n💡 登记示例：\n`/project add bot rw /srv/agent-bot`\n`/project add docs ro /srv/docs`")
			return b.String(), nil, nil
		}
		b.WriteString("已登记项目工作区（点按钮或发 `/project use <别名>` 一键切换）：\n")
		for _, p := range list {
			mark := ""
			if strings.EqualFold(p.Name, curName) {
				mark = " 👈 当前"
			}
			fmt.Fprintf(&b, "- `%s` [%s]：%s%s\n", p.Name, p.Mode, p.Path, mark)
		}
		b.WriteString("\n💡 切换项目默认归档旧会话开启干净上下文；如需保留当前对话上下文可加 `--keep`（`/project use <别名> --keep`）。")
		return b.String(), projectButtons(curName, list), nil
	}

	if strings.EqualFold(arg, "help") {
		return projectUsage, projectButtons(curName, list), nil
	}

	first, rest, _ := cutFirstField(arg)
	switch strings.ToLower(first) {
	case "off", "clear", "none":
		if err := s.Store.DeleteSetting(ctx, projectSettingKey(in.Platform, in.ChatID)); err != nil {
			return "", nil, err
		}
		s.recordAudit(ctx, in, "", "project", "project_off", curName, "解除当前会话项目绑定")
		return "已解除当前会话/话题的项目工作区绑定。", projectButtons("", list), nil

	case "add", "set", "register":
		if !s.isAdminInbound(in) {
			return "仅管理员可登记或修改项目工作区。", nil, nil
		}
		aliasRaw, tail, hasTail := cutFirstField(rest)
		alias := strings.ToLower(strings.TrimSpace(aliasRaw))
		if !hasTail || alias == "" {
			return "用法：`/project add <别名> [ro|rw] <绝对路径>`\n示例：`/project add bot rw /srv/agent-bot`", nil, nil
		}
		if !validProjectAlias(alias) {
			return fmt.Sprintf("项目别名 %q 不合法（请使用字母、数字、中文、连字符或下划线，且避开保留子命令）。", aliasRaw), nil, nil
		}
		mode := "rw"
		pathRaw := strings.TrimSpace(tail)
		tok2, tail2, hasTail2 := cutFirstField(tail)
		if hasTail2 && (strings.EqualFold(tok2, "ro") || strings.EqualFold(tok2, "rw")) {
			mode = strings.ToLower(tok2)
			pathRaw = strings.TrimSpace(tail2)
		}
		realPath, checkErr := s.validateProjectDir(pathRaw)
		if checkErr != nil {
			return "⚠️ " + checkErr.Error(), nil, nil
		}
		if mode == "rw" && s.Sandbox == nil {
			return "⚠️ 当前实例未配置沙箱，不能登记可写（rw）项目目录；可改为只读 `ro`。", nil, nil
		}
		if err := s.Store.PutProject(ctx, store.Project{
			Name: alias,
			Path: realPath,
			Mode: mode,
		}); err != nil {
			return "", nil, err
		}
		// Refresh OS sandbox profile union when a writable project is registered.
		if mode == "rw" {
			_, _, _, _ = s.fileAccess(ctx)
		}
		s.recordAudit(ctx, in, "", "project", "project_add", alias, fmt.Sprintf("%s (%s)", realPath, mode))
		updatedList, _ := s.Store.Projects(ctx)
		return fmt.Sprintf("✅ 已登记项目 `%s` → `%s`（权限：%s）。\n发送 `/project use %s` 或点击下方按钮即可一键切换。", alias, realPath, mode, alias), projectButtons(curName, updatedList), nil

	case "del", "rm", "delete":
		if !s.isAdminInbound(in) {
			return "仅管理员可删除项目工作区登记。", nil, nil
		}
		alias := strings.ToLower(strings.TrimSpace(rest))
		if alias == "" {
			return "用法：`/project del <别名>`", nil, nil
		}
		removed, err := s.Store.DeleteProject(ctx, alias)
		if err != nil {
			return "", nil, err
		}
		if !removed {
			return fmt.Sprintf("未找到已登记的项目 `%s`。", alias), nil, nil
		}
		if strings.EqualFold(curName, alias) {
			_ = s.Store.DeleteSetting(ctx, projectSettingKey(in.Platform, in.ChatID))
			curName = ""
		}
		_, _, _, _ = s.fileAccess(ctx)
		s.recordAudit(ctx, in, "", "project", "project_del", alias, "删除项目登记")
		updatedList, _ := s.Store.Projects(ctx)
		return fmt.Sprintf("已移除项目登记 `%s`。", alias), projectButtons(curName, updatedList), nil

	case "use", "switch":
		return s.activateProjectForChat(ctx, in, rest, list)

	default:
		// Shorthand: `/project <alias> [--keep]`
		if _, exists, _ := s.Store.ProjectByName(ctx, first); exists {
			return s.activateProjectForChat(ctx, in, arg, list)
		}
		return projectUsage, projectButtons(curName, list), nil
	}
}

func (s *Service) activateProjectForChat(ctx context.Context, in platform.Inbound, rawArgs string, list []store.Project) (string, [][]platform.Button, error) {
	fields := strings.Fields(rawArgs)
	if len(fields) == 0 {
		return "用法：`/project use <别名> [--keep]`", projectButtons("", list), nil
	}
	alias := strings.ToLower(strings.TrimSpace(fields[0]))
	keepSession := false
	for _, f := range fields[1:] {
		if strings.EqualFold(f, "--keep") || strings.EqualFold(f, "keep") {
			keepSession = true
		}
	}
	proj, ok, err := s.Store.ProjectByName(ctx, alias)
	if err != nil {
		return "", nil, err
	}
	if !ok {
		return fmt.Sprintf("未找到已登记的项目 `%s`，请先用 `/project list` 查看或用 `/project add` 登记。", alias), projectButtons("", list), nil
	}
	if err := s.Store.PutSetting(ctx, projectSettingKey(in.Platform, in.ChatID), proj.Name); err != nil {
		return "", nil, err
	}
	if proj.Mode == "rw" {
		_, _, _, _ = s.fileAccess(ctx)
	}

	var archivedNote string
	if !keepSession {
		s.clearSessionApprovals(in.Platform, in.ChatID)
		if chat, chatErr := s.Store.Chat(ctx, in.Platform, in.ChatID); chatErr == nil && chat.SessionID != "" {
			if !in.IsGroup {
				if archID, archErr := s.Store.SaveSessionHistory(ctx, in.Platform, in.ChatID, chat.SessionID, "切换项目前归档", chat.Model, normalizeSandboxProfile(chat.Sandbox), false); archErr == nil && archID > 0 {
					archivedNote = fmt.Sprintf("（原会话已归档为 #%d，可发 `/sessions %d` 切回）", archID, archID)
				}
			}
			_ = s.Store.ClearSession(ctx, in.Platform, in.ChatID)
		}
	}
	s.recordAudit(ctx, in, "", "project", "project_use", proj.Name, fmt.Sprintf("%s (%s)", proj.Path, proj.Mode))
	modeLabel := "只读 (ro)"
	if proj.Mode == "rw" {
		modeLabel = "可读写 (rw)"
	}
	return fmt.Sprintf("📁 已切换当前工作区到项目 `%s`\n- 路径：`%s`\n- 权限：%s%s", proj.Name, proj.Path, modeLabel, archivedNote), projectButtons(proj.Name, list), nil
}
