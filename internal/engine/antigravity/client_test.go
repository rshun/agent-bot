package antigravity

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestBuildArgsAndPrompt(t *testing.T) {
	c := &Client{
		DefaultModel: DefaultModels[0],
		InboxDir:     t.TempDir(),
		Workspace:    t.TempDir(),
	}

	t.Run("new session with write dirs and attached image", func(t *testing.T) {
		args, prompt, cleanup, err := c.buildArgs(ReplyOptions{
			Model:      "gemini-4-neon-high",
			Prompt:     "check this",
			WebSearch:  true,
			WriteDirs:  []string{"/srv/work"},
			ShellTools: true,
			Memories:   []string{"Prefers Go", "line1\nline2"},
			React:      true,
			Images:     []Image{{MIME: "image/png", Data: []byte("PNG")}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()

		for _, want := range []string{"--input-format", "stream-json", "--output-format", "stream-json", "--disable-slash-commands", "--model", "gemini-4-neon-high", "--add-dir", "/srv/work", c.InboxDir} {
			if !slices.Contains(args, want) {
				t.Fatalf("missing arg %q in %v", want, args)
			}
		}
		if slices.Contains(args, "--conversation") {
			t.Fatalf("did not expect --conversation on new session: %v", args)
		}
		for _, wantText := range []string{"- Prefers Go", "- line1 line2", "agentbot__react", "agy-img-", "check this"} {
			if !strings.Contains(prompt, wantText) {
				t.Fatalf("expected %q in prompt:\n%s", wantText, prompt)
			}
		}
	})

	t.Run("resume session without write dirs", func(t *testing.T) {
		args, prompt, cleanup, err := c.buildArgs(ReplyOptions{
			SessionID: "conv-abc",
			Model:     "gemini-4-hydrogen-medium",
			Prompt:    "hi",
		})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()

		if !slices.Contains(args, "--conversation") || !slices.Contains(args, "conv-abc") {
			t.Fatalf("expected --conversation conv-abc in %v", args)
		}
		if !strings.Contains(prompt, "/dir add rw /absolute/path") || !strings.Contains(prompt, "/shell on") {
			t.Fatalf("expected /dir and /shell guidance in prompt:\n%s", prompt)
		}
		if strings.Contains(prompt, "via /auth on") || strings.Contains(prompt, "/search on") {
			t.Fatalf("unexpected legacy command hint in prompt:\n%s", prompt)
		}
	})

	t.Run("json schema writes temp file and cleans up", func(t *testing.T) {
		args, prompt, cleanup, err := c.buildArgs(ReplyOptions{
			Model:      "gemini-4-hydrogen-medium",
			Prompt:     "every day at 9am",
			JSONSchema: `{"type":"object"}`,
		})
		if err != nil {
			t.Fatal(err)
		}
		idx := slices.Index(args, "--json-schema")
		if idx < 0 || idx+1 >= len(args) {
			cleanup()
			t.Fatalf("missing --json-schema in %v", args)
		}
		schemaPath := args[idx+1]
		data, err := os.ReadFile(schemaPath)
		if err != nil || string(data) != `{"type":"object"}` {
			cleanup()
			t.Fatalf("unexpected schema file %q err=%v", string(data), err)
		}
		if !strings.Contains(prompt, "Do not call any tools") {
			cleanup()
			t.Fatalf("expected tool-free instruction in schema prompt: %s", prompt)
		}
		cleanup()
		if _, err := os.Stat(schemaPath); !os.IsNotExist(err) {
			t.Fatalf("schema file not cleaned up")
		}
	})
}

func TestEnvWithoutSecretsScrubsTokens(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "placeholder_tg_token")
	t.Setenv("DISCORD_BOT_TOKEN", "placeholder_dc_token")
	t.Setenv("DATA_DIR", "/tmp/data")
	t.Setenv("SAFE_CUSTOM_VAR", "keep_me")

	env := envWithoutSecrets()
	for _, kv := range env {
		if strings.HasPrefix(kv, "TELEGRAM_BOT_TOKEN=") || strings.HasPrefix(kv, "DISCORD_BOT_TOKEN=") || strings.HasPrefix(kv, "DATA_DIR=") {
			t.Fatalf("secret or bot config leaked into subprocess env: %s", kv)
		}
	}
	if !slices.Contains(env, "SAFE_CUSTOM_VAR=keep_me") {
		t.Fatalf("expected SAFE_CUSTOM_VAR preserved")
	}
}

func TestMergeConfiguredModelsPrefersLiveCLI(t *testing.T) {
	c := &Client{
		DefaultModel: "gemini-4-hydrogen-medium",
		ModelsList:   []string{"gemini-4-custom-pro"},
	}
	live := ModelList{
		Default:   "gemini-4-neon-high",
		Current:   "gemini-4-neon-high",
		Names:     []string{"gemini-4-neon-high", "claude-opus-5-5-high"},
		Available: []string{"gemini-4-neon-high", "claude-opus-5-5-high"},
	}
	merged := c.mergeConfiguredModels(live)
	if merged.Default != "gemini-4-neon-high" || merged.Current != "gemini-4-neon-high" {
		t.Fatalf("static DefaultModel overrode live CLI models: %+v", merged)
	}
	if slices.Contains(merged.Names, "gemini-4-hydrogen-medium") {
		t.Fatalf("stale static DefaultModel leaked into live Names: %v", merged.Names)
	}
	if !slices.Contains(merged.Names, "gemini-4-custom-pro") {
		t.Fatalf("configured ModelsList missing from Names: %v", merged.Names)
	}
}

func TestSanitizeJSONSchemaRemovesEmptyEnumValues(t *testing.T) {
	dirty := `{
		"type": "object",
		"additionalProperties": false,
		"required": ["kind", "target_platform", "tags", "only_empty", "empty_arr", "mode", "priority"],
		"properties": {
			"kind": {"type": "string", "enum": ["", "once", "daily"]},
			"target_platform": {
				"type": "object",
				"properties": {
					"channel": {"type": "string", "enum": ["", "slack", "feishu", "dingtalk"]}
				}
			},
			"tags": {
				"type": "array",
				"items": {"type": "string", "enum": ["", "urgent", "routine"]}
			},
			"only_empty": {"type": "string", "enum": [""]},
			"empty_arr": {"type": "string", "enum": []},
			"mode": {
				"anyOf": [
					{"type": "string", "enum": [""]},
					{"type": "string", "enum": ["auto", ""]}
				]
			},
			"priority": {"type": "integer", "enum": [0, 1, 2]}
		}
	}`

	c := &Client{
		DefaultModel: DefaultModels[0],
		InboxDir:     t.TempDir(),
	}
	args, _, cleanup, err := c.buildArgs(ReplyOptions{
		Model:      DefaultModels[0],
		Prompt:     "test schema sanitization",
		JSONSchema: dirty,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	idx := slices.Index(args, "--json-schema")
	if idx < 0 || idx+1 >= len(args) {
		t.Fatalf("missing --json-schema in %v", args)
	}
	data, err := os.ReadFile(args[idx+1])
	if err != nil {
		t.Fatal(err)
	}

	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("sanitized schema is not valid JSON: %v\n%s", err, string(data))
	}
	assertNoEmptyEnumsInNode(t, "$", parsed)

	props := parsed["properties"].(map[string]any)
	kindEnum := toStringSlice(t, props["kind"].(map[string]any)["enum"])
	if !slices.Equal(kindEnum, []string{"once", "daily"}) {
		t.Fatalf("unexpected kind.enum: %v", kindEnum)
	}

	nestedProps := props["target_platform"].(map[string]any)["properties"].(map[string]any)
	chanEnum := toStringSlice(t, nestedProps["channel"].(map[string]any)["enum"])
	if !slices.Equal(chanEnum, []string{"slack", "feishu", "dingtalk"}) {
		t.Fatalf("unexpected nested channel.enum: %v", chanEnum)
	}

	tagsItems := props["tags"].(map[string]any)["items"].(map[string]any)
	tagsEnum := toStringSlice(t, tagsItems["enum"])
	if !slices.Equal(tagsEnum, []string{"urgent", "routine"}) {
		t.Fatalf("unexpected tags.items.enum: %v", tagsEnum)
	}

	if _, hasEnum := props["only_empty"].(map[string]any)["enum"]; hasEnum {
		t.Fatalf("expected single-empty-string enum constraint to be dropped: %#v", props["only_empty"])
	}
	if _, hasEnum := props["empty_arr"].(map[string]any)["enum"]; hasEnum {
		t.Fatalf("expected empty enum array constraint to be dropped: %#v", props["empty_arr"])
	}

	anyOf := props["mode"].(map[string]any)["anyOf"].([]any)
	if _, hasEnum := anyOf[0].(map[string]any)["enum"]; hasEnum {
		t.Fatalf("expected anyOf[0].enum to be dropped: %#v", anyOf[0])
	}
	anyOf1Enum := toStringSlice(t, anyOf[1].(map[string]any)["enum"])
	if !slices.Equal(anyOf1Enum, []string{"auto"}) {
		t.Fatalf("unexpected anyOf[1].enum: %v", anyOf1Enum)
	}

	prioEnum := props["priority"].(map[string]any)["enum"].([]any)
	if len(prioEnum) != 3 {
		t.Fatalf("expected integer enum preserved, got %#v", prioEnum)
	}
}

func assertNoEmptyEnumsInNode(t *testing.T, path string, node any) {
	t.Helper()
	switch v := node.(type) {
	case map[string]any:
		if rawEnum, ok := v["enum"].([]any); ok {
			if len(rawEnum) == 0 {
				t.Fatalf("%s.enum is empty", path)
			}
			for i, item := range rawEnum {
				if s, isStr := item.(string); isStr && s == "" {
					t.Fatalf("%s.enum[%d] still contains empty string", path, i)
				}
			}
		}
		for k, child := range v {
			assertNoEmptyEnumsInNode(t, path+"."+k, child)
		}
	case []any:
		for i, child := range v {
			assertNoEmptyEnumsInNode(t, fmt.Sprintf("%s[%d]", path, i), child)
		}
	}
}

func toStringSlice(t *testing.T, raw any) []string {
	t.Helper()
	arr, ok := raw.([]any)
	if !ok {
		t.Fatalf("expected []any, got %T (%#v)", raw, raw)
	}
	out := make([]string, len(arr))
	for i, v := range arr {
		s, ok := v.(string)
		if !ok {
			t.Fatalf("expected string at %d, got %T", i, v)
		}
		out[i] = s
	}
	return out
}
