package config

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	defaultGrokModel        = "grok-4.7"
	defaultCodexModel       = "gpt-5.4"
	defaultAntigravityModel = "gemini-4-hydrogen-medium"
	defaultOpenCodeModel    = "openai/gpt-5.4"
	defaultUpgradeRepo      = "rshun/agent-bot"
)

// Config is the process configuration. Secrets come from the environment,
// which systemd loads from /etc/agent-bot/%i.env.
type Config struct {
	// Engine selects the CLI backend: "grok", "codex", "antigravity", or "opencode".
	Engine               string
	TelegramToken        string
	DiscordToken         string
	SlackBotToken        string
	SlackAppToken        string
	FeishuAppID          string
	FeishuAppSecret      string
	FeishuBaseURL        string
	DingTalkClientID     string
	DingTalkClientSecret string
	DingTalkRobotCode    string
	DesktopListen        string
	DesktopToken         string
	DesktopOrigins       []string
	DesktopBotName       string
	DesktopBotHandle     string
	TelegramUsers        map[string]struct{}
	DiscordUsers         map[string]struct{}
	SlackUsers           map[string]struct{}
	FeishuUsers          map[string]struct{}
	DingTalkUsers        map[string]struct{}
	DesktopUsers         map[string]struct{}
	TelegramAdmins       map[string]struct{}
	DiscordAdmins        map[string]struct{}
	SlackAdmins          map[string]struct{}
	FeishuAdmins         map[string]struct{}
	DingTalkAdmins       map[string]struct{}
	DesktopAdmins        map[string]struct{}
	DataDir              string
	DefaultModel         string
	AutoDefaultModel     bool
	CandidateModels      []string
	EngineBin            string
	EngineHome           string
	AuthPath             string
	EngineTimeout        time.Duration
	EngineIdleTimeout    time.Duration
	EngineMaxTurns       int
	QueueLimit           int
	WebSearch            bool
	LinkPrefetch         bool
	AllowShell           bool
	ShowProgress         bool
	EnvFile              string
	// Location is the time zone for scheduled tasks and daily auto-upgrades.
	Location        *time.Location
	TaskLimit       int
	TaskMinInterval time.Duration
	// ScriptDirs are the only directories whose scripts may be bound to /task script tasks.
	ScriptDirs []string
	// ScriptTimeout bounds one script task run.
	ScriptTimeout time.Duration
	// AllowTaskAI enables opt-in minimal single-turn AI model calls in scheduled tasks (/task ai).
	AllowTaskAI bool
	// AutoUpgrade enables daily background checks and upgrades for agent-bot and its CLI.
	AutoUpgrade bool
	// AutoUpgradeTime is the daily HH:MM check time in Location (defaults to "04:30").
	AutoUpgradeTime string
	// UpgradeRepo is the GitHub owner/repo for agent-bot releases (defaults to "rshun/agent-bot").
	UpgradeRepo string
	// NPMBin is the npm executable used to check and upgrade @openai/codex when Engine == "codex".
	NPMBin string
	// STT* configures optional OpenAI-compatible speech-to-text (e.g. Groq or OpenAI Whisper) for inbound voice messages.
	STTAPIKey   string
	STTBaseURL  string
	STTModel    string
	STTLanguage string
	// TTS* configures optional OpenAI-compatible text-to-speech (/v1/audio/speech) for outbound voice synthesis.
	TTSAPIKey  string
	TTSBaseURL string
	TTSModel   string
	TTSVoice   string
	// Group* configures human-directed multi-agent group chats and the shared local SQLite WAL group bus.
	GroupBusDir         string
	TelegramGroups      map[string]struct{}
	DiscordGroups       map[string]struct{}
	SlackGroups         map[string]struct{}
	FeishuGroups        map[string]struct{}
	DingTalkGroups      map[string]struct{}
	DiscordEnableGroups bool
	GroupMaxTurns       int
	GroupMode           string
	GroupTrainingOptOut bool
	Version             string
}

func resolveEngine() (string, error) {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("BOT_ENGINE")))
	switch raw {
	case "grok", "codex":
		return raw, nil
	case "antigravity", "agy":
		return "antigravity", nil
	case "opencode", "oc":
		return "opencode", nil
	case "":
		if firstNonEmptyEnv("CODEX_BIN", "CODEX_MODEL", "CODEX_MODELS", "CODEX_HOME", "CODEX_AUTH_PATH") != "" {
			return "codex", nil
		}
		if firstNonEmptyEnv("AGY_BIN", "AGY_MODEL", "AGY_MODELS", "AGY_HOME", "AGY_AUTH_PATH", "ANTIGRAVITY_BIN", "ANTIGRAVITY_MODEL", "ANTIGRAVITY_MODELS", "ANTIGRAVITY_HOME", "ANTIGRAVITY_AUTH_PATH") != "" {
			return "antigravity", nil
		}
		if firstNonEmptyEnv("OPENCODE_BIN", "OPENCODE_MODEL", "OPENCODE_MODELS", "OPENCODE_HOME", "OPENCODE_AUTH_PATH") != "" {
			return "opencode", nil
		}
		if firstNonEmptyEnv("GROK_BIN", "GROK_MODEL", "GROK_MODELS", "GROK_HOME", "GROK_AUTH_PATH") != "" {
			return "grok", nil
		}
		if strings.EqualFold(strings.TrimSpace(os.Getenv("USER")), "codex") || strings.EqualFold(strings.TrimSpace(os.Getenv("LOGNAME")), "codex") {
			return "codex", nil
		}
		if user := strings.ToLower(strings.TrimSpace(os.Getenv("USER"))); user == "antigravity" || user == "agy" {
			return "antigravity", nil
		}
		if logname := strings.ToLower(strings.TrimSpace(os.Getenv("LOGNAME"))); logname == "antigravity" || logname == "agy" {
			return "antigravity", nil
		}
		if user := strings.ToLower(strings.TrimSpace(os.Getenv("USER"))); user == "opencode" || user == "oc" {
			return "opencode", nil
		}
		if logname := strings.ToLower(strings.TrimSpace(os.Getenv("LOGNAME"))); logname == "opencode" || logname == "oc" {
			return "opencode", nil
		}
		return "grok", nil
	default:
		return "", fmt.Errorf("BOT_ENGINE must be \"grok\", \"codex\", \"antigravity\", or \"opencode\" (got %q)", raw)
	}
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func Load() (Config, error) {
	engineName, err := resolveEngine()
	if err != nil {
		return Config{}, err
	}

	token := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	discordToken := strings.TrimSpace(os.Getenv("DISCORD_BOT_TOKEN"))
	discordToken = strings.TrimPrefix(discordToken, "Bot ")

	slackBotToken := strings.TrimSpace(os.Getenv("SLACK_BOT_TOKEN"))
	slackAppToken := strings.TrimSpace(os.Getenv("SLACK_APP_TOKEN"))
	if (slackBotToken == "") != (slackAppToken == "") {
		return Config{}, fmt.Errorf("SLACK_BOT_TOKEN and SLACK_APP_TOKEN must both be set when enabling Slack Socket Mode")
	}

	feishuAppID := strings.TrimSpace(os.Getenv("FEISHU_APP_ID"))
	feishuAppSecret := strings.TrimSpace(os.Getenv("FEISHU_APP_SECRET"))
	if (feishuAppID == "") != (feishuAppSecret == "") {
		return Config{}, fmt.Errorf("FEISHU_APP_ID and FEISHU_APP_SECRET must both be set when enabling Feishu")
	}
	feishuBaseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("FEISHU_BASE_URL")), "/")

	dingTalkClientID := firstNonEmptyEnv("DINGTALK_CLIENT_ID", "DINGTALK_APP_KEY")
	dingTalkClientSecret := firstNonEmptyEnv("DINGTALK_CLIENT_SECRET", "DINGTALK_APP_SECRET")
	if (dingTalkClientID == "") != (dingTalkClientSecret == "") {
		return Config{}, fmt.Errorf("DINGTALK_CLIENT_ID and DINGTALK_CLIENT_SECRET must both be set when enabling DingTalk")
	}
	dingTalkRobotCode := strings.TrimSpace(os.Getenv("DINGTALK_ROBOT_CODE"))
	if dingTalkClientID != "" && dingTalkRobotCode == "" {
		dingTalkRobotCode = dingTalkClientID
	}

	desktopListen := strings.TrimSpace(os.Getenv("DESKTOP_LISTEN"))
	desktopToken := strings.TrimSpace(os.Getenv("DESKTOP_TOKEN"))
	desktopOrigins := parseCSVList(os.Getenv("DESKTOP_ALLOWED_ORIGINS"))
	desktopBotName := strings.TrimSpace(os.Getenv("DESKTOP_BOT_NAME"))
	desktopBotHandle := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(os.Getenv("DESKTOP_BOT_HANDLE"))), "@")
	if (desktopListen == "") != (desktopToken == "") {
		return Config{}, fmt.Errorf("DESKTOP_LISTEN and DESKTOP_TOKEN must both be set when enabling Desktop channel")
	}

	if token == "" && discordToken == "" && slackBotToken == "" && feishuAppID == "" && dingTalkClientID == "" && desktopListen == "" {
		return Config{}, fmt.Errorf("at least one chat platform must be configured (TELEGRAM_BOT_TOKEN, DISCORD_BOT_TOKEN, SLACK_BOT_TOKEN+SLACK_APP_TOKEN, FEISHU_APP_ID+FEISHU_APP_SECRET, DINGTALK_CLIENT_ID+DINGTALK_CLIENT_SECRET, or DESKTOP_LISTEN+DESKTOP_TOKEN)")
	}

	var allowed map[string]struct{}
	var discordUsers map[string]struct{}
	var slackUsers map[string]struct{}
	var feishuUsers map[string]struct{}
	var dingTalkUsers map[string]struct{}
	var tgAdmins map[string]struct{}
	var discordAdmins map[string]struct{}
	var slackAdmins map[string]struct{}
	var feishuAdmins map[string]struct{}
	var dingTalkAdmins map[string]struct{}
	var tgGroups map[string]struct{}
	var discordGroups map[string]struct{}
	var slackGroups map[string]struct{}
	var feishuGroups map[string]struct{}
	var dingTalkGroups map[string]struct{}
	var desktopUsers map[string]struct{}
	var desktopAdmins map[string]struct{}
	if token != "" {
		rawUsers := firstNonEmptyEnv("ALLOWED_USER_ID", "ALLOWED_USER_IDS")
		allowed, err = parseUsers(rawUsers, "ALLOWED_USER_ID", "Telegram")
		if err != nil {
			return Config{}, err
		}
		tgAdmins, err = parseOptionalUsers(os.Getenv("ADMIN_USER_IDS"), "ADMIN_USER_IDS", "Telegram")
		if err != nil {
			return Config{}, err
		}
		tgAdmins, err = validateSingleOwnerAdmin(allowed, tgAdmins, "ADMIN_USER_IDS")
		if err != nil {
			return Config{}, err
		}
		tgGroups, err = parseOptionalGroupIDs(os.Getenv("ALLOWED_GROUP_IDS"), "ALLOWED_GROUP_IDS", "Telegram")
		if err != nil {
			return Config{}, err
		}
	}
	if discordToken != "" {
		rawUsers := firstNonEmptyEnv("DISCORD_ALLOWED_USER_ID", "DISCORD_ALLOWED_USER_IDS")
		discordUsers, err = parseUsers(rawUsers, "DISCORD_ALLOWED_USER_ID", "Discord")
		if err != nil {
			return Config{}, err
		}
		discordAdmins, err = parseOptionalUsers(os.Getenv("DISCORD_ADMIN_USER_IDS"), "DISCORD_ADMIN_USER_IDS", "Discord")
		if err != nil {
			return Config{}, err
		}
		discordAdmins, err = validateSingleOwnerAdmin(discordUsers, discordAdmins, "DISCORD_ADMIN_USER_IDS")
		if err != nil {
			return Config{}, err
		}
		discordGroups, err = parseOptionalGroupIDs(os.Getenv("DISCORD_ALLOWED_GROUP_IDS"), "DISCORD_ALLOWED_GROUP_IDS", "Discord")
		if err != nil {
			return Config{}, err
		}
	}
	if slackBotToken != "" {
		rawUsers := firstNonEmptyEnv("SLACK_ALLOWED_USER_ID", "SLACK_ALLOWED_USER_IDS")
		slackUsers, err = parseStringIDs(rawUsers, "SLACK_ALLOWED_USER_ID", "Slack")
		if err != nil {
			return Config{}, err
		}
		slackAdmins, err = parseOptionalStringIDs(os.Getenv("SLACK_ADMIN_USER_IDS"), "SLACK_ADMIN_USER_IDS", "Slack")
		if err != nil {
			return Config{}, err
		}
		slackAdmins, err = validateSingleOwnerAdmin(slackUsers, slackAdmins, "SLACK_ADMIN_USER_IDS")
		if err != nil {
			return Config{}, err
		}
		slackGroups, err = parseOptionalGroupStringIDs(os.Getenv("SLACK_ALLOWED_GROUP_IDS"), "SLACK_ALLOWED_GROUP_IDS", "Slack")
		if err != nil {
			return Config{}, err
		}
	}
	if feishuAppID != "" {
		rawUsers := firstNonEmptyEnv("FEISHU_ALLOWED_USER_ID", "FEISHU_ALLOWED_USER_IDS")
		feishuUsers, err = parseStringIDs(rawUsers, "FEISHU_ALLOWED_USER_ID", "Feishu")
		if err != nil {
			return Config{}, err
		}
		feishuAdmins, err = parseOptionalStringIDs(os.Getenv("FEISHU_ADMIN_USER_IDS"), "FEISHU_ADMIN_USER_IDS", "Feishu")
		if err != nil {
			return Config{}, err
		}
		feishuAdmins, err = validateSingleOwnerAdmin(feishuUsers, feishuAdmins, "FEISHU_ADMIN_USER_IDS")
		if err != nil {
			return Config{}, err
		}
		feishuGroups, err = parseOptionalGroupStringIDs(os.Getenv("FEISHU_ALLOWED_GROUP_IDS"), "FEISHU_ALLOWED_GROUP_IDS", "Feishu")
		if err != nil {
			return Config{}, err
		}
	}
	if dingTalkClientID != "" {
		rawUsers := firstNonEmptyEnv("DINGTALK_ALLOWED_USER_ID", "DINGTALK_ALLOWED_USER_IDS")
		dingTalkUsers, err = parseStringIDs(rawUsers, "DINGTALK_ALLOWED_USER_ID", "DingTalk")
		if err != nil {
			return Config{}, err
		}
		dingTalkAdmins, err = parseOptionalStringIDs(os.Getenv("DINGTALK_ADMIN_USER_IDS"), "DINGTALK_ADMIN_USER_IDS", "DingTalk")
		if err != nil {
			return Config{}, err
		}
		dingTalkAdmins, err = validateSingleOwnerAdmin(dingTalkUsers, dingTalkAdmins, "DINGTALK_ADMIN_USER_IDS")
		if err != nil {
			return Config{}, err
		}
		dingTalkGroups, err = parseOptionalGroupStringIDs(os.Getenv("DINGTALK_ALLOWED_GROUP_IDS"), "DINGTALK_ALLOWED_GROUP_IDS", "DingTalk")
		if err != nil {
			return Config{}, err
		}
	}
	if desktopListen != "" {
		rawUsers := firstNonEmptyEnv("DESKTOP_USER_ID", "DESKTOP_ALLOWED_USER_IDS")
		if rawUsers == "" {
			rawUsers = "local-user"
		}
		desktopUsers, err = parseStringIDs(rawUsers, "DESKTOP_USER_ID", "Desktop")
		if err != nil {
			return Config{}, err
		}
		desktopAdmins, err = parseOptionalStringIDs(os.Getenv("DESKTOP_ADMIN_USER_IDS"), "DESKTOP_ADMIN_USER_IDS", "Desktop")
		if err != nil {
			return Config{}, err
		}
		desktopAdmins, err = validateSingleOwnerAdmin(desktopUsers, desktopAdmins, "DESKTOP_ADMIN_USER_IDS")
		if err != nil {
			return Config{}, err
		}
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, fmt.Errorf("home directory: %w", err)
	}
	dataDir := strings.TrimSpace(os.Getenv("DATA_DIR"))
	if dataDir == "" {
		dataDir = "data"
	}

	timeout := 45 * time.Minute
	if raw := firstNonEmptyEnv("ENGINE_TIMEOUT", "GROK_TIMEOUT", "CODEX_TIMEOUT", "AGY_TIMEOUT", "ANTIGRAVITY_TIMEOUT", "OPENCODE_TIMEOUT"); raw != "" {
		timeout, err = time.ParseDuration(raw)
		if err != nil || timeout <= 0 {
			return Config{}, fmt.Errorf("ENGINE_TIMEOUT must be a positive duration such as 45m")
		}
	} else if rawMS := strings.TrimSpace(os.Getenv("CODEX_TIMEOUT_MS")); rawMS != "" {
		ms, msErr := strconv.Atoi(rawMS)
		if msErr != nil || ms < 1000 {
			return Config{}, fmt.Errorf("CODEX_TIMEOUT_MS must be an integer >= 1000")
		}
		timeout = time.Duration(ms) * time.Millisecond
	}

	idleTimeout := 10 * time.Minute
	if raw := firstNonEmptyEnv("ENGINE_IDLE_TIMEOUT", "GROK_IDLE_TIMEOUT", "CODEX_IDLE_TIMEOUT", "AGY_IDLE_TIMEOUT", "ANTIGRAVITY_IDLE_TIMEOUT", "OPENCODE_IDLE_TIMEOUT"); raw != "" {
		idleTimeout, err = time.ParseDuration(raw)
		if err != nil || idleTimeout < 0 {
			return Config{}, fmt.Errorf("ENGINE_IDLE_TIMEOUT must be a non-negative duration such as 10m (or 0 to disable)")
		}
	}

	maxTurns := 50
	if raw := firstNonEmptyEnv("ENGINE_MAX_TURNS", "GROK_MAX_TURNS", "CODEX_MAX_TURNS", "AGY_MAX_TURNS", "ANTIGRAVITY_MAX_TURNS", "OPENCODE_MAX_TURNS"); raw != "" {
		n, nErr := strconv.Atoi(raw)
		if nErr != nil || n < 0 {
			return Config{}, fmt.Errorf("ENGINE_MAX_TURNS must be a non-negative integer")
		}
		if n == 0 {
			maxTurns = -1
		} else {
			maxTurns = n
		}
	}

	queueLimit := 8
	if raw := strings.TrimSpace(os.Getenv("QUEUE_LIMIT")); raw != "" {
		queueLimit, err = strconv.Atoi(raw)
		if err != nil || queueLimit < 1 {
			return Config{}, fmt.Errorf("QUEUE_LIMIT must be a positive integer")
		}
	}
	webSearch := true
	if raw := strings.TrimSpace(os.Getenv("WEB_SEARCH")); raw != "" {
		webSearch, err = strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("WEB_SEARCH must be true or false")
		}
	}
	linkPrefetch := true
	if raw := strings.TrimSpace(os.Getenv("LINK_PREFETCH")); raw != "" {
		linkPrefetch, err = strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("LINK_PREFETCH must be true or false")
		}
	}
	allowShell := false
	if raw := strings.TrimSpace(os.Getenv("ALLOW_SHELL")); raw != "" {
		allowShell, err = strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("ALLOW_SHELL must be true or false")
		}
	}
	showProgress := false
	if raw := strings.TrimSpace(os.Getenv("SHOW_PROGRESS")); raw != "" {
		showProgress, err = strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("SHOW_PROGRESS must be true or false")
		}
	}

	envFile := strings.TrimSpace(os.Getenv("BOT_ENV_FILE"))
	if envFile == "" {
		envFile = fmt.Sprintf("/etc/agent-bot/%s.env", engineName)
	}
	location := time.Local
	if raw := strings.TrimSpace(os.Getenv("TIMEZONE")); raw != "" {
		location, err = time.LoadLocation(raw)
		if err != nil {
			return Config{}, fmt.Errorf("TIMEZONE: %w", err)
		}
	}
	taskLimit := 20
	if raw := strings.TrimSpace(os.Getenv("TASK_LIMIT")); raw != "" {
		taskLimit, err = strconv.Atoi(raw)
		if err != nil || taskLimit < 1 {
			return Config{}, fmt.Errorf("TASK_LIMIT must be a positive integer")
		}
	}
	minInterval := time.Hour
	if raw := strings.TrimSpace(os.Getenv("TASK_MIN_INTERVAL")); raw != "" {
		minInterval, err = time.ParseDuration(raw)
		if err != nil || minInterval <= 0 {
			return Config{}, fmt.Errorf("TASK_MIN_INTERVAL must be a positive duration such as 60m")
		}
	}

	var model, bin, engineHome, auth string
	var autoDefaultModel bool
	var models []string
	switch engineName {
	case "codex":
		rawModel := firstNonEmptyEnv("DEFAULT_MODEL", "CODEX_MODEL")
		if IsAutoModelSetting(rawModel) {
			autoDefaultModel = true
			model = defaultCodexModel
		} else {
			model = rawModel
		}
		models = parseCSVList(firstNonEmptyEnv("BOT_MODELS", "CODEX_MODELS"))
		bin = firstNonEmptyEnv("ENGINE_BIN", "CODEX_BIN")
		if bin == "" {
			bin = "codex"
		}
		engineHome = firstNonEmptyEnv("ENGINE_HOME", "CODEX_HOME")
		if engineHome == "" {
			engineHome = filepath.Join(home, ".codex")
		}
		auth = firstNonEmptyEnv("AUTH_PATH", "CODEX_AUTH_PATH")
		if auth == "" {
			auth = filepath.Join(engineHome, "auth.json")
		}
	case "antigravity":
		rawModel := firstNonEmptyEnv("DEFAULT_MODEL", "AGY_MODEL", "ANTIGRAVITY_MODEL")
		if IsAutoModelSetting(rawModel) {
			autoDefaultModel = true
			model = defaultAntigravityModel
		} else {
			model = rawModel
		}
		models = parseCSVList(firstNonEmptyEnv("BOT_MODELS", "AGY_MODELS", "ANTIGRAVITY_MODELS"))
		bin = firstNonEmptyEnv("ENGINE_BIN", "AGY_BIN", "ANTIGRAVITY_BIN")
		if bin == "" {
			bin = "agy"
		}
		engineHome = firstNonEmptyEnv("ENGINE_HOME", "AGY_HOME", "ANTIGRAVITY_HOME")
		if engineHome == "" {
			engineHome = filepath.Join(home, ".gemini", "antigravity-cli")
		}
		auth = firstNonEmptyEnv("AUTH_PATH", "AGY_AUTH_PATH", "ANTIGRAVITY_AUTH_PATH")
		if auth == "" {
			auth = filepath.Join(engineHome, "settings.json")
		}
	case "opencode":
		rawModel := firstNonEmptyEnv("DEFAULT_MODEL", "OPENCODE_MODEL")
		if IsAutoModelSetting(rawModel) {
			autoDefaultModel = true
			model = defaultOpenCodeModel
		} else {
			model = rawModel
		}
		models = parseCSVList(firstNonEmptyEnv("BOT_MODELS", "OPENCODE_MODELS"))
		bin = firstNonEmptyEnv("ENGINE_BIN", "OPENCODE_BIN")
		if bin == "" {
			bin = "opencode"
		}
		engineHome = firstNonEmptyEnv("ENGINE_HOME", "OPENCODE_HOME")
		if engineHome == "" {
			engineHome = filepath.Join(home, ".config", "opencode")
		}
		auth = firstNonEmptyEnv("AUTH_PATH", "OPENCODE_AUTH_PATH")
		if auth == "" {
			auth = filepath.Join(home, ".local", "share", "opencode", "auth.json")
		}
	default:
		rawModel := firstNonEmptyEnv("DEFAULT_MODEL", "GROK_MODEL")
		if IsAutoModelSetting(rawModel) {
			autoDefaultModel = true
			model = defaultGrokModel
		} else {
			model = rawModel
		}
		models = parseCSVList(firstNonEmptyEnv("BOT_MODELS", "GROK_MODELS"))
		bin = firstNonEmptyEnv("ENGINE_BIN", "GROK_BIN")
		if bin == "" {
			bin = "grok"
		}
		engineHome = firstNonEmptyEnv("ENGINE_HOME", "GROK_HOME")
		if engineHome == "" {
			engineHome = filepath.Join(home, ".grok")
		}
		auth = firstNonEmptyEnv("AUTH_PATH", "GROK_AUTH_PATH")
		if auth == "" {
			auth = filepath.Join(engineHome, "auth.json")
		}
	}

	scriptDirs := parseScriptDirs(os.Getenv("SCRIPT_DIRS"), home)
	scriptTimeout := 30 * time.Minute
	if raw := strings.TrimSpace(os.Getenv("SCRIPT_TIMEOUT")); raw != "" {
		scriptTimeout, err = time.ParseDuration(raw)
		if err != nil || scriptTimeout <= 0 {
			return Config{}, fmt.Errorf("SCRIPT_TIMEOUT must be a positive duration such as 30m")
		}
	}
	allowTaskAI := false
	if raw := strings.TrimSpace(os.Getenv("ALLOW_TASK_AI")); raw != "" {
		allowTaskAI, err = strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("ALLOW_TASK_AI must be true or false")
		}
	}

	autoUpgrade := false
	if raw := strings.TrimSpace(os.Getenv("AUTO_UPGRADE")); raw != "" {
		autoUpgrade, err = strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("AUTO_UPGRADE must be true or false")
		}
	}
	autoUpgradeTime := strings.TrimSpace(os.Getenv("AUTO_UPGRADE_TIME"))
	if autoUpgradeTime == "" {
		autoUpgradeTime = "04:30"
	} else {
		normTime, timeErr := normalizeClockHHMM(autoUpgradeTime)
		if timeErr != nil {
			return Config{}, fmt.Errorf("AUTO_UPGRADE_TIME: %w", timeErr)
		}
		autoUpgradeTime = normTime
	}
	upgradeRepo := strings.TrimSpace(os.Getenv("UPGRADE_REPO"))
	if upgradeRepo == "" {
		upgradeRepo = defaultUpgradeRepo
	}
	npmBin := strings.TrimSpace(os.Getenv("NPM_BIN"))
	if npmBin == "" {
		npmBin = "npm"
	}

	sttAPIKey := firstNonEmptyEnv("STT_API_KEY", "GROQ_API_KEY")
	sttBaseURL := strings.TrimSpace(os.Getenv("STT_BASE_URL"))
	sttModel := strings.TrimSpace(os.Getenv("STT_MODEL"))
	sttLang := strings.TrimSpace(os.Getenv("STT_LANG"))

	ttsAPIKey := strings.TrimSpace(os.Getenv("TTS_API_KEY"))
	ttsBaseURL := strings.TrimSpace(os.Getenv("TTS_BASE_URL"))
	ttsModel := strings.TrimSpace(os.Getenv("TTS_MODEL"))
	ttsVoice := strings.TrimSpace(os.Getenv("TTS_VOICE"))

	groupBusDir := strings.TrimSpace(os.Getenv("GROUP_BUS_DIR"))
	groupMaxTurns := 4
	if raw := strings.TrimSpace(os.Getenv("GROUP_MAX_TURNS")); raw != "" {
		groupMaxTurns, err = strconv.Atoi(raw)
		if err != nil || groupMaxTurns < 1 || groupMaxTurns > 12 {
			return Config{}, fmt.Errorf("GROUP_MAX_TURNS must be an integer between 1 and 12")
		}
	}
	groupMode := strings.ToLower(strings.TrimSpace(os.Getenv("GROUP_MODE")))
	switch groupMode {
	case "", "mention", "at":
		groupMode = "mention"
	case "roundtable":
		slog.Warn("GROUP_MODE=roundtable is deprecated for compliance; automatically coerced to mention")
		groupMode = "mention"
	default:
		return Config{}, fmt.Errorf("GROUP_MODE must be \"mention\" (got %q)", groupMode)
	}
	groupTrainingOptOut := false
	if raw := strings.TrimSpace(os.Getenv("GROUP_TRAINING_OPT_OUT")); raw != "" {
		groupTrainingOptOut, err = strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("GROUP_TRAINING_OPT_OUT must be true or false")
		}
	}
	discordEnableGroups := len(discordGroups) > 0 || groupBusDir != ""
	if raw := strings.TrimSpace(os.Getenv("DISCORD_ENABLE_GROUPS")); raw != "" {
		discordEnableGroups, err = strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("DISCORD_ENABLE_GROUPS must be true or false")
		}
	}

	return Config{
		Engine:               engineName,
		TelegramToken:        token,
		DiscordToken:         discordToken,
		SlackBotToken:        slackBotToken,
		SlackAppToken:        slackAppToken,
		FeishuAppID:          feishuAppID,
		FeishuAppSecret:      feishuAppSecret,
		FeishuBaseURL:        feishuBaseURL,
		DingTalkClientID:     dingTalkClientID,
		DingTalkClientSecret: dingTalkClientSecret,
		DingTalkRobotCode:    dingTalkRobotCode,
		DesktopListen:        desktopListen,
		DesktopToken:         desktopToken,
		DesktopOrigins:       desktopOrigins,
		DesktopBotName:       desktopBotName,
		DesktopBotHandle:     desktopBotHandle,
		TelegramUsers:        allowed,
		DiscordUsers:         discordUsers,
		SlackUsers:           slackUsers,
		FeishuUsers:          feishuUsers,
		DingTalkUsers:        dingTalkUsers,
		DesktopUsers:         desktopUsers,
		TelegramAdmins:       tgAdmins,
		DiscordAdmins:        discordAdmins,
		SlackAdmins:          slackAdmins,
		FeishuAdmins:         feishuAdmins,
		DingTalkAdmins:       dingTalkAdmins,
		DesktopAdmins:        desktopAdmins,
		DataDir:              dataDir,
		DefaultModel:         model,
		AutoDefaultModel:     autoDefaultModel,
		CandidateModels:      models,
		EngineBin:            bin,
		EngineHome:           engineHome,
		AuthPath:             auth,
		EngineTimeout:        timeout,
		EngineIdleTimeout:    idleTimeout,
		EngineMaxTurns:       maxTurns,
		QueueLimit:           queueLimit,
		WebSearch:            webSearch,
		LinkPrefetch:         linkPrefetch,
		AllowShell:           allowShell,
		ShowProgress:         showProgress,
		EnvFile:              envFile,
		Location:             location,
		TaskLimit:            taskLimit,
		TaskMinInterval:      minInterval,
		ScriptDirs:           scriptDirs,
		ScriptTimeout:        scriptTimeout,
		AllowTaskAI:          allowTaskAI,
		AutoUpgrade:          autoUpgrade,
		AutoUpgradeTime:      autoUpgradeTime,
		UpgradeRepo:          upgradeRepo,
		NPMBin:               npmBin,
		STTAPIKey:            sttAPIKey,
		STTBaseURL:           sttBaseURL,
		STTModel:             sttModel,
		STTLanguage:          sttLang,
		TTSAPIKey:            ttsAPIKey,
		TTSBaseURL:           ttsBaseURL,
		TTSModel:             ttsModel,
		TTSVoice:             ttsVoice,
		GroupBusDir:          groupBusDir,
		TelegramGroups:       tgGroups,
		DiscordGroups:        discordGroups,
		SlackGroups:          slackGroups,
		FeishuGroups:         feishuGroups,
		DingTalkGroups:       dingTalkGroups,
		DiscordEnableGroups:  discordEnableGroups,
		GroupMaxTurns:        groupMaxTurns,
		GroupMode:            groupMode,
		GroupTrainingOptOut:  groupTrainingOptOut,
	}, nil
}

// IsAutoModelSetting reports whether raw requests automatic discovery of the CLI's
// current default model (empty, "auto", or "latest", case-insensitive).
func IsAutoModelSetting(raw string) bool {
	v := strings.TrimSpace(raw)
	return v == "" || strings.EqualFold(v, "auto") || strings.EqualFold(v, "latest")
}

func normalizeClockHHMM(raw string) (string, error) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 2 {
		return "", fmt.Errorf("must be HH:MM (e.g. 04:30)")
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return "", fmt.Errorf("must be HH:MM between 00:00 and 23:59")
	}
	return fmt.Sprintf("%02d:%02d", h, m), nil
}

func parseCSVList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, part := range strings.Split(raw, ",") {
		item := strings.TrimSpace(part)
		if item != "" && !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	return out
}

// parseScriptDirs splits SCRIPT_DIRS (comma or OS path-list separated); it defaults to ~/bin.
func parseScriptDirs(raw, home string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{filepath.Join(home, "bin")}
	}
	var out []string
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == os.PathListSeparator
	}) {
		part = strings.TrimSpace(part)
		if part != "" && filepath.IsAbs(part) {
			out = append(out, filepath.Clean(part))
		}
	}
	return out
}

func parseOptionalUsers(raw, envName, platformName string) (map[string]struct{}, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	return parseUsers(raw, envName, platformName)
}

func parseOptionalGroupIDs(raw, envName, platformName string) (map[string]struct{}, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	out := make(map[string]struct{})
	for _, part := range strings.Split(raw, ",") {
		id := strings.TrimSpace(part)
		if id == "" {
			continue
		}
		check := strings.TrimPrefix(id, "-")
		if !digits(check) {
			return nil, fmt.Errorf("%s contains %q, which is not a numeric %s chat/channel id", envName, id, platformName)
		}
		out[id] = struct{}{}
	}
	return out, nil
}

func validateSingleOwnerAdmin(owner, admins map[string]struct{}, envName string) (map[string]struct{}, error) {
	if len(admins) == 0 {
		return owner, nil
	}
	for id := range admins {
		if _, ok := owner[id]; !ok {
			return nil, fmt.Errorf("%s must match the single configured owner user id", envName)
		}
	}
	return admins, nil
}

func parseUsers(raw, envName, platformName string) (map[string]struct{}, error) {
	out := make(map[string]struct{})
	for _, part := range strings.Split(raw, ",") {
		id := strings.TrimSpace(part)
		if id == "" {
			continue
		}
		if !digits(id) {
			return nil, fmt.Errorf("%s contains %q, which is not a numeric %s user id", envName, id, platformName)
		}
		out[id] = struct{}{}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s is required", envName)
	}
	if len(out) > 1 {
		return nil, fmt.Errorf("%s supports only a single owner %s user id (multi-user sharing is disabled for compliance)", envName, platformName)
	}
	return out, nil
}

func parseOptionalStringIDs(raw, envName, platformName string) (map[string]struct{}, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	return parseStringIDs(raw, envName, platformName)
}

func parseOptionalGroupStringIDs(raw, envName, platformName string) (map[string]struct{}, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	out := make(map[string]struct{})
	for _, part := range strings.Split(raw, ",") {
		id := strings.TrimSpace(part)
		if id == "" {
			continue
		}
		if !validPlatformStringID(id) {
			return nil, fmt.Errorf("%s contains %q, which is not a valid %s id", envName, id, platformName)
		}
		out[id] = struct{}{}
	}
	return out, nil
}

func parseStringIDs(raw, envName, platformName string) (map[string]struct{}, error) {
	out := make(map[string]struct{})
	for _, part := range strings.Split(raw, ",") {
		id := strings.TrimSpace(part)
		if id == "" {
			continue
		}
		if !validPlatformStringID(id) {
			return nil, fmt.Errorf("%s contains %q, which is not a valid %s id", envName, id, platformName)
		}
		out[id] = struct{}{}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s is required", envName)
	}
	if len(out) > 1 {
		return nil, fmt.Errorf("%s supports only a single owner %s id (multi-user sharing is disabled for compliance)", envName, platformName)
	}
	return out, nil
}

func validPlatformStringID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f || r == ',' {
			return false
		}
	}
	return true
}

func digits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// LoadEnvFile populates unset environment variables from the first readable KEY=VALUE file
// and returns the resolved path of the loaded file (or "" if none was readable).
func LoadEnvFile(paths ...string) string {
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, raw := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			k = strings.TrimSpace(k)
			v = strings.Trim(strings.TrimSpace(v), `"'`)
			if k != "" && os.Getenv(k) == "" {
				_ = os.Setenv(k, v)
			}
		}
		resolved := p
		if abs, absErr := filepath.Abs(p); absErr == nil {
			resolved = abs
		}
		if os.Getenv("BOT_ENV_FILE") == "" {
			_ = os.Setenv("BOT_ENV_FILE", resolved)
		}
		return resolved
	}
	return ""
}

var skipShellVars = map[string]bool{
	"_":                     true,
	"PWD":                   true,
	"OLDPWD":                true,
	"SHLVL":                 true,
	"BASH_EXECUTION_STRING": true,
}

// LoadUserProfile loads unset environment variables (such as MCP auth tokens)
// from ~/.bash_profile, ~/.bash_login, ~/.profile (and ~/.zprofile static exports),
// and ensures standard user/Homebrew bin directories are in PATH on Unix so
// systemd, cron, and launchd runs inherit the same CLI tools as an interactive login shell.
func LoadUserProfile(home string) {
	home = strings.TrimSpace(home)
	if home == "" {
		return
	}
	LoadShellProfiles(
		filepath.Join(home, ".bash_profile"),
		filepath.Join(home, ".bash_login"),
		filepath.Join(home, ".profile"),
	)
	loadProfileStatic(filepath.Join(home, ".zprofile"))
	if runtime.GOOS != "windows" {
		ensureUnixPath(home)
	}
}

func ensureUnixPath(home string) {
	cur := os.Getenv("PATH")
	seen := map[string]bool{}
	var parts []string
	for _, p := range strings.Split(cur, ":") {
		p = strings.TrimSpace(p)
		if p != "" && !seen[p] {
			seen[p] = true
			parts = append(parts, p)
		}
	}
	candidates := []string{
		filepath.Join(home, "bin"),
		filepath.Join(home, ".npm-global", "bin"),
		filepath.Join(home, ".local", "bin"),
		filepath.Join(home, ".bun", "bin"),
		"/opt/homebrew/bin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
	}
	changed := false
	for _, dir := range candidates {
		if seen[dir] {
			continue
		}
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			seen[dir] = true
			parts = append(parts, dir)
			changed = true
		}
	}
	if changed {
		_ = os.Setenv("PATH", strings.Join(parts, ":"))
	}
}

// LoadShellProfiles sources the given shell profile files via bash when available
// (supporting `source`, `$HOME`/`$PATH` expansion, and unexported assignments),
// and falls back to static line parsing. Existing env vars (except PATH) are kept.
func LoadShellProfiles(paths ...string) {
	var existing []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			existing = append(existing, p)
		}
	}
	if len(existing) == 0 {
		return
	}
	if runtime.GOOS != "windows" {
		if bashBin, err := exec.LookPath("bash"); err == nil {
			if loadViaBash(bashBin, existing) {
				return
			}
		}
	}
	for _, p := range existing {
		loadProfileStatic(p)
	}
}

func loadViaBash(bashBin string, files []string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	const script = `set -a; for f in "$@"; do [ -r "$f" ] && . "$f" >/dev/null 2>&1 || true; done; env -0`
	args := append([]string{"-c", script, "_"}, files...)
	out, err := exec.CommandContext(ctx, bashBin, args...).Output()
	if err != nil || len(out) == 0 {
		return false
	}
	for _, entry := range bytes.Split(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		k, v, ok := strings.Cut(string(entry), "=")
		if !ok || k == "" || skipShellVars[k] {
			continue
		}
		if k == "PATH" {
			if v != "" {
				_ = os.Setenv("PATH", v)
			}
			continue
		}
		if os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
	return true
}

func loadProfileStatic(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") || strings.HasPrefix(line, "export\t") {
			line = strings.TrimSpace(line[len("export"):])
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if !validEnvKey(k) {
			continue
		}
		val, expand := parseShellValue(strings.TrimSpace(v))
		if expand {
			val = os.ExpandEnv(val)
		}
		if k == "PATH" {
			if val != "" {
				_ = os.Setenv("PATH", val)
			}
			continue
		}
		if os.Getenv(k) == "" {
			_ = os.Setenv(k, val)
		}
	}
}

func validEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i, r := range k {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
}

func parseShellValue(s string) (val string, expand bool) {
	if len(s) >= 2 && s[0] == '\'' {
		if end := strings.IndexByte(s[1:], '\''); end >= 0 {
			return s[1 : 1+end], false
		}
	}
	if len(s) >= 2 && s[0] == '"' {
		if end := strings.IndexByte(s[1:], '"'); end >= 0 {
			return s[1 : 1+end], true
		}
	}
	if idx := strings.Index(s, " #"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s, true
}
