package actions

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// WriteOpenCodeMCPConfig writes <workspaceDir>/opencode.json so OpenCode CLI
// invokes `agent-bot mcp-bridge` over stdio while inheriting AGENTBOT_TURN_TOKEN per turn.
// It refuses to overwrite a config containing user-managed settings or MCP servers.
func WriteOpenCodeMCPConfig(workspaceDir, botBin string, port int) error {
	if strings.TrimSpace(workspaceDir) == "" {
		return errors.New("workspaceDir is required")
	}
	if strings.TrimSpace(botBin) == "" {
		return errors.New("botBin is required")
	}
	if port <= 0 {
		return errors.New("port must be positive")
	}
	path := filepath.Join(workspaceDir, "opencode.json")
	current, err := os.ReadFile(path)
	switch {
	case err == nil:
		if !IsManagedOpenCodeConfig(current) {
			return ErrUnmanaged
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}

	mcpURL := fmt.Sprintf("http://127.0.0.1:%d/mcp", port)
	payload := map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"mcp": map[string]any{
			"agentbot": map[string]any{
				"type":    "local",
				"command": []string{botBin, "mcp-bridge", "--url", mcpURL},
				"enabled": true,
			},
		},
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	content := string(encoded) + "\n"
	if string(current) == content {
		return nil
	}
	return writeAtomic(path, content)
}

// IsManagedOpenCodeConfig reports whether raw JSON in <workspace>/opencode.json was
// generated solely by agent-bot (containing only schema, bot-managed permissions/tools,
// and reserved agentbot MCP entries).
func IsManagedOpenCodeConfig(raw []byte) bool {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return false
	}
	for k := range top {
		switch k {
		case "$schema", "mcp", "permission", "permissions", "tools":
		default:
			return false
		}
	}
	rawMCP, hasMCP := top["mcp"]
	if !hasMCP {
		_, hasPerm := top["permission"]
		_, hasPerms := top["permissions"]
		return hasPerm || hasPerms
	}
	var mcpMap map[string]json.RawMessage
	if err := json.Unmarshal(rawMCP, &mcpMap); err != nil || mcpMap == nil {
		return false
	}
	if rawServers, isV2 := mcpMap["servers"]; isV2 {
		for k := range mcpMap {
			if k != "servers" && k != "timeout" {
				return false
			}
		}
		var servers map[string]json.RawMessage
		if err := json.Unmarshal(rawServers, &servers); err != nil || servers == nil {
			return false
		}
		return allReservedServerNames(servers)
	}
	return allReservedServerNames(mcpMap)
}

func allReservedServerNames(servers map[string]json.RawMessage) bool {
	for name := range servers {
		n := strings.TrimSpace(name)
		if !strings.EqualFold(n, "agentbot") &&
			!strings.EqualFold(n, "grokbot") &&
			!strings.EqualFold(n, "codexbot") {
			return false
		}
	}
	return true
}
