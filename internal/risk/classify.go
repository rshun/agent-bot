// Package risk classifies high-risk CLI operations and provides a cross-platform
// PATH shim that intercepts risky commands for interactive in-chat user approval.
package risk

import (
	"path/filepath"
	"strings"
)

// Match describes a detected high-risk command requiring interactive user confirmation.
type Match struct {
	Rule    string // stable identifier for session-level approval scoping (e.g. "git_push", "file_delete")
	Summary string // concise user-facing description shown in the chat approval card
}

// ClassifyShellCommand inspects a full shell or PowerShell command line (including
// chained `;`, `&&`, `||`, `|`, newlines, and nested `sh -c` / `powershell -c` wrappers)
// while respecting quoted string literals so commit messages or echo arguments do not false-positive.
func ClassifyShellCommand(cmdLine string) (Match, bool) {
	return classifyShellDepth(cmdLine, 0)
}

func classifyShellDepth(cmdLine string, depth int) (Match, bool) {
	if depth > 3 {
		return Match{}, false
	}
	segments := splitShellSegments(cmdLine)
	for _, seg := range segments {
		tokens := tokenizeShellSegment(seg)
		tokens = stripCommandWrappers(tokens)
		if len(tokens) == 0 {
			continue
		}
		head := normalizeBinName(tokens[0])
		rest := tokens[1:]

		// Unwrap nested shell invocations like `bash -c "git push"` or `powershell -Command "Remove-Item ..."`.
		if nested, ok := extractNestedShellScript(head, rest); ok {
			if m, hit := classifyShellDepth(nested, depth+1); hit {
				return m, true
			}
		}

		if m, hit := ClassifyExec(head, rest); hit {
			return m, true
		}
	}
	return Match{}, false
}

// ClassifyExec checks a single executable name and its argument slice.
func ClassifyExec(bin string, args []string) (Match, bool) {
	name := normalizeBinName(bin)
	switch name {
	case "git":
		return classifyGit(args)
	case "rm", "unlink", "shred", "remove-item", "ri", "del", "erase", "rmdir", "rd":
		return Match{Rule: "file_delete", Summary: "删除文件或目录 (" + name + ")"}, true
	case "find":
		for _, a := range args {
			if a == "-delete" {
				return Match{Rule: "file_delete", Summary: "批量查找并删除文件 (find -delete)"}, true
			}
		}
	case "docker":
		return classifyDocker(args)
	case "docker-compose":
		if len(args) > 0 && strings.EqualFold(args[0], "down") {
			return Match{Rule: "docker_risk", Summary: "停止并移除 Docker Compose 服务 (docker-compose down)"}, true
		}
	case "systemctl":
		return classifySystemctl(args)
	case "service":
		if len(args) >= 2 {
			act := strings.ToLower(args[1])
			if act == "stop" || act == "restart" || act == "force-reload" {
				return Match{Rule: "system_risk", Summary: "变更系统服务运行状态 (service " + act + ")"}, true
			}
		}
	case "stop-service", "restart-service", "set-service":
		return Match{Rule: "system_risk", Summary: "变更 Windows 系统服务 (" + name + ")"}, true
	case "set-executionpolicy", "format-volume", "clear-disk", "mkfs", "fdisk", "dd", "mount", "umount", "shutdown", "reboot", "poweroff":
		return Match{Rule: "system_risk", Summary: "高风险系统/磁盘/电源操作 (" + name + ")"}, true
	case "ufw":
		if len(args) > 0 {
			sub := strings.ToLower(args[0])
			if sub == "reset" || sub == "disable" || sub == "delete" || sub == "deny" {
				return Match{Rule: "system_risk", Summary: "修改防火墙规则 (ufw " + sub + ")"}, true
			}
		}
	case "iptables", "ip6tables":
		for _, a := range args {
			switch a {
			case "-F", "--flush", "-X", "--delete-chain", "-D", "--delete", "-P", "--policy":
				return Match{Rule: "system_risk", Summary: "修改防火墙规则 (" + name + " " + a + ")"}, true
			}
		}
	case "chmod":
		hasRec := false
		has777 := false
		for _, a := range args {
			if a == "-R" || a == "--recursive" {
				hasRec = true
			}
			if a == "777" || a == "0777" || strings.Contains(a, "a+rwx") {
				has777 = true
			}
		}
		if has777 || hasRec {
			return Match{Rule: "system_risk", Summary: "大范围或高危文件权限变更 (chmod)"}, true
		}
	case "chown":
		for _, a := range args {
			if a == "-R" || a == "--recursive" {
				return Match{Rule: "system_risk", Summary: "递归修改目录属主 (chown -R)"}, true
			}
		}
	case "icacls":
		for _, a := range args {
			lower := strings.ToLower(a)
			if strings.HasPrefix(lower, "/grant") || strings.HasPrefix(lower, "/remove") || lower == "/reset" {
				return Match{Rule: "system_risk", Summary: "修改 Windows 访问控制列表 (icacls)"}, true
			}
		}
	case "takeown":
		return Match{Rule: "system_risk", Summary: "接管系统文件所有权 (takeown)"}, true
	case "kubectl":
		return classifyKubectl(args)
	}
	if strings.HasPrefix(name, "mkfs.") {
		return Match{Rule: "system_risk", Summary: "格式化文件系统 (" + name + ")"}, true
	}
	return Match{}, false
}

func classifyGit(args []string) (Match, bool) {
	sub, rest := findGitSubcommand(args)
	switch sub {
	case "push":
		for _, a := range rest {
			if a == "-f" || a == "--force" || strings.HasPrefix(a, "--force-with-lease") || a == "--delete" || a == "-d" {
				return Match{Rule: "git_push_force", Summary: "Git 强制推送或删除远端分支 (git push " + a + ")"}, true
			}
		}
		return Match{Rule: "git_push", Summary: "Git 推送提交到远端仓库 (git push)"}, true
	case "reset":
		for _, a := range rest {
			if a == "--hard" {
				return Match{Rule: "git_destructive", Summary: "Git 强制丢弃工作区修改 (git reset --hard)"}, true
			}
		}
	case "clean":
		for _, a := range rest {
			if strings.HasPrefix(a, "-") && strings.Contains(a, "f") {
				return Match{Rule: "git_destructive", Summary: "Git 清理未跟踪文件 (git clean)"}, true
			}
		}
	case "checkout":
		for _, a := range rest {
			if a == "." {
				return Match{Rule: "git_destructive", Summary: "Git 丢弃工作区全部未提交改动 (git checkout .)"}, true
			}
		}
	case "restore":
		hasStagedOnly := false
		hasDotOrWorktree := false
		for _, a := range rest {
			if a == "--staged" || a == "-S" {
				hasStagedOnly = true
			}
			if a == "--worktree" || a == "-W" {
				hasStagedOnly = false
			}
			if a == "." {
				hasDotOrWorktree = true
			}
		}
		if hasDotOrWorktree && !hasStagedOnly {
			return Match{Rule: "git_destructive", Summary: "Git 还原丢弃工作区改动 (git restore .)"}, true
		}
	case "rebase":
		return Match{Rule: "git_rebase", Summary: "Git 变基改写提交历史 (git rebase)"}, true
	case "branch":
		for _, a := range rest {
			if a == "-D" {
				return Match{Rule: "git_branch_delete", Summary: "Git 强制删除分支 (git branch -D)"}, true
			}
		}
	}
	return Match{}, false
}

func findGitSubcommand(args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" {
			continue
		}
		switch a {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--super-prefix", "--config-env":
			i++ // skip flag value
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return strings.ToLower(a), args[i+1:]
	}
	return "", nil
}

func classifyDocker(args []string) (Match, bool) {
	// Skip leading global flags like `--context foo` or `-H tcp://...`
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "-H" || a == "--host" || a == "--context" || a == "-c" || a == "--config" {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			i++
			continue
		}
		break
	}
	if i >= len(args) {
		return Match{}, false
	}
	sub := strings.ToLower(args[i])
	rest := args[i+1:]
	switch sub {
	case "rmi", "stop", "kill":
		return Match{Rule: "docker_risk", Summary: "Docker 停止容器或删除镜像 (docker " + sub + ")"}, true
	case "rm":
		return Match{Rule: "docker_risk", Summary: "Docker 删除容器 (docker rm)"}, true
	case "system", "volume", "image", "container", "network", "builder":
		if len(rest) > 0 {
			act := strings.ToLower(rest[0])
			if act == "prune" || act == "rm" || act == "remove" {
				return Match{Rule: "docker_risk", Summary: "Docker 资源清理/删除 (docker " + sub + " " + act + ")"}, true
			}
		}
	case "compose":
		for _, tok := range rest {
			lower := strings.ToLower(tok)
			if lower == "down" || lower == "rm" || lower == "stop" || lower == "kill" {
				return Match{Rule: "docker_risk", Summary: "Docker Compose 停止或销毁服务 (docker compose " + lower + ")"}, true
			}
		}
	}
	return Match{}, false
}

func classifySystemctl(args []string) (Match, bool) {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		act := strings.ToLower(a)
		switch act {
		case "stop", "disable", "restart", "reload-or-restart", "mask", "kill", "poweroff", "reboot", "halt":
			return Match{Rule: "system_risk", Summary: "变更系统服务状态 (systemctl " + act + ")"}, true
		default:
			return Match{}, false
		}
	}
	return Match{}, false
}

func classifyKubectl(args []string) (Match, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-n" || a == "--namespace" || a == "--context" || a == "--kubeconfig" || a == "-s" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		act := strings.ToLower(a)
		switch act {
		case "delete", "drain", "cordon", "taint":
			return Match{Rule: "system_risk", Summary: "Kubernetes 集群高危变更 (kubectl " + act + ")"}, true
		default:
			return Match{}, false
		}
	}
	return Match{}, false
}

func normalizeBinName(raw string) string {
	raw = strings.Trim(raw, `"'`)
	// Handle both `/` and `\` regardless of current runtime GOOS.
	if idx := strings.LastIndexAny(raw, `/\`); idx >= 0 {
		raw = raw[idx+1:]
	}
	lower := strings.ToLower(strings.TrimSpace(raw))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".ps1", ".sh"} {
		if strings.HasSuffix(lower, ext) {
			lower = strings.TrimSuffix(lower, ext)
			break
		}
	}
	return filepath.Base(lower)
}

func stripCommandWrappers(tokens []string) []string {
	i := 0
	for i < len(tokens) {
		tok := tokens[i]
		// Skip inline KEY=VALUE env assignments (excluding Windows drive paths like C:\...).
		if eq := strings.IndexByte(tok, '='); eq > 0 && !strings.ContainsAny(tok[:eq], `/\:`) {
			i++
			continue
		}
		low := normalizeBinName(tok)
		switch low {
		case "sudo":
			i++
			for i < len(tokens) && strings.HasPrefix(tokens[i], "-") {
				if tokens[i] == "-u" || tokens[i] == "-g" || tokens[i] == "-C" {
					i += 2
				} else {
					i++
				}
			}
		case "env", "nohup", "command", "time", "nice":
			i++
			for i < len(tokens) && (strings.HasPrefix(tokens[i], "-") || strings.Contains(tokens[i], "=")) {
				i++
			}
		case "&": // PowerShell call operator `& git push`
			i++
		default:
			return tokens[i:]
		}
	}
	return nil
}

func extractNestedShellScript(head string, args []string) (string, bool) {
	switch head {
	case "sh", "bash", "zsh", "dash", "ksh":
		for i := 0; i < len(args); i++ {
			if (args[i] == "-c" || args[i] == "-lc") && i+1 < len(args) {
				return args[i+1], true
			}
		}
	case "powershell", "pwsh":
		for i := 0; i < len(args); i++ {
			low := strings.ToLower(args[i])
			if (low == "-c" || low == "-command") && i+1 < len(args) {
				return args[i+1], true
			}
		}
	case "cmd":
		for i := 0; i < len(args); i++ {
			if strings.EqualFold(args[i], "/c") && i+1 < len(args) {
				return strings.Join(args[i+1:], " "), true
			}
		}
	}
	return "", false
}

func splitShellSegments(cmdLine string) []string {
	var segments []string
	var cur strings.Builder
	quote := rune(0)
	escaped := false

	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			segments = append(segments, s)
		}
		cur.Reset()
	}

	runes := []rune(cmdLine)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			// Only treat backslash as an escape before quotes or shell metacharacters, preserving Windows paths.
			if i+1 < len(runes) && strings.ContainsRune(`"'\|&; `, runes[i+1]) && quote != 0 {
				escaped = true
				cur.WriteRune(r)
				continue
			}
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			}
			cur.WriteRune(r)
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			cur.WriteRune(r)
			continue
		}
		switch r {
		case ';', '\n', '\r':
			flush()
		case '|':
			if i+1 < len(runes) && runes[i+1] == '|' {
				i++
			}
			flush()
		case '&':
			if i+1 < len(runes) && runes[i+1] == '&' {
				i++
			}
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return segments
}

func tokenizeShellSegment(seg string) []string {
	var tokens []string
	var cur strings.Builder
	quote := rune(0)
	escaped := false
	started := false

	runes := []rune(seg)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if escaped {
			cur.WriteRune(r)
			escaped = false
			started = true
			continue
		}
		if r == '\\' && quote == '"' && i+1 < len(runes) && (runes[i+1] == '"' || runes[i+1] == '\\') {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			started = true
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			started = true
			continue
		}
		if r == ' ' || r == '\t' {
			if started {
				tokens = append(tokens, cur.String())
				cur.Reset()
				started = false
			}
			continue
		}
		cur.WriteRune(r)
		started = true
	}
	if started {
		tokens = append(tokens, cur.String())
	}
	return tokens
}
