package opencode

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/rshun/agent-bot/internal/actions"
)

const managedRulesHead = "<!-- managed by agent-bot; do not edit -->"

// ErrUnmanagedConfig indicates an existing workspace config or rules file is user-managed.
var ErrUnmanagedConfig = errors.New("workspace opencode config is not managed by agent-bot")

// TurnPolicy describes the per-turn tool and directory permissions enforced via opencode.json.
type TurnPolicy struct {
	JSONSchemaOnly bool
	ShellTools     bool
	WebSearch      bool
	ReadDirs       []string
	WriteDirs      []string
	InboxDir       string
	MediaDir       string
	DenyPaths      []string
}

type v2PermRule struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

// EnsureWorkspaceRules writes <workspaceDir>/AGENTS.md with baseline bot safety boundaries.
func EnsureWorkspaceRules(workspaceDir string) error {
	if strings.TrimSpace(workspaceDir) == "" {
		return nil
	}
	path := filepath.Join(workspaceDir, "AGENTS.md")
	current, err := os.ReadFile(path)
	switch {
	case err == nil:
		s := string(current)
		if !strings.HasPrefix(s, managedRulesHead+"\n") && !strings.HasPrefix(s, managedRulesHead+"\r\n") {
			return ErrUnmanagedConfig
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}

	content := managedRulesHead + "\n" +
		"You are operating as a private assistant inside agent-bot.\n" +
		"- Never read, print, or expose bot secrets, `.env` files, `auth.json`, SSH keys, or `bot.db`.\n" +
		"- Never suggest `/auth on` or `/search on`; those commands do not exist in agent-bot.\n" +
		"- File writes require user authorization via `/dir add rw /absolute/path` (or saying \"允许写入 /absolute/path\").\n" +
		"- Server shell execution requires `/shell on` (or saying \"开启命令执行\").\n" +
		"- Do not show or narrate internal retrieval steps, tool/MCP names, search queries, internal file paths, or shell commands you executed, and do not paste raw command/tool outputs unless the user explicitly asks for those details; give the final answer directly.\n"
	if string(current) == content {
		return nil
	}
	return writeAtomicBytes(path, []byte(content), 0o600)
}

// EnsureTurnWorkspaceConfig writes <workspaceDir>/opencode.json with per-turn tool permissions
// and the local agentbot stdio MCP bridge. It refuses to overwrite user-managed configs.
func EnsureTurnWorkspaceConfig(workspaceDir, botBin, mcpURL string, isV2 bool, policy TurnPolicy) error {
	if strings.TrimSpace(workspaceDir) == "" {
		return nil
	}
	path := filepath.Join(workspaceDir, "opencode.json")
	current, err := os.ReadFile(path)
	switch {
	case err == nil:
		if !actions.IsManagedOpenCodeConfig(current) {
			return ErrUnmanagedConfig
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}

	encoded, err := BuildConfigJSON(isV2, botBin, mcpURL, policy)
	if err != nil {
		return err
	}
	if string(current) == string(encoded) {
		return nil
	}
	return writeAtomicBytes(path, encoded, 0o600)
}

// BuildConfigJSON constructs the serialized opencode.json content for either OpenCode V2 or V1.
func BuildConfigJSON(isV2 bool, botBin, mcpURL string, policy TurnPolicy) ([]byte, error) {
	var payload map[string]any
	if isV2 {
		payload = buildV2Config(botBin, mcpURL, policy)
	} else {
		payload = buildV1Config(botBin, mcpURL, policy)
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

func buildV2Config(botBin, mcpURL string, policy TurnPolicy) map[string]any {
	top := map[string]any{
		"$schema": "https://opencode.ai/config.json",
	}
	if policy.JSONSchemaOnly {
		top["permissions"] = []v2PermRule{
			{Action: "*", Resource: "*", Effect: "deny"},
		}
		return top
	}

	if strings.TrimSpace(botBin) != "" && strings.TrimSpace(mcpURL) != "" {
		top["mcp"] = map[string]any{
			"servers": map[string]any{
				"agentbot": map[string]any{
					"type":     "local",
					"command":  []string{botBin, "mcp-bridge", "--url", mcpURL},
					"codemode": false,
				},
			},
		}
	}

	// OpenCode evaluates rules in order and the LAST matching rule wins.
	rules := []v2PermRule{
		{Action: "*", Resource: "*", Effect: "allow"},
		{Action: "question", Resource: "*", Effect: "deny"},
	}
	if !policy.ShellTools {
		rules = append(rules, v2PermRule{Action: "shell", Resource: "*", Effect: "deny"})
	}
	if !policy.WebSearch {
		rules = append(rules,
			v2PermRule{Action: "websearch", Resource: "*", Effect: "deny"},
			v2PermRule{Action: "webfetch", Resource: "*", Effect: "deny"},
		)
	}

	// Block file edits everywhere by default, then open authorized writable directories.
	rules = append(rules, v2PermRule{Action: "edit", Resource: "*", Effect: "deny"})
	writeDirs := collectCleanDirs(policy.WriteDirs, policy.MediaDir)
	for _, d := range writeDirs {
		glob := dirGlobPattern(d)
		rules = append(rules,
			v2PermRule{Action: "external_directory", Resource: glob, Effect: "allow"},
			v2PermRule{Action: "edit", Resource: glob, Effect: "allow"},
		)
	}
	for _, d := range collectCleanDirs(policy.ReadDirs, policy.InboxDir) {
		glob := dirGlobPattern(d)
		rules = append(rules,
			v2PermRule{Action: "external_directory", Resource: glob, Effect: "allow"},
			v2PermRule{Action: "read", Resource: glob, Effect: "allow"},
		)
	}

	// Protected paths come last so no earlier allow can override them.
	for _, pat := range expandDenyPatterns(policy.DenyPaths) {
		rules = append(rules,
			v2PermRule{Action: "read", Resource: pat, Effect: "deny"},
			v2PermRule{Action: "edit", Resource: pat, Effect: "deny"},
			v2PermRule{Action: "external_directory", Resource: pat, Effect: "deny"},
		)
	}
	top["permissions"] = rules
	return top
}

func buildV1Config(botBin, mcpURL string, policy TurnPolicy) map[string]any {
	top := map[string]any{
		"$schema": "https://opencode.ai/config.json",
	}
	if policy.JSONSchemaOnly {
		top["permission"] = map[string]any{
			"bash":     "deny",
			"edit":     "deny",
			"webfetch": "deny",
			"question": "deny",
			"task":     "deny",
		}
		top["tools"] = map[string]any{
			"websearch": false,
			"webfetch":  false,
		}
		return top
	}

	if strings.TrimSpace(botBin) != "" && strings.TrimSpace(mcpURL) != "" {
		top["mcp"] = map[string]any{
			"agentbot": map[string]any{
				"type":    "local",
				"command": []string{botBin, "mcp-bridge", "--url", mcpURL},
				"enabled": true,
			},
		}
	}

	bashPerm := "deny"
	if policy.ShellTools {
		bashPerm = "allow"
	}
	webPerm := "deny"
	if policy.WebSearch {
		webPerm = "allow"
	}

	editRules := map[string]string{"*": "deny"}
	extDirs := map[string]string{}
	for _, d := range collectCleanDirs(policy.WriteDirs, policy.MediaDir) {
		glob := dirGlobPattern(d)
		editRules[glob] = "allow"
		extDirs[glob] = "allow"
	}
	for _, d := range collectCleanDirs(policy.ReadDirs, policy.InboxDir) {
		extDirs[dirGlobPattern(d)] = "allow"
	}
	readRules := map[string]string{"*": "allow"}
	for _, pat := range expandDenyPatterns(policy.DenyPaths) {
		readRules[pat] = "deny"
		editRules[pat] = "deny"
		extDirs[pat] = "deny"
	}

	perm := map[string]any{
		"bash":     bashPerm,
		"edit":     editRules,
		"read":     readRules,
		"webfetch": webPerm,
		"question": "deny",
	}
	if len(extDirs) > 0 {
		perm["external_directory"] = extDirs
	}
	top["permission"] = perm
	if !policy.WebSearch {
		top["tools"] = map[string]any{
			"websearch": false,
			"webfetch":  false,
		}
	}
	return top
}

func collectCleanDirs(list []string, extra string) []string {
	seen := make(map[string]bool, len(list)+1)
	var out []string
	add := func(raw string) {
		d := strings.TrimSpace(raw)
		if d == "" {
			return
		}
		if abs, err := filepath.Abs(d); err == nil {
			d = abs
		}
		d = filepath.Clean(d)
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	for _, item := range list {
		add(item)
	}
	add(extra)
	return out
}

func normalizePermPath(p string) string {
	s := filepath.ToSlash(strings.TrimSpace(p))
	return strings.TrimRight(s, "/")
}

func dirGlobPattern(dir string) string {
	norm := normalizePermPath(dir)
	if norm == "" {
		return "*"
	}
	return norm + "/*"
}

func expandDenyPatterns(denyPaths []string) []string {
	seen := make(map[string]bool, len(denyPaths)*2+2)
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	add("*.env")
	add("*.env.*")
	add("*.pem")
	for _, raw := range denyPaths {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if suffix, ok := strings.CutPrefix(entry, "**/"); ok {
			add("*" + filepath.ToSlash(suffix))
			continue
		}
		norm := normalizePermPath(entry)
		if norm == "" {
			continue
		}
		add(norm)
		add(norm + "/*")
	}
	return out
}
