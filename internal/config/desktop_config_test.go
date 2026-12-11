package config

import "testing"

func TestLoadDesktopOnlyConfig(t *testing.T) {
	for _, k := range []string{
		"TELEGRAM_BOT_TOKEN", "DISCORD_BOT_TOKEN", "SLACK_BOT_TOKEN", "SLACK_APP_TOKEN",
		"FEISHU_APP_ID", "FEISHU_APP_SECRET", "DINGTALK_CLIENT_ID", "DINGTALK_CLIENT_SECRET",
		"DESKTOP_LISTEN", "DESKTOP_TOKEN", "DESKTOP_ALLOWED_USER_IDS", "DESKTOP_USER_ID",
		"DESKTOP_BOT_NAME", "DESKTOP_BOT_HANDLE", "BOT_ENGINE",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("BOT_ENGINE", "codex")
	t.Setenv("DESKTOP_LISTEN", "127.0.0.1:18791")
	t.Setenv("DESKTOP_TOKEN", "local-test-token")
	t.Setenv("DESKTOP_BOT_NAME", "Codex Local")
	t.Setenv("DESKTOP_BOT_HANDLE", "@codex")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load desktop-only config failed: %v", err)
	}
	if cfg.DesktopListen != "127.0.0.1:18791" || cfg.DesktopToken != "local-test-token" {
		t.Fatalf("unexpected desktop listen/token: %+v", cfg)
	}
	if cfg.DesktopBotName != "Codex Local" || cfg.DesktopBotHandle != "codex" {
		t.Fatalf("unexpected desktop name/handle: %q / %q", cfg.DesktopBotName, cfg.DesktopBotHandle)
	}
	if _, ok := cfg.DesktopUsers["local-user"]; !ok {
		t.Fatalf("expected default local-user in DesktopUsers, got %+v", cfg.DesktopUsers)
	}
}

func TestLoadDesktopMissingTokenFails(t *testing.T) {
	for _, k := range []string{
		"TELEGRAM_BOT_TOKEN", "DISCORD_BOT_TOKEN", "SLACK_BOT_TOKEN", "SLACK_APP_TOKEN",
		"FEISHU_APP_ID", "FEISHU_APP_SECRET", "DINGTALK_CLIENT_ID", "DINGTALK_CLIENT_SECRET",
		"DESKTOP_LISTEN", "DESKTOP_TOKEN",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("DESKTOP_LISTEN", "127.0.0.1:18791")
	if _, err := Load(); err == nil {
		t.Fatalf("expected error when DESKTOP_LISTEN is set without DESKTOP_TOKEN")
	}
}
