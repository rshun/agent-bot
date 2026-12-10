package opencode

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/store"
)

// ToolUse represents a single tool invocation emitted by OpenCode CLI during a turn.
type ToolUse = engine.ToolUse

// HeadlessResult is the normalized output from one OpenCode CLI turn.
type HeadlessResult = engine.HeadlessResult

// RunError represents an error reported by the OpenCode CLI.
type RunError = engine.RunError

var (
	ansiRE           = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	reSavedImagePath = regexp.MustCompile(`(?i)(?:[A-Za-z]:\\|/)[^\s"'` + "`" + `<>|]+?\.(?:png|jpe?g|webp|gif)`)
	reCodeFenceJSON  = regexp.MustCompile("(?s)```(?:json)?\\s*(\\{.*?\\}|\\[.*?\\])\\s*```")
)

type streamEvent struct {
	Type      string       `json:"type"`
	Timestamp int64        `json:"timestamp,omitempty"`
	SessionID string       `json:"sessionID,omitempty"`
	Part      eventPart    `json:"part"`
	Error     *eventErrObj `json:"error,omitempty"`
}

type eventPart struct {
	ID        string      `json:"id,omitempty"`
	MessageID string      `json:"messageID,omitempty"`
	SessionID string      `json:"sessionID,omitempty"`
	Type      string      `json:"type,omitempty"`
	Text      string      `json:"text,omitempty"`
	Tool      string      `json:"tool,omitempty"`
	CallID    string      `json:"callID,omitempty"`
	State     *toolState  `json:"state,omitempty"`
	Tokens    *stepTokens `json:"tokens,omitempty"`
	Cost      float64     `json:"cost,omitempty"`
	Reason    string      `json:"reason,omitempty"`
}

type toolState struct {
	Status string          `json:"status,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
	Output any             `json:"output,omitempty"`
	Error  string          `json:"error,omitempty"`
}

type stepTokens struct {
	Input     int64        `json:"input"`
	Output    int64        `json:"output"`
	Reasoning int64        `json:"reasoning,omitempty"`
	Total     int64        `json:"total,omitempty"`
	Cache     *cacheTokens `json:"cache,omitempty"`
}

type cacheTokens struct {
	Read  int64 `json:"read"`
	Write int64 `json:"write"`
}

type eventErrObj struct {
	Name    string `json:"name,omitempty"`
	Message string `json:"message,omitempty"`
	Data    *struct {
		Message    string `json:"message,omitempty"`
		StatusCode int    `json:"statusCode,omitempty"`
	} `json:"data,omitempty"`
}

func (e *eventErrObj) text() string {
	if e == nil {
		return ""
	}
	if e.Data != nil && strings.TrimSpace(e.Data.Message) != "" {
		return strings.TrimSpace(e.Data.Message)
	}
	if strings.TrimSpace(e.Message) != "" {
		return strings.TrimSpace(e.Message)
	}
	return strings.TrimSpace(e.Name)
}

// ParseStream consumes NDJSON (`opencode run --format json`) from r, emits normalized
// tool progress events, accumulates token usage across steps, and returns HeadlessResult.
func ParseStream(r io.Reader, onTool func(ToolUse)) (HeadlessResult, error) {
	return parseStreamWithSession(r, onTool, nil)
}

func parseStreamWithSession(r io.Reader, onTool func(ToolUse), onSession func(string)) (HeadlessResult, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)

	var (
		res             HeadlessResult
		textParts       []string
		seenPartIDs     = make(map[string]int)
		allTextParts    []string
		seenAllPartIDs  = make(map[string]int)
		seenToolCalls   = make(map[string]bool)
		seenImages      = make(map[string]bool)
		notifiedSession string
		toolSeq         int
		stepHadWorkTool bool

		hasUsage   bool
		inTokens   int64
		outTokens  int64
		reasTokens int64
		cachedRead int64
	)
	partialText := func() string {
		if p := strings.TrimSpace(joinTextParts(textParts)); p != "" {
			return p
		}
		return strings.TrimSpace(joinTextParts(allTextParts))
	}
	notifySession := func(sid string) {
		if sid != "" && onSession != nil && sid != notifiedSession {
			notifiedSession = sid
			onSession(sid)
		}
	}

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev streamEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.SessionID != "" {
			res.SessionID = ev.SessionID
			notifySession(res.SessionID)
		} else if ev.Part.SessionID != "" {
			res.SessionID = ev.Part.SessionID
			notifySession(res.SessionID)
		}

		switch ev.Type {
		case "step_start":
			stepHadWorkTool = false

		case "text":
			clean := ansiRE.ReplaceAllString(ev.Part.Text, "")
			if clean == "" {
				continue
			}
			if ev.Part.ID != "" {
				if idx, exists := seenAllPartIDs[ev.Part.ID]; exists {
					allTextParts[idx] = clean
				} else {
					seenAllPartIDs[ev.Part.ID] = len(allTextParts)
					allTextParts = append(allTextParts, clean)
				}
			} else {
				allTextParts = append(allTextParts, clean)
			}
			if !stepHadWorkTool {
				if ev.Part.ID != "" {
					if idx, exists := seenPartIDs[ev.Part.ID]; exists {
						textParts[idx] = clean
						continue
					}
					seenPartIDs[ev.Part.ID] = len(textParts)
				}
				textParts = append(textParts, clean)
			}

		case "tool_use":
			tName := strings.TrimSpace(ev.Part.Tool)
			var input json.RawMessage
			var status string
			var outText string
			var errText string
			if ev.Part.State != nil {
				input = ev.Part.State.Input
				status = strings.ToLower(strings.TrimSpace(ev.Part.State.Status))
				outText = stringifyToolOutput(ev.Part.State.Output)
				errText = strings.TrimSpace(ev.Part.State.Error)
			}
			callKey := strings.TrimSpace(ev.Part.CallID)
			if callKey == "" {
				toolSeq++
				callKey = "seq-" + strconv.Itoa(toolSeq)
			}
			if tName != "" && !seenToolCalls[callKey] {
				seenToolCalls[callKey] = true
				norm := normalizeToolUse(tName, input)
				if !engine.IsBotActionToolCall(norm) {
					stepHadWorkTool = true
					textParts = nil
					clear(seenPartIDs)
				}
				if onTool != nil {
					onTool(norm)
				}
			}
			if (status == "completed" || status == "") && errText == "" && isImageGenTool(tName) {
				for _, p := range extractGeneratedImages(outText) {
					if !seenImages[p] {
						seenImages[p] = true
						res.GeneratedImages = append(res.GeneratedImages, p)
					}
				}
			}

		case "step_finish":
			if stepHadWorkTool {
				textParts = nil
				clear(seenPartIDs)
				stepHadWorkTool = false
			}
			if ev.Part.Reason != "" {
				res.StopReason = ev.Part.Reason
			}
			if t := ev.Part.Tokens; t != nil {
				if t.Input > 0 || t.Output > 0 || t.Reasoning > 0 || t.Total > 0 || (t.Cache != nil && (t.Cache.Read > 0 || t.Cache.Write > 0)) {
					hasUsage = true
				}
				inTokens += t.Input
				outTokens += t.Output
				reasTokens += t.Reasoning
				if t.Cache != nil {
					cachedRead += t.Cache.Read
				}
			}

		case "error":
			msg := ev.Error.text()
			if msg == "" {
				msg = "OpenCode CLI reported an error."
			}
			return HeadlessResult{}, &RunError{
				Message:     msg,
				SessionID:   res.SessionID,
				PartialText: partialText(),
			}
		}
	}

	if err := sc.Err(); err != nil {
		return HeadlessResult{}, &RunError{
			Message:     "Failed to read OpenCode CLI event stream.",
			SessionID:   res.SessionID,
			PartialText: partialText(),
		}
	}

	res.Text = strings.TrimSpace(joinTextParts(textParts))
	if hasUsage {
		inCopy := inTokens
		outCopy := outTokens
		var cachedPtr *int64
		if cachedRead > 0 {
			cCopy := cachedRead
			cachedPtr = &cCopy
		}
		var reasPtr *int64
		if reasTokens > 0 {
			rCopy := reasTokens
			reasPtr = &rCopy
		}
		res.Usage = engine.NormalizeUsage(&store.UsageTokens{
			InputTokens:           &inCopy,
			CachedInputTokens:     cachedPtr,
			OutputTokens:          &outCopy,
			ReasoningOutputTokens: reasPtr,
		})
	}
	return res, nil
}

func joinTextParts(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p == "" {
			continue
		}
		if b.Len() > 0 {
			prev := b.String()
			if !strings.HasSuffix(prev, "\n") && !strings.HasPrefix(p, "\n") {
				b.WriteString("\n\n")
			}
		}
		b.WriteString(p)
	}
	return b.String()
}

func normalizeToolUse(name string, input json.RawMessage) ToolUse {
	clean := strings.TrimSpace(name)
	lower := strings.ToLower(clean)
	// Normalize OpenCode's single-underscore MCP namespace (`agentbot_pronounce`)
	// to `agentbot__pronounce` so core progress rendering matches across engines.
	for _, prefix := range []string{"agentbot_", "grokbot_", "codexbot_"} {
		if strings.HasPrefix(lower, prefix) && !strings.HasPrefix(lower, prefix+"_") {
			clean = prefix + "_" + clean[len(prefix):]
			break
		}
	}
	if len(bytes.TrimSpace(input)) == 0 {
		input = json.RawMessage(`{}`)
	}
	return ToolUse{
		Name:  clean,
		Input: input,
	}
}

func stringifyToolOutput(out any) string {
	if out == nil {
		return ""
	}
	if s, ok := out.(string); ok {
		return s
	}
	b, err := json.Marshal(out)
	if err != nil {
		return ""
	}
	return string(b)
}

func isImageGenTool(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return lower == "generate_image" || lower == "image_gen" || strings.HasSuffix(lower, "_generate_image")
}

func extractGeneratedImages(output string) []string {
	if strings.TrimSpace(output) == "" {
		return nil
	}
	var paths []string
	var obj map[string]any
	if json.Unmarshal([]byte(output), &obj) == nil {
		for _, k := range []string{"path", "file_path", "image_path", "output_path"} {
			if s, ok := obj[k].(string); ok && hasImageExt(s) {
				paths = append(paths, filepath.Clean(s))
			}
		}
	}
	for _, m := range reSavedImagePath.FindAllString(output, -1) {
		cleaned := strings.TrimRight(m, ".,;)]}")
		if hasImageExt(cleaned) {
			paths = append(paths, filepath.Clean(cleaned))
		}
	}
	return paths
}

func hasImageExt(p string) bool {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(p))) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		return true
	default:
		return false
	}
}

// ExtractStructuredJSON extracts a JSON object or array from plain text or markdown code fences.
func ExtractStructuredJSON(text string) json.RawMessage {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	if json.Valid([]byte(trimmed)) && (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) {
		return compactJSON([]byte(trimmed))
	}
	if m := reCodeFenceJSON.FindStringSubmatch(trimmed); len(m) == 2 {
		cand := strings.TrimSpace(m[1])
		if json.Valid([]byte(cand)) {
			return compactJSON([]byte(cand))
		}
	}
	start := strings.IndexByte(trimmed, '{')
	end := strings.LastIndexByte(trimmed, '}')
	if start >= 0 && end > start {
		cand := []byte(trimmed[start : end+1])
		if json.Valid(cand) {
			return compactJSON(cand)
		}
	}
	return nil
}

func compactJSON(raw []byte) json.RawMessage {
	var buf bytes.Buffer
	if json.Compact(&buf, raw) == nil {
		return json.RawMessage(buf.Bytes())
	}
	return json.RawMessage(raw)
}
