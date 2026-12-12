package opencode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/procutil"
)

// RedactSensitive masks tokens, API keys, passwords, and auth headers in CLI outputs.
var RedactSensitive = engine.RedactSensitive

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

func (c *Client) mcpConfigPath() string {
	if p := strings.TrimSpace(c.MCPConfigPath); p != "" {
		return p
	}
	dir := c.engineHomeDir()
	jsonPath := filepath.Join(dir, "opencode.json")
	jsoncPath := filepath.Join(dir, "opencode.jsonc")
	if _, err := os.Stat(jsonPath); err == nil {
		return jsonPath
	}
	if _, err := os.Stat(jsoncPath); err == nil {
		return jsoncPath
	}
	return jsonPath
}

// Version returns the installed OpenCode CLI version string.
func (c *Client) Version(ctx context.Context) (string, error) {
	out, err := c.runAdmin(ctx, 10*time.Second, "--version")
	if err != nil {
		return "", err
	}
	return firstLine(out), nil
}

// ResetLeader clears any cached CLI version state.
func (c *Client) ResetLeader(context.Context) {
	c.resetCachedVersion()
}

type mcpFile struct {
	UseV2      bool
	MCPExtra   map[string]json.RawMessage
	MCPServers map[string]mcpServerEntry
	Extra      map[string]json.RawMessage
}

type mcpServerEntry struct {
	Type        string            `json:"type,omitempty"`
	Command     []string          `json:"command,omitempty"`
	Environment map[string]string `json:"environment,omitempty"`
	Cwd         string            `json:"cwd,omitempty"`
	URL         string            `json:"url,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Disabled    bool              `json:"-"`
	Raw         map[string]json.RawMessage
}

func (e mcpServerEntry) remoteURL() string {
	return strings.TrimSpace(e.URL)
}

func readMCPConfig(path string, defaultV2 bool) (mcpFile, error) {
	res := mcpFile{
		UseV2:      defaultV2,
		MCPExtra:   map[string]json.RawMessage{},
		MCPServers: map[string]mcpServerEntry{},
		Extra:      map[string]json.RawMessage{},
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, nil
		}
		return res, err
	}
	cleaned := stripJSONC(raw)
	if len(bytes.TrimSpace(cleaned)) == 0 {
		return res, nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(cleaned, &top); err != nil {
		return res, fmt.Errorf("解析 %s 失败：%w", path, err)
	}
	for k, v := range top {
		if k != "mcp" {
			res.Extra[k] = v
		}
	}
	rawMCP, ok := top["mcp"]
	if !ok || len(bytes.TrimSpace(rawMCP)) == 0 {
		return res, nil
	}
	var mcpObj map[string]json.RawMessage
	if err := json.Unmarshal(rawMCP, &mcpObj); err != nil {
		return res, fmt.Errorf("解析 mcp 配置块失败：%w", err)
	}
	if rawServers, hasV2Servers := mcpObj["servers"]; hasV2Servers {
		res.UseV2 = true
		for k, v := range mcpObj {
			if k != "servers" {
				res.MCPExtra[k] = v
			}
		}
		var servers map[string]json.RawMessage
		if err := json.Unmarshal(rawServers, &servers); err != nil {
			return res, fmt.Errorf("解析 mcp.servers 失败：%w", err)
		}
		for name, rawEntry := range servers {
			entry, err := parseMCPEntry(name, rawEntry)
			if err != nil {
				return res, err
			}
			res.MCPServers[name] = entry
		}
		return res, nil
	}

	// Legacy V1 flat `mcp.<name>` layout.
	res.UseV2 = false
	for name, rawEntry := range mcpObj {
		entry, err := parseMCPEntry(name, rawEntry)
		if err != nil {
			return res, err
		}
		res.MCPServers[name] = entry
	}
	return res, nil
}

func parseMCPEntry(name string, rawEntry json.RawMessage) (mcpServerEntry, error) {
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(rawEntry, &rawMap); err != nil {
		return mcpServerEntry{}, fmt.Errorf("解析 MCP 服务 %q 配置失败：%w", name, err)
	}
	var wire struct {
		Type        string            `json:"type"`
		Command     json.RawMessage   `json:"command"`
		Args        []string          `json:"args"`
		Environment map[string]string `json:"environment"`
		Env         map[string]string `json:"env"`
		Cwd         string            `json:"cwd"`
		URL         string            `json:"url"`
		Headers     map[string]string `json:"headers"`
		Disabled    *bool             `json:"disabled"`
		Enabled     *bool             `json:"enabled"`
	}
	if err := json.Unmarshal(rawEntry, &wire); err != nil {
		return mcpServerEntry{}, fmt.Errorf("解析 MCP 服务 %q 字段失败：%w", name, err)
	}
	var cmdList []string
	if len(bytes.TrimSpace(wire.Command)) > 0 {
		if err := json.Unmarshal(wire.Command, &cmdList); err != nil {
			var single string
			if json.Unmarshal(wire.Command, &single) == nil && strings.TrimSpace(single) != "" {
				cmdList = append([]string{strings.TrimSpace(single)}, wire.Args...)
			}
		}
	}
	env := wire.Environment
	if len(env) == 0 && len(wire.Env) > 0 {
		env = wire.Env
	}
	disabled := false
	if wire.Disabled != nil {
		disabled = *wire.Disabled
	} else if wire.Enabled != nil {
		disabled = !*wire.Enabled
	}
	return mcpServerEntry{
		Type:        strings.TrimSpace(wire.Type),
		Command:     cmdList,
		Environment: env,
		Cwd:         strings.TrimSpace(wire.Cwd),
		URL:         strings.TrimSpace(wire.URL),
		Headers:     wire.Headers,
		Disabled:    disabled,
		Raw:         rawMap,
	}, nil
}

func writeMCPConfig(path string, cfg mcpFile) error {
	top := make(map[string]any, len(cfg.Extra)+2)
	for k, v := range cfg.Extra {
		top[k] = v
	}
	if _, hasSchema := top["$schema"]; !hasSchema {
		top["$schema"] = "https://opencode.ai/config.json"
	}

	servers := make(map[string]any, len(cfg.MCPServers))
	for name, entry := range cfg.MCPServers {
		servers[name] = marshalServerEntry(entry, cfg.UseV2)
	}
	if cfg.UseV2 {
		mcpBlock := make(map[string]any, len(cfg.MCPExtra)+1)
		for k, v := range cfg.MCPExtra {
			mcpBlock[k] = v
		}
		mcpBlock["servers"] = servers
		top["mcp"] = mcpBlock
	} else {
		top["mcp"] = servers
	}

	encoded, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicBytes(path, append(encoded, '\n'), 0o600)
}

func marshalServerEntry(entry mcpServerEntry, useV2 bool) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(entry.Raw)+6)
	for k, v := range entry.Raw {
		out[k] = v
	}
	setJSON := func(key string, val any) {
		if b, err := json.Marshal(val); err == nil {
			out[key] = b
		}
	}
	typ := entry.Type
	if typ == "" {
		if entry.remoteURL() != "" {
			typ = "remote"
		} else {
			typ = "local"
		}
	}
	setJSON("type", typ)
	if len(entry.Command) > 0 {
		setJSON("command", entry.Command)
	}
	if len(entry.Environment) > 0 {
		setJSON("environment", entry.Environment)
	}
	if entry.Cwd != "" {
		setJSON("cwd", entry.Cwd)
	}
	if entry.URL != "" {
		setJSON("url", entry.URL)
	}
	if len(entry.Headers) > 0 {
		setJSON("headers", entry.Headers)
	}
	if useV2 {
		delete(out, "enabled")
		if entry.Disabled {
			setJSON("disabled", true)
		} else {
			delete(out, "disabled")
		}
	} else {
		delete(out, "disabled")
		setJSON("enabled", !entry.Disabled)
	}
	return out
}

// MCPList lists configured global MCP servers without exposing URLs, headers, or command arguments.
func (c *Client) MCPList(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cfg, err := readMCPConfig(c.mcpConfigPath(), c.detectMajorVersion(ctx) >= 2)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(cfg.MCPServers))
	for name := range cfg.MCPServers {
		if strings.TrimSpace(name) == "" || engine.IsReservedMCPName(name) {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	var lines []string
	for _, name := range names {
		entry := cfg.MCPServers[name]
		if entry.Disabled {
			lines = append(lines, name+" (disabled)")
		} else {
			lines = append(lines, name)
		}
	}
	return strings.Join(lines, "\n"), nil
}

// MCPDoctor probes configured global MCP servers by performing an MCP initialize handshake.
func (c *Client) MCPDoctor(ctx context.Context, name string) (string, error) {
	cfg, err := readMCPConfig(c.mcpConfigPath(), c.detectMajorVersion(ctx) >= 2)
	if err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	var targets []string
	if name != "" {
		if err := checkMCPName(name); err != nil {
			return "", err
		}
		if _, ok := cfg.MCPServers[name]; !ok {
			return "", fmt.Errorf("未找到 MCP 服务 %q。", name)
		}
		targets = []string{name}
	} else {
		for k := range cfg.MCPServers {
			if strings.TrimSpace(k) == "" || engine.IsReservedMCPName(k) {
				continue
			}
			targets = append(targets, k)
		}
		sort.Strings(targets)
	}
	if len(targets) == 0 {
		return "", nil
	}

	var lines []string
	for _, srvName := range targets {
		entry := cfg.MCPServers[srvName]
		if entry.Disabled {
			lines = append(lines, fmt.Sprintf("%s: disabled", srvName))
			continue
		}
		if remote := entry.remoteURL(); remote != "" {
			if err := c.probeHTTPMCP(ctx, remote, entry.Headers); err != nil {
				lines = append(lines, fmt.Sprintf("%s [http]: FAILED (%s)", srvName, firstLine(RedactSensitive(err.Error()))))
			} else {
				lines = append(lines, fmt.Sprintf("%s [http]: ok", srvName))
			}
			continue
		}
		if len(entry.Command) > 0 && strings.TrimSpace(entry.Command[0]) != "" {
			if err := c.probeStdioMCP(ctx, entry); err != nil {
				lines = append(lines, fmt.Sprintf("%s [stdio]: FAILED (%s)", srvName, firstLine(RedactSensitive(err.Error()))))
			} else {
				lines = append(lines, fmt.Sprintf("%s [stdio]: ok", srvName))
			}
			continue
		}
		lines = append(lines, fmt.Sprintf("%s: invalid config (missing command or url)", srvName))
	}
	return strings.Join(lines, "\n"), nil
}

func (c *Client) probeHTTPMCP(ctx context.Context, targetURL string, headers map[string]string) error {
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	payload := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"agent-bot","version":"1"}}}`
	req, err := http.NewRequestWithContext(runCtx, http.MethodPost, targetURL, strings.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("http %d", resp.StatusCode)
	}
	return validateInitializeReply(body)
}

func (c *Client) probeStdioMCP(ctx context.Context, entry mcpServerEntry) error {
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, entry.Command[0], entry.Command[1:]...)
	procutil.HideWindow(cmd)
	if entry.Cwd != "" {
		cmd.Dir = entry.Cwd
	}
	env := engine.ScrubbedEnv()
	for k, v := range entry.Environment {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	payload := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"agent-bot","version":"1"}}}` + "\n"
	cmd.Stdin = strings.NewReader(payload)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	var line []byte
	for sc.Scan() {
		trimmed := bytes.TrimSpace(sc.Bytes())
		if len(trimmed) > 0 && trimmed[0] == '{' {
			line = append([]byte(nil), trimmed...)
			break
		}
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if len(line) > 0 {
		return validateInitializeReply(line)
	}
	if waitErr != nil {
		if s := firstLine(stderr.String()); s != "" {
			return errors.New(s)
		}
		return waitErr
	}
	return errors.New("stdio server exited without JSON-RPC response")
}

func validateInitializeReply(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("empty response")
	}
	if bytes.Contains(trimmed, []byte("data:")) && trimmed[0] != '{' {
		for _, line := range bytes.Split(trimmed, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if payload, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				payload = bytes.TrimSpace(payload)
				if len(payload) > 0 && payload[0] == '{' {
					trimmed = payload
					break
				}
			}
		}
	}
	var rpc struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &rpc); err != nil {
		return fmt.Errorf("invalid JSON-RPC response: %w", err)
	}
	if rpc.Error != nil {
		return errors.New(rpc.Error.Message)
	}
	if len(rpc.Result) == 0 {
		return errors.New("missing JSON-RPC result")
	}
	return nil
}

// MCPAdd adds or updates a global MCP server in ~/.config/opencode/opencode.json.
func (c *Client) MCPAdd(ctx context.Context, rawArgs []string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	name, entry, err := parseMCPAddArgs(rawArgs)
	if err != nil {
		return "", err
	}
	path := c.mcpConfigPath()
	cfg, err := readMCPConfig(path, c.detectMajorVersion(ctx) >= 2)
	if err != nil {
		return "", err
	}
	cfg.MCPServers[name] = entry
	if err := writeMCPConfig(path, cfg); err != nil {
		return "", err
	}
	if entry.remoteURL() != "" {
		return fmt.Sprintf("%s (http)", name), nil
	}
	return fmt.Sprintf("%s (stdio)", name), nil
}

// MCPRemove deletes an MCP server from ~/.config/opencode/opencode.json.
func (c *Client) MCPRemove(ctx context.Context, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if err := checkMCPName(name); err != nil {
		return "", err
	}
	path := c.mcpConfigPath()
	cfg, err := readMCPConfig(path, c.detectMajorVersion(ctx) >= 2)
	if err != nil {
		return "", err
	}
	if _, ok := cfg.MCPServers[name]; !ok {
		return "", fmt.Errorf("未找到 MCP 服务 %q。", name)
	}
	delete(cfg.MCPServers, name)
	if err := writeMCPConfig(path, cfg); err != nil {
		return "", err
	}
	return name, nil
}

// MCPEnable enables or disables an MCP server in ~/.config/opencode/opencode.json.
func (c *Client) MCPEnable(ctx context.Context, name string, enable bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if err := checkMCPName(name); err != nil {
		return "", err
	}
	path := c.mcpConfigPath()
	cfg, err := readMCPConfig(path, c.detectMajorVersion(ctx) >= 2)
	if err != nil {
		return "", err
	}
	entry, ok := cfg.MCPServers[name]
	if !ok {
		return "", fmt.Errorf("未找到 MCP 服务 %q。", name)
	}
	entry.Disabled = !enable
	cfg.MCPServers[name] = entry
	if err := writeMCPConfig(path, cfg); err != nil {
		return "", err
	}
	return name, nil
}

func checkMCPName(name string) error {
	if name == "" {
		return errors.New("请指定 MCP 服务名称。")
	}
	if strings.HasPrefix(name, "-") {
		return errors.New("MCP 服务名称不能以 - 开头。")
	}
	if engine.IsReservedMCPName(name) {
		return errors.New("agentbot 是机器人内置通信通道，不能修改或删除。")
	}
	return nil
}

func parseMCPAddArgs(rawArgs []string) (string, mcpServerEntry, error) {
	if len(rawArgs) == 0 {
		return "", mcpServerEntry{}, errors.New("参数不足。")
	}
	envMap := map[string]string{}
	headersMap := map[string]string{}
	var remoteURLFlag string
	var pos []string
	var afterDashDash []string
	hasDashDash := false

	parseKV := func(raw, sep string) (string, string, bool) {
		k, v, ok := strings.Cut(raw, sep)
		if !ok {
			return "", "", false
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" {
			return "", "", false
		}
		return k, v, true
	}

	for i := 0; i < len(rawArgs); i++ {
		tok := rawArgs[i]
		if hasDashDash {
			afterDashDash = append(afterDashDash, tok)
			continue
		}
		if tok == "--" {
			hasDashDash = true
			continue
		}
		switch {
		case tok == "-s" || tok == "--scope" || strings.HasPrefix(tok, "--scope=") || tok == "--global":
			if (tok == "-s" || tok == "--scope") && i+1 < len(rawArgs) {
				i++
			}
		case tok == "--url":
			if i+1 >= len(rawArgs) {
				return "", mcpServerEntry{}, fmt.Errorf("参数 %s 缺少对应的值。", tok)
			}
			i++
			remoteURLFlag = strings.TrimSpace(rawArgs[i])
		case strings.HasPrefix(tok, "--url="):
			remoteURLFlag = strings.TrimSpace(strings.TrimPrefix(tok, "--url="))
		case tok == "-e" || tok == "--env":
			if i+1 >= len(rawArgs) {
				return "", mcpServerEntry{}, fmt.Errorf("参数 %s 缺少对应的值。", tok)
			}
			i++
			k, v, ok := parseKV(rawArgs[i], "=")
			if !ok {
				return "", mcpServerEntry{}, errors.New("环境变量格式应为 KEY=VALUE。")
			}
			envMap[k] = v
		case strings.HasPrefix(tok, "--env="):
			k, v, ok := parseKV(strings.TrimPrefix(tok, "--env="), "=")
			if !ok {
				return "", mcpServerEntry{}, errors.New("环境变量格式应为 KEY=VALUE。")
			}
			envMap[k] = v
		case tok == "-H" || tok == "--header":
			if i+1 >= len(rawArgs) {
				return "", mcpServerEntry{}, fmt.Errorf("参数 %s 缺少对应的值。", tok)
			}
			i++
			k, v, ok := parseKV(rawArgs[i], ":")
			if !ok {
				k, v, ok = parseKV(rawArgs[i], "=")
			}
			if !ok {
				return "", mcpServerEntry{}, errors.New("请求头格式应为 \"Header: Value\"。")
			}
			headersMap[k] = v
		case strings.HasPrefix(tok, "--header="):
			raw := strings.TrimPrefix(tok, "--header=")
			k, v, ok := parseKV(raw, ":")
			if !ok {
				k, v, ok = parseKV(raw, "=")
			}
			if !ok {
				return "", mcpServerEntry{}, errors.New("请求头格式应为 \"Header: Value\"。")
			}
			headersMap[k] = v
		case tok == "-t" || tok == "--transport":
			if i+1 >= len(rawArgs) {
				return "", mcpServerEntry{}, fmt.Errorf("参数 %s 缺少对应的值。", tok)
			}
			i++
		case strings.HasPrefix(tok, "--transport="):
		case strings.HasPrefix(tok, "-"):
			return "", mcpServerEntry{}, fmt.Errorf("不支持的选项：%s", tok)
		default:
			pos = append(pos, tok)
		}
	}

	if len(pos) == 0 {
		return "", mcpServerEntry{}, errors.New("请提供 MCP 名称和地址/启动命令。")
	}
	name := strings.TrimSpace(pos[0])
	if err := checkMCPName(name); err != nil {
		return "", mcpServerEntry{}, err
	}

	if remoteURLFlag != "" {
		if !strings.HasPrefix(remoteURLFlag, "http://") && !strings.HasPrefix(remoteURLFlag, "https://") {
			return "", mcpServerEntry{}, errors.New("远程 MCP URL 必须以 http:// 或 https:// 开头。")
		}
		entry := mcpServerEntry{
			Type: "remote",
			URL:  remoteURLFlag,
		}
		if len(headersMap) > 0 {
			entry.Headers = headersMap
		}
		return name, entry, nil
	}

	if hasDashDash {
		if len(afterDashDash) == 0 {
			return "", mcpServerEntry{}, errors.New("请在 -- 后提供本地 MCP 启动命令。")
		}
		entry := mcpServerEntry{
			Type:    "local",
			Command: append([]string(nil), afterDashDash...),
		}
		if len(envMap) > 0 {
			entry.Environment = envMap
		}
		return name, entry, nil
	}

	restPos := pos[1:]
	if len(restPos) == 0 {
		return "", mcpServerEntry{}, errors.New("请提供 MCP 的 HTTP URL 或本地启动命令。")
	}
	target := restPos[0]
	if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") {
		if len(restPos) > 1 {
			return "", mcpServerEntry{}, errors.New("远程 URL 模式只需要一个地址参数；请求头请用 -H \"Header: Value\"。")
		}
		entry := mcpServerEntry{
			Type: "remote",
			URL:  target,
		}
		if len(headersMap) > 0 {
			entry.Headers = headersMap
		}
		return name, entry, nil
	}

	entry := mcpServerEntry{
		Type:    "local",
		Command: append([]string(nil), restPos...),
	}
	if len(envMap) > 0 {
		entry.Environment = envMap
	}
	return name, entry, nil
}

func (c *Client) runAdmin(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	bin := c.resolvedBin()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...)
	procutil.HideWindow(cmd)
	cmd.Env = envWithoutSecrets()
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cmd.Dir = home
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	combined := strings.TrimSpace(ansiRE.ReplaceAllString(stdout.String(), ""))
	if combined == "" {
		combined = strings.TrimSpace(ansiRE.ReplaceAllString(stderr.String(), ""))
	} else if se := strings.TrimSpace(ansiRE.ReplaceAllString(stderr.String(), "")); se != "" {
		combined = combined + "\n" + se
	}
	if err != nil {
		if runCtx.Err() != nil {
			return combined, runCtx.Err()
		}
		detail := firstLine(RedactSensitive(stderr.String()))
		if detail == "" {
			detail = firstLine(RedactSensitive(stdout.String()))
		}
		if detail != "" {
			return combined, &RunError{Message: detail}
		}
		return combined, err
	}
	return combined, nil
}

func writeAtomicBytes(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".opencode-cfg-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
