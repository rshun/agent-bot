package opencode

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/rshun/agent-bot/internal/engine"
)

// ValidModelName validates a model identifier before passing it to `opencode run --model`.
var ValidModelName = engine.ValidModelName

// ModelList is an alias for engine.ModelList.
type ModelList = engine.ModelList

// Allowance is an alias for engine.Allowance.
type Allowance = engine.Allowance

// ParseModels parses `opencode models` line-oriented output (`provider/model` per line)
// and promotes configuredDefault when valid.
func ParseModels(raw string, configuredDefault string) ModelList {
	clean := ansiRE.ReplaceAllString(raw, "")
	var out ModelList
	seen := make(map[string]bool)

	for _, line := range strings.Split(clean, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}
		lower := strings.ToLower(trim)
		if strings.HasPrefix(lower, "warning") ||
			strings.HasPrefix(lower, "error") ||
			strings.HasPrefix(lower, "info") ||
			strings.HasPrefix(lower, "refreshing") ||
			strings.Contains(trim, " ") {
			continue
		}
		// Prefer provider/model slugs from `opencode models` output.
		if !strings.Contains(trim, "/") || !ValidModelName(trim) {
			continue
		}
		if !seen[trim] {
			seen[trim] = true
			out.Names = append(out.Names, trim)
		}
	}

	cfgDef := strings.TrimSpace(configuredDefault)
	if cfgDef != "" && ValidModelName(cfgDef) {
		if len(out.Names) == 0 || seen[cfgDef] {
			out.Default = cfgDef
			out.Current = cfgDef
		}
	}
	if out.Default == "" && len(out.Names) > 0 {
		out.Default = out.Names[0]
	}
	if out.Current == "" {
		out.Current = out.Default
	}
	out.Available = append([]string(nil), out.Names...)
	return out
}

// ReadConfiguredModel reads the optional top-level `"model"` setting from `<configDir>/opencode.json`
// or `<configDir>/opencode.jsonc` without modifying the file.
func ReadConfiguredModel(configDir string) string {
	dir := strings.TrimSpace(configDir)
	if dir == "" {
		return ""
	}
	for _, name := range []string{"opencode.json", "opencode.jsonc"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var doc struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(stripJSONC(raw), &doc) == nil {
			m := strings.TrimSpace(doc.Model)
			if ValidModelName(m) {
				return m
			}
		}
	}
	return ""
}

// ReadConfiguredProviders inspects `<authPath>` (OpenCode's `auth.json`) and returns only
// the sorted provider IDs (never reading or exposing secret values).
func ReadConfiguredProviders(authPath string) []string {
	p := strings.TrimSpace(authPath)
	if p == "" {
		return nil
	}
	raw, err := os.ReadFile(p)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || len(top) == 0 {
		return nil
	}
	names := make([]string, 0, len(top))
	for k := range top {
		k = strings.TrimSpace(k)
		if k != "" {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	return names
}

// stripJSONC strips `//` line comments, `/* ... */` block comments, and trailing commas
// outside JSON string literals so JSONC config files can be unmarshaled safely.
func stripJSONC(src []byte) []byte {
	out := make([]byte, 0, len(src))
	inString := false
	escaped := false

	for i := 0; i < len(src); i++ {
		c := src[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == '/' && i+1 < len(src) {
			if src[i+1] == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
				if i < len(src) {
					out = append(out, '\n')
				}
				continue
			}
			if src[i+1] == '*' {
				i += 2
				for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
					i++
				}
				i++
				continue
			}
		}
		out = append(out, c)
	}

	// Remove trailing commas before `}` or `]`.
	cleaned := make([]byte, 0, len(out))
	inString = false
	escaped = false
	for i := 0; i < len(out); i++ {
		c := out[i]
		if inString {
			cleaned = append(cleaned, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			cleaned = append(cleaned, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(out) && (out[j] == ' ' || out[j] == '\t' || out[j] == '\r' || out[j] == '\n') {
				j++
			}
			if j < len(out) && (out[j] == '}' || out[j] == ']') {
				continue
			}
		}
		cleaned = append(cleaned, c)
	}
	return cleaned
}
