package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func clearEngineEnvs(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"BOT_ENGINE", "ENGINE_BIN", "ENGINE_HOME", "AUTH_PATH", "ENGINE_TIMEOUT", "ENGINE_IDLE_TIMEOUT", "ENGINE_MAX_TURNS", "BOT_MODELS",
		"GROK_BIN", "GROK_MODEL", "GROK_MODELS", "GROK_HOME", "GROK_AUTH_PATH", "GROK_TIMEOUT", "GROK_MAX_TURNS",
		"CODEX_BIN", "CODEX_MODEL", "CODEX_MODELS", "CODEX_HOME", "CODEX_AUTH_PATH", "CODEX_TIMEOUT", "CODEX_TIMEOUT_MS", "CODEX_MAX_TURNS",
		"AGY_BIN", "AGY_MODEL", "AGY_MODELS", "AGY_HOME", "AGY_AUTH_PATH", "AGY_TIMEOUT", "AGY_MAX_TURNS",
		"ANTIGRAVITY_BIN", "ANTIGRAVITY_MODEL", "ANTIGRAVITY_MODELS", "ANTIGRAVITY_HOME", "ANTIGRAVITY_AUTH_PATH", "ANTIGRAVITY_TIMEOUT", "ANTIGRAVITY_MAX_TURNS",
		"OPENCODE_BIN", "OPENCODE_MODEL", "OPENCODE_MODELS", "OPENCODE_HOME", "OPENCODE_AUTH_PATH", "OPENCODE_TIMEOUT", "OPENCODE_MAX_TURNS",
		"USER", "LOGNAME",
	} {
		t.Setenv(k, "")
	}
}

func TestLoadRequiresOnePlatform(t *testing.T) {
	clearEngineEnvs(t)
	for _, k := range []string{
		"TELEGRAM_BOT_TOKEN", "DISCORD_BOT_TOKEN",
		"SLACK_BOT_TOKEN", "SLACK_APP_TOKEN",
		"FEISHU_APP_ID", "FEISHU_APP_SECRET",
		"DINGTALK_CLIENT_ID", "DINGTALK_APP_KEY", "DINGTALK_CLIENT_SECRET", "DINGTALK_APP_SECRET",
		"ALLOWED_USER_IDS", "ALLOWED_USER_ID",
		"DISCORD_ALLOWED_USER_IDS", "DISCORD_ALLOWED_USER_ID",
	} {
		t.Setenv(k, "")
	}
	if _, err := Load(); err == nil {
		t.Fatal("expected error")
	}
}

func TestLoadSlackFeishuDingTalkStandaloneAndCombined(t *testing.T) {
	clearEngineEnvs(t)
	for _, k := range []string{
		"TELEGRAM_BOT_TOKEN", "DISCORD_BOT_TOKEN",
		"SLACK_BOT_TOKEN", "SLACK_APP_TOKEN", "SLACK_ALLOWED_USER_IDS", "SLACK_ADMIN_USER_IDS", "SLACK_ALLOWED_GROUP_IDS",
		"FEISHU_APP_ID", "FEISHU_APP_SECRET", "FEISHU_BASE_URL", "FEISHU_ALLOWED_USER_IDS", "FEISHU_ADMIN_USER_IDS", "FEISHU_ALLOWED_GROUP_IDS",
		"DINGTALK_CLIENT_ID", "DINGTALK_APP_KEY", "DINGTALK_CLIENT_SECRET", "DINGTALK_APP_SECRET", "DINGTALK_ROBOT_CODE", "DINGTALK_ALLOWED_USER_IDS", "DINGTALK_ADMIN_USER_IDS", "DINGTALK_ALLOWED_GROUP_IDS",
	} {
		t.Setenv(k, "")
	}

	// Half-configured credentials fail closed.
	t.Setenv("SLACK_BOT_TOKEN", "xoxb-placeholder")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when SLACK_APP_TOKEN is missing")
	}
	t.Setenv("SLACK_APP_TOKEN", "xapp-placeholder")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when SLACK_ALLOWED_USER_IDS is missing")
	}

	// Multi-user whitelist is rejected for AI terms compliance.
	t.Setenv("SLACK_ALLOWED_USER_IDS", "U01ABC,U02DEF")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when SLACK_ALLOWED_USER_IDS lists multiple users")
	}

	t.Setenv("SLACK_ALLOWED_USER_IDS", "U01ABC")
	t.Setenv("SLACK_ADMIN_USER_IDS", "U01ABC")
	t.Setenv("SLACK_ALLOWED_GROUP_IDS", "C01CHAN,C02CHAN")
	t.Setenv("FEISHU_APP_ID", "cli_placeholder")
	t.Setenv("FEISHU_APP_SECRET", "feishu_secret_placeholder")
	t.Setenv("FEISHU_BASE_URL", "https://open.larksuite.com/")
	t.Setenv("FEISHU_ALLOWED_USER_IDS", "ou_12345")
	t.Setenv("FEISHU_ALLOWED_GROUP_IDS", "oc_group1")
	t.Setenv("DINGTALK_APP_KEY", "ding_key_placeholder")
	t.Setenv("DINGTALK_APP_SECRET", "ding_secret_placeholder")
	t.Setenv("DINGTALK_ALLOWED_USER_IDS", "$:LWCP_v1:$abc")
	t.Setenv("DINGTALK_ALLOWED_GROUP_IDS", "cidGroup123==")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SlackBotToken != "xoxb-placeholder" || cfg.SlackAppToken != "xapp-placeholder" || len(cfg.SlackUsers) != 1 || len(cfg.SlackGroups) != 2 {
		t.Fatalf("unexpected Slack config: %#v", cfg)
	}
	if cfg.FeishuAppID != "cli_placeholder" || cfg.FeishuBaseURL != "https://open.larksuite.com" || len(cfg.FeishuUsers) != 1 {
		t.Fatalf("unexpected Feishu config: %#v", cfg)
	}
	if cfg.DingTalkClientID != "ding_key_placeholder" || cfg.DingTalkRobotCode != "ding_key_placeholder" || len(cfg.DingTalkUsers) != 1 {
		t.Fatalf("unexpected DingTalk config: %#v", cfg)
	}
}

func TestLoadEngineRoutingAndLegacyEnvCompat(t *testing.T) {
	clearEngineEnvs(t)
	t.Setenv("TELEGRAM_BOT_TOKEN", "placeholder-tg")
	t.Setenv("DISCORD_BOT_TOKEN", "")
	t.Setenv("ALLOWED_USER_IDS", "")
	t.Setenv("ALLOWED_USER_ID", "12345")
	t.Setenv("DEFAULT_MODEL", "")

	// Default -> grok (empty DEFAULT_MODEL triggers AutoDefaultModel with fallback)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Engine != "grok" || cfg.DefaultModel != "grok-4.7" || !cfg.AutoDefaultModel || cfg.EngineBin != "grok" || cfg.EnvFile != "/etc/agent-bot/grok.env" {
		t.Fatalf("unexpected default grok config: %#v", cfg)
	}

	// Auto-detect codex from legacy CODEX_* env vars (pinned model -> AutoDefaultModel=false)
	t.Setenv("CODEX_MODEL", "o3")
	t.Setenv("CODEX_MODELS", "gpt-5.4, o3, gpt-5.4")
	t.Setenv("CODEX_TIMEOUT_MS", "180000")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Engine != "codex" || cfg.DefaultModel != "o3" || cfg.AutoDefaultModel || cfg.EngineBin != "codex" || cfg.EnvFile != "/etc/agent-bot/codex.env" {
		t.Fatalf("unexpected codex config: %#v", cfg)
	}
	if len(cfg.CandidateModels) != 2 || cfg.CandidateModels[0] != "gpt-5.4" || cfg.CandidateModels[1] != "o3" {
		t.Fatalf("CandidateModels=%#v", cfg.CandidateModels)
	}
	if cfg.EngineTimeout != 3*time.Minute {
		t.Fatalf("EngineTimeout=%v", cfg.EngineTimeout)
	}

	// Auto-detect antigravity from AGY_* env vars and explicit BOT_ENGINE=agy alias.
	clearEngineEnvs(t)
	t.Setenv("AGY_MODEL", "gemini-4-neon-high")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Engine != "antigravity" || cfg.DefaultModel != "gemini-4-neon-high" || cfg.EngineBin != "agy" || cfg.EnvFile != "/etc/agent-bot/antigravity.env" {
		t.Fatalf("unexpected auto-detected antigravity config: %#v", cfg)
	}
	clearEngineEnvs(t)
	t.Setenv("BOT_ENGINE", "agy")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Engine != "antigravity" || cfg.DefaultModel != defaultAntigravityModel || cfg.EngineBin != "agy" {
		t.Fatalf("unexpected agy alias config: %#v", cfg)
	}

	// Auto-detect opencode from OPENCODE_* env vars and explicit BOT_ENGINE=oc alias.
	clearEngineEnvs(t)
	t.Setenv("OPENCODE_MODEL", "deepseek/deepseek-chat")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Engine != "opencode" || cfg.DefaultModel != "deepseek/deepseek-chat" || cfg.EngineBin != "opencode" || cfg.EnvFile != "/etc/agent-bot/opencode.env" {
		t.Fatalf("unexpected auto-detected opencode config: %#v", cfg)
	}
	clearEngineEnvs(t)
	t.Setenv("BOT_ENGINE", "oc")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Engine != "opencode" || cfg.DefaultModel != defaultOpenCodeModel || !cfg.AutoDefaultModel || cfg.EngineBin != "opencode" {
		t.Fatalf("unexpected oc alias config: %#v", cfg)
	}

	// Explicit invalid BOT_ENGINE rejected
	t.Setenv("BOT_ENGINE", "unknown-engine")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for invalid BOT_ENGINE")
	}
}

func TestLoadDiscordStripsBotPrefixAndSingleOwnerEnforcement(t *testing.T) {
	clearEngineEnvs(t)
	t.Setenv("BOT_ENGINE", "grok")
	t.Setenv("TELEGRAM_BOT_TOKEN", "placeholder-tg")
	t.Setenv("ALLOWED_USER_IDS", "10,20")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when ALLOWED_USER_IDS lists multiple users")
	}

	t.Setenv("ALLOWED_USER_IDS", "10")
	t.Setenv("ADMIN_USER_IDS", "10")
	t.Setenv("DISCORD_BOT_TOKEN", "Bot abc.def")
	t.Setenv("DISCORD_ALLOWED_USER_IDS", "100")
	t.Setenv("DISCORD_ADMIN_USER_IDS", "")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DiscordToken != "abc.def" {
		t.Fatalf("%q", cfg.DiscordToken)
	}
	if _, ok := cfg.TelegramAdmins["10"]; !ok || len(cfg.TelegramAdmins) != 1 {
		t.Fatalf("TelegramAdmins=%#v", cfg.TelegramAdmins)
	}
	if _, ok := cfg.DiscordAdmins["100"]; !ok || len(cfg.DiscordAdmins) != 1 {
		t.Fatalf("DiscordAdmins=%#v", cfg.DiscordAdmins)
	}

	t.Setenv("ADMIN_USER_IDS", "20")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when ADMIN_USER_IDS differs from owner ID")
	}

	t.Setenv("ADMIN_USER_IDS", "not-a-number")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for invalid ADMIN_USER_IDS")
	}
}

func TestLoadEnvFileAndUserProfile(t *testing.T) {
	clearEngineEnvs(t)
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envPath, []byte("DEFAULT_MODEL=gpt-5.4-mini\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BOT_ENV_FILE", "")
	t.Setenv("DEFAULT_MODEL", "")
	loaded := LoadEnvFile("", filepath.Join(dir, "missing.env"), envPath)
	if loaded != envPath || os.Getenv("BOT_ENV_FILE") != envPath || os.Getenv("DEFAULT_MODEL") != "gpt-5.4-mini" {
		t.Fatalf("loaded=%q BOT_ENV_FILE=%q DEFAULT_MODEL=%q", loaded, os.Getenv("BOT_ENV_FILE"), os.Getenv("DEFAULT_MODEL"))
	}

	home := t.TempDir()
	profile := strings.Join([]string{
		`# user profile`,
		`export MCP_EXAMPLE_VAR="placeholder-mcp-a"`,
		`export MCP_LITERAL_VAR='placeholder$literal'`,
		`UNEXPORTED_MCP_VAR=plain_val # inline comment`,
		`export EXISTING_BOT_VAR="from_profile"`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(home, ".bash_profile"), []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MCP_EXAMPLE_VAR", "")
	t.Setenv("MCP_LITERAL_VAR", "")
	t.Setenv("UNEXPORTED_MCP_VAR", "")
	t.Setenv("EXISTING_BOT_VAR", "from_systemd")

	LoadUserProfile(home)

	if got := os.Getenv("MCP_EXAMPLE_VAR"); got != "placeholder-mcp-a" {
		t.Fatalf("MCP_EXAMPLE_VAR = %q", got)
	}
	if got := os.Getenv("MCP_LITERAL_VAR"); got != "placeholder$literal" {
		t.Fatalf("MCP_LITERAL_VAR = %q", got)
	}
	if got := os.Getenv("UNEXPORTED_MCP_VAR"); got != "plain_val" {
		t.Fatalf("UNEXPORTED_MCP_VAR = %q", got)
	}
	if got := os.Getenv("EXISTING_BOT_VAR"); got != "from_systemd" {
		t.Fatalf("EXISTING_BOT_VAR overwritten: %q", got)
	}
}

func TestLoadAutoUpgradeAndTaskSettings(t *testing.T) {
	clearEngineEnvs(t)
	t.Setenv("TELEGRAM_BOT_TOKEN", "placeholder-tg")
	t.Setenv("DISCORD_BOT_TOKEN", "")
	t.Setenv("ALLOWED_USER_IDS", "1")
	t.Setenv("AUTO_UPGRADE", "")
	t.Setenv("AUTO_UPGRADE_TIME", "")
	t.Setenv("UPGRADE_REPO", "")
	t.Setenv("NPM_BIN", "")
	t.Setenv("ENGINE_MAX_TURNS", "0")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AutoUpgrade || cfg.AutoUpgradeTime != "04:30" || cfg.UpgradeRepo != "rshun/agent-bot" || cfg.NPMBin != "npm" || cfg.EngineMaxTurns != -1 || cfg.EngineTimeout != 45*time.Minute || cfg.EngineIdleTimeout != 10*time.Minute {
		t.Fatalf("unexpected defaults: %#v", cfg)
	}

	t.Setenv("ENGINE_IDLE_TIMEOUT", "0s")
	cfgZeroIdle, err := Load()
	if err != nil || cfgZeroIdle.EngineIdleTimeout != 0 {
		t.Fatalf("ENGINE_IDLE_TIMEOUT=0s got %#v, err=%v", cfgZeroIdle, err)
	}
	t.Setenv("ENGINE_IDLE_TIMEOUT", "-1m")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for negative ENGINE_IDLE_TIMEOUT")
	}
	t.Setenv("ENGINE_IDLE_TIMEOUT", "")

	t.Setenv("AUTO_UPGRADE", "true")
	t.Setenv("AUTO_UPGRADE_TIME", "5:05")
	t.Setenv("UPGRADE_REPO", "example/agent-bot")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AutoUpgrade || cfg.AutoUpgradeTime != "05:05" || cfg.UpgradeRepo != "example/agent-bot" {
		t.Fatalf("unexpected custom upgrade config: %#v", cfg)
	}

	for _, bad := range []struct{ env, val string }{
		{"AUTO_UPGRADE", "not-a-bool"},
		{"AUTO_UPGRADE_TIME", "25:00"},
		{"AUTO_UPGRADE_TIME", "0430"},
		{"ENGINE_MAX_TURNS", "-1"},
	} {
		t.Run(bad.env+"="+bad.val, func(t *testing.T) {
			t.Setenv(bad.env, bad.val)
			if _, err := Load(); err == nil {
				t.Fatalf("expected error for %s=%q", bad.env, bad.val)
			}
		})
	}
}

func TestLoadGroupAndSTTSettings(t *testing.T) {
	clearEngineEnvs(t)
	t.Setenv("TELEGRAM_BOT_TOKEN", "placeholder-tg")
	t.Setenv("DISCORD_BOT_TOKEN", "placeholder-dc")
	t.Setenv("ALLOWED_USER_IDS", "1")
	t.Setenv("DISCORD_ALLOWED_USER_IDS", "2")
	t.Setenv("ALLOWED_GROUP_IDS", "-100123456, -98765")
	t.Setenv("DISCORD_ALLOWED_GROUP_IDS", "1122334455")
	t.Setenv("GROUP_BUS_DIR", "/var/lib/agent-bot-group")
	t.Setenv("GROUP_MAX_TURNS", "6")
	t.Setenv("GROUP_MODE", "")
	t.Setenv("GROUP_TRAINING_OPT_OUT", "true")
	t.Setenv("STT_API_KEY", "placeholder-stt-key")
	t.Setenv("STT_MODEL", "whisper-large-v3-turbo")
	t.Setenv("TTS_API_KEY", "placeholder-tts-key")
	t.Setenv("TTS_MODEL", "tts-1")
	t.Setenv("TTS_VOICE", "nova")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := cfg.TelegramGroups["-100123456"]; !ok {
		t.Fatalf("missing negative Telegram group ID: %#v", cfg.TelegramGroups)
	}
	if !cfg.DiscordEnableGroups || cfg.GroupMaxTurns != 6 || cfg.GroupMode != "mention" || !cfg.GroupTrainingOptOut || cfg.STTAPIKey != "placeholder-stt-key" || cfg.TTSAPIKey != "placeholder-tts-key" || cfg.TTSVoice != "nova" {
		t.Fatalf("unexpected group/STT/TTS config: %#v", cfg)
	}

	t.Setenv("GROUP_MODE", "roundtable")
	coercedCfg, err := Load()
	if err != nil {
		t.Fatalf("expected legacy GROUP_MODE=roundtable to coerce cleanly for smooth upgrades, got: %v", err)
	}
	if coercedCfg.GroupMode != "mention" {
		t.Fatalf("expected legacy GROUP_MODE=roundtable to coerce to mention, got %q", coercedCfg.GroupMode)
	}

	t.Setenv("GROUP_MODE", "invalid-mode")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when GROUP_MODE=invalid-mode")
	}
}

func TestLoadAutoLatestModelSettings(t *testing.T) {
	clearEngineEnvs(t)
	t.Setenv("TELEGRAM_BOT_TOKEN", "placeholder-tg")
	t.Setenv("DISCORD_BOT_TOKEN", "")
	t.Setenv("ALLOWED_USER_IDS", "1")

	cases := []struct {
		name     string
		envs     map[string]string
		wantEng  string
		wantMdl  string
		wantAuto bool
	}{
		{
			name:     "codex DEFAULT_MODEL=auto",
			envs:     map[string]string{"BOT_ENGINE": "codex", "DEFAULT_MODEL": "auto"},
			wantEng:  "codex",
			wantMdl:  defaultCodexModel,
			wantAuto: true,
		},
		{
			name:     "antigravity DEFAULT_MODEL=LATEST",
			envs:     map[string]string{"BOT_ENGINE": "antigravity", "DEFAULT_MODEL": "LATEST"},
			wantEng:  "antigravity",
			wantMdl:  defaultAntigravityModel,
			wantAuto: true,
		},
		{
			name:     "legacy CODEX_MODEL=latest routes to codex and enables auto",
			envs:     map[string]string{"BOT_ENGINE": "", "DEFAULT_MODEL": "", "CODEX_MODEL": "latest"},
			wantEng:  "codex",
			wantMdl:  defaultCodexModel,
			wantAuto: true,
		},
		{
			name:     "legacy AGY_MODEL=auto routes to antigravity and enables auto",
			envs:     map[string]string{"BOT_ENGINE": "", "DEFAULT_MODEL": "", "CODEX_MODEL": "", "AGY_MODEL": "auto"},
			wantEng:  "antigravity",
			wantMdl:  defaultAntigravityModel,
			wantAuto: true,
		},
		{
			name:     "grok pinned model disables auto",
			envs:     map[string]string{"BOT_ENGINE": "grok", "DEFAULT_MODEL": "grok-4.6", "AGY_MODEL": ""},
			wantEng:  "grok",
			wantMdl:  "grok-4.6",
			wantAuto: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEngineEnvs(t)
			t.Setenv("DEFAULT_MODEL", "")
			for k, v := range tc.envs {
				t.Setenv(k, v)
			}
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Engine != tc.wantEng || cfg.DefaultModel != tc.wantMdl || cfg.AutoDefaultModel != tc.wantAuto {
				t.Fatalf("got Engine=%q DefaultModel=%q AutoDefaultModel=%v; want %q / %q / %v",
					cfg.Engine, cfg.DefaultModel, cfg.AutoDefaultModel, tc.wantEng, tc.wantMdl, tc.wantAuto)
			}
		})
	}
}

func TestLoadAllowTaskAISetting(t *testing.T) {
	clearEngineEnvs(t)
	t.Setenv("TELEGRAM_BOT_TOKEN", "placeholder-tg")
	t.Setenv("DISCORD_BOT_TOKEN", "")
	t.Setenv("ALLOWED_USER_IDS", "1")

	t.Setenv("ALLOW_TASK_AI", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if cfg.AllowTaskAI {
		t.Fatalf("expected AllowTaskAI to default to false")
	}

	t.Setenv("ALLOW_TASK_AI", "true")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load true: %v", err)
	}
	if !cfg.AllowTaskAI {
		t.Fatalf("expected AllowTaskAI=true")
	}

	t.Setenv("ALLOW_TASK_AI", "not-a-bool")
	if _, err := Load(); err == nil {
		t.Fatalf("expected error for invalid ALLOW_TASK_AI")
	}
}
