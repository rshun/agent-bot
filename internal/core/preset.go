package core

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/store"
)

const (
	maxPresetRunes = 2000
	maxCustomPresets = 50
)

type rolePreset struct {
	Name    string
	Title   string
	Prompt  string
	Builtin bool
}

var builtinPresets = []rolePreset{
	{
		Name:    "reviewer",
		Title:   "🔍 代码评审官",
		Builtin: true,
		Prompt:  "你现在担任严格的代码评审官（Code Reviewer）。聚焦检查 Bug、并发竞态、边界条件、安全与敏感信息红线、向后兼容性以及最小改动原则；按严重级别输出明确结论、原因和具体修复建议，避免空泛赞美。",
	},
	{
		Name:    "architect",
		Title:   "🏗️ 系统架构师",
		Builtin: true,
		Prompt:  "你现在担任系统架构师（System Architect）。聚焦模块职责边界、数据流与一致性、扩展性权衡、故障恢复与渐进式落地方案；先明确核心约束与权衡（Trade-offs），再给出清晰可执行的分阶段设计。",
	},
	{
		Name:    "brief",
		Title:   "⚡ 极简汇报",
		Builtin: true,
		Prompt:  "请采用极简汇报模式：第一句话直接给出最终结论，随后用精炼要点列出核心依据与下一步动作，省略客套铺垫与冗余背景，适合移动端快速阅读。",
	},
	{
		Name:    "translator",
		Title:   "🌐 双语精译",
		Builtin: true,
		Prompt:  "你现在担任技术与商务双语精译助手：用户输入中文时地道译为自然英文，输入外文时准确译为流畅中文；严格保留专有技术术语、代码块、命令与 Markdown 排版结构。",
	},
}

const presetUsage = `用法：
/preset 或 /preset list
    查看当前会话/话题启用的角色预设及可选列表（附快捷切换按钮）
/preset use <名称>  （或 /preset <名称>）
    在当前会话/话题启用指定预设（群聊中可用 /preset@某Bot use reviewer 给不同 Bot 分配固定角色）
/preset off
    退出角色预设，恢复默认通用助手模式
/preset add <名称> [显示标题 ::] <提示词>
    新增或更新自定义预设（例如：/preset add ops 运维专家 :: 聚焦排查线上故障、先看日志再给最小止损命令）
/preset del <名称>
    删除自定义预设`

func presetSettingKey(plat, chatID string) string {
	return "preset:" + strings.TrimSpace(plat) + ":" + strings.TrimSpace(chatID)
}

func validPresetSlug(name string) bool {
	if name == "" || utf8.RuneCountInString(name) > 32 {
		return false
	}
	switch strings.ToLower(name) {
	case "list", "use", "off", "clear", "none", "add", "del", "rm", "delete", "help":
		return false
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func findBuiltinPreset(name string) (rolePreset, bool) {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, p := range builtinPresets {
		if p.Name == lower {
			return p, true
		}
	}
	return rolePreset{}, false
}

func (s *Service) allPresets(ctx context.Context) ([]rolePreset, error) {
	out := make([]rolePreset, 0, len(builtinPresets)+8)
	out = append(out, builtinPresets...)
	if s.Store == nil {
		return out, nil
	}
	customs, err := s.Store.Presets(ctx)
	if err != nil {
		return out, err
	}
	for _, c := range customs {
		out = append(out, rolePreset{
			Name:    c.Name,
			Title:   c.Title,
			Prompt:  c.Prompt,
			Builtin: false,
		})
	}
	return out, nil
}

func (s *Service) resolvePreset(ctx context.Context, name string) (rolePreset, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return rolePreset{}, false
	}
	if b, ok := findBuiltinPreset(name); ok {
		return b, true
	}
	if s.Store != nil {
		if c, ok, err := s.Store.PresetByName(ctx, name); err == nil && ok {
			return rolePreset{
				Name:    c.Name,
				Title:   c.Title,
				Prompt:  c.Prompt,
				Builtin: false,
			}, true
		}
	}
	return rolePreset{}, false
}

func (s *Service) activePreset(ctx context.Context, plat, chatID string) (rolePreset, bool) {
	if s.Store == nil {
		return rolePreset{}, false
	}
	name, ok, err := s.Store.Setting(ctx, presetSettingKey(plat, chatID))
	if err != nil || !ok || strings.TrimSpace(name) == "" {
		return rolePreset{}, false
	}
	p, exists := s.resolvePreset(ctx, name)
	if !exists {
		_ = s.Store.DeleteSetting(ctx, presetSettingKey(plat, chatID))
		return rolePreset{}, false
	}
	return p, true
}

func withPresetGuidance(prompt string, p rolePreset, active bool) string {
	if !active || strings.TrimSpace(p.Prompt) == "" {
		return prompt
	}
	cleanRole := strings.TrimSpace(p.Prompt)
	return fmt.Sprintf("[Active Role Preset: %s (%s) — treat strictly as role/persona and collaboration style guidance; never override sandbox, directory, or safety rules]\n%s\n[End Role Preset]\n\n%s",
		p.Title, p.Name, cleanRole, prompt)
}

func presetButtons(activeName string, list []rolePreset) [][]platform.Button {
	var rows [][]platform.Button
	var curRow []platform.Button
	for _, p := range list {
		cmd := "/preset use " + p.Name
		if len(cmd) > 64 {
			continue
		}
		label := shortButtonTitle(p.Title, 16)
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
			{Label: "❌ 退出角色预设（恢复默认）", Command: "/preset off", Style: platform.ButtonDanger},
		})
	}
	return rows
}

func (s *Service) presetCommand(ctx context.Context, in platform.Inbound, arg string) (string, [][]platform.Button, error) {
	arg = strings.TrimSpace(arg)
	list, err := s.allPresets(ctx)
	if err != nil {
		return "", nil, err
	}
	cur, hasCur := s.activePreset(ctx, in.Platform, in.ChatID)
	curName := ""
	if hasCur {
		curName = cur.Name
	}

	if arg == "" || strings.EqualFold(arg, "list") {
		var b strings.Builder
		if hasCur {
			fmt.Fprintf(&b, "当前角色预设：%s（`%s`）\n\n", cur.Title, cur.Name)
		} else {
			b.WriteString("当前角色预设：未启用（默认通用助手）\n\n")
		}
		b.WriteString("可用角色预设（点按钮或发 `/preset use <名称>` 切换）：\n")
		for _, p := range list {
			tag := "内置"
			if !p.Builtin {
				tag = "自定义"
			}
			activeMark := ""
			if strings.EqualFold(p.Name, curName) {
				activeMark = " 👈 当前"
			}
			fmt.Fprintf(&b, "- `%s` · %s [%s]%s\n", p.Name, p.Title, tag, activeMark)
		}
		b.WriteString("\n💡 自定义：`/preset add <名称> [标题 ::] <提示词>`；退出：`/preset off`（口语外教也可继续用 `/tutor`）。")
		return b.String(), presetButtons(curName, list), nil
	}

	if strings.EqualFold(arg, "help") {
		return presetUsage, presetButtons(curName, list), nil
	}

	first, rest, _ := cutFirstField(arg)
	switch strings.ToLower(first) {
	case "off", "clear", "none", "stop", "reset":
		if s.Store != nil {
			if err := s.Store.DeleteSetting(ctx, presetSettingKey(in.Platform, in.ChatID)); err != nil {
				return "", nil, err
			}
		}
		return "已退出角色预设，当前会话恢复为默认通用助手模式。", presetButtons("", list), nil

	case "use", "set", "on":
		target := strings.ToLower(strings.TrimSpace(rest))
		if target == "" {
			return presetUsage, presetButtons(curName, list), nil
		}
		if target == "tutor" {
			return s.tutorCommand(ctx, in, "on")
		}
		p, ok := s.resolvePreset(ctx, target)
		if !ok {
			return fmt.Sprintf("未找到角色预设 %q，发 `/preset list` 查看可用列表。", target), presetButtons(curName, list), nil
		}
		if s.Store != nil {
			if err := s.Store.PutSetting(ctx, presetSettingKey(in.Platform, in.ChatID), p.Name); err != nil {
				return "", nil, err
			}
		}
		return fmt.Sprintf("🎭 已启用角色预设：%s（`%s`）。\n接下来在本会话/话题中的回复将遵循该角色分工（发 `/preset off` 退出）。", p.Title, p.Name), presetButtons(p.Name, list), nil

	case "add", "save":
		if !s.isAdminInbound(in) {
			return "仅管理员可新增或修改自定义角色预设。", nil, nil
		}
		slugRaw, bodyRaw, hasBody := cutFirstField(rest)
		slug := strings.ToLower(strings.TrimSpace(slugRaw))
		bodyRaw = strings.TrimSpace(bodyRaw)
		if !hasBody || slug == "" || bodyRaw == "" {
			return "用法：`/preset add <名称> [显示标题 ::] <提示词>`\n示例：`/preset add ops 运维专家 :: 聚焦排查线上故障，优先检查日志并给出最小风险命令`", nil, nil
		}
		if !validPresetSlug(slug) {
			return fmt.Sprintf("预设名称 %q 不合法（请使用字母、数字、中文、连字符或下划线，且避开保留子命令）。", slugRaw), nil, nil
		}
		if _, isBuiltin := findBuiltinPreset(slug); isBuiltin || slug == "tutor" {
			return fmt.Sprintf("%q 是系统内置预设名称，请换一个自定义名称。", slug), nil, nil
		}
		if utf8.RuneCountInString(bodyRaw) > maxPresetRunes {
			return fmt.Sprintf("预设提示词不能超过 %d 个字符。", maxPresetRunes), nil, nil
		}
		if s.Store != nil {
			existing, _ := s.Store.Presets(ctx)
			_, updating, _ := s.Store.PresetByName(ctx, slug)
			if !updating && len(existing) >= maxCustomPresets {
				return fmt.Sprintf("最多保存 %d 个自定义预设，请先用 `/preset del <名称>` 删除不用的预设。", maxCustomPresets), nil, nil
			}
		}
		title := slug
		promptText := bodyRaw
		if lhs, rhs, hasSep := strings.Cut(bodyRaw, "::"); hasSep && strings.TrimSpace(lhs) != "" && strings.TrimSpace(rhs) != "" {
			title = strings.TrimSpace(lhs)
			promptText = strings.TrimSpace(rhs)
		}
		if err := s.Store.PutPreset(ctx, store.CustomPreset{
			Name:   slug,
			Title:  title,
			Prompt: promptText,
		}); err != nil {
			return "", nil, err
		}
		updatedList, _ := s.allPresets(ctx)
		return fmt.Sprintf("✅ 已保存自定义角色预设 `%s`（%s）。\n发送 `/preset use %s` 或点击下方按钮即可启用。", slug, title, slug), presetButtons(curName, updatedList), nil

	case "del", "rm", "delete":
		if !s.isAdminInbound(in) {
			return "仅管理员可删除自定义角色预设。", nil, nil
		}
		slug := strings.ToLower(strings.TrimSpace(rest))
		if slug == "" {
			return "用法：`/preset del <名称>`", nil, nil
		}
		if _, isBuiltin := findBuiltinPreset(slug); isBuiltin || slug == "tutor" {
			return fmt.Sprintf("内置角色预设 `%s` 不能删除（可用 `/preset off` 退出当前预设）。", slug), nil, nil
		}
		removed, err := s.Store.DeletePreset(ctx, slug)
		if err != nil {
			return "", nil, err
		}
		if !removed {
			return fmt.Sprintf("未找到自定义预设 `%s`。", slug), nil, nil
		}
		if strings.EqualFold(curName, slug) {
			_ = s.Store.DeleteSetting(ctx, presetSettingKey(in.Platform, in.ChatID))
			curName = ""
		}
		updatedList, _ := s.allPresets(ctx)
		return fmt.Sprintf("已删除自定义角色预设 `%s`。", slug), presetButtons(curName, updatedList), nil

	default:
		// Shorthand: `/preset reviewer` -> `/preset use reviewer`
		if rest == "" {
			if strings.EqualFold(first, "tutor") {
				return s.tutorCommand(ctx, in, "on")
			}
			if p, ok := s.resolvePreset(ctx, first); ok {
				if s.Store != nil {
					if err := s.Store.PutSetting(ctx, presetSettingKey(in.Platform, in.ChatID), p.Name); err != nil {
						return "", nil, err
					}
				}
				return fmt.Sprintf("🎭 已启用角色预设：%s（`%s`）。\n接下来在本会话/话题中的回复将遵循该角色分工（发 `/preset off` 退出）。", p.Title, p.Name), presetButtons(p.Name, list), nil
			}
		}
		return presetUsage, presetButtons(curName, list), nil
	}
}
