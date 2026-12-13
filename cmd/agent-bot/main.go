package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/rshun/agent-bot/internal/actions"
	"github.com/rshun/agent-bot/internal/config"
	"github.com/rshun/agent-bot/internal/core"
	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/engine/antigravity"
	"github.com/rshun/agent-bot/internal/engine/codex"
	"github.com/rshun/agent-bot/internal/engine/grok"
	"github.com/rshun/agent-bot/internal/engine/opencode"
	"github.com/rshun/agent-bot/internal/group"
	"github.com/rshun/agent-bot/internal/media"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/platform/desktop"
	"github.com/rshun/agent-bot/internal/platform/dingtalk"
	"github.com/rshun/agent-bot/internal/platform/discord"
	"github.com/rshun/agent-bot/internal/platform/feishu"
	"github.com/rshun/agent-bot/internal/platform/slack"
	"github.com/rshun/agent-bot/internal/platform/telegram"
	"github.com/rshun/agent-bot/internal/risk"
	"github.com/rshun/agent-bot/internal/sandbox"
	"github.com/rshun/agent-bot/internal/schedule"
	"github.com/rshun/agent-bot/internal/store"
	"github.com/rshun/agent-bot/internal/upgrade"
	"github.com/rshun/agent-bot/internal/winsetup"
)

var version = "dev"

func main() {
	initialEnv := os.Environ()
	exePaths := upgrade.SnapshotExecutable()

	inv, err := parseCLI(os.Args[1:])
	if err != nil {
		attachParentConsoleForCLI()
		fmt.Fprintln(os.Stderr, err.Error()+"\n\n"+cliUsage)
		os.Exit(2)
	}
	switch inv.Mode {
	case modeVersion:
		attachParentConsoleForCLI()
		fmt.Printf("agent-bot %s\n", version)
		return
	case modeHelp:
		attachParentConsoleForCLI()
		fmt.Println(cliUsage)
		return
	case modeSetup:
		if err := runSetupWizard(version); err != nil {
			attachParentConsoleForCLI()
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	case modeAutoStart:
		attachParentConsoleForCLI()
		if err := runAutoStartCLI(inv.AutoStartAction); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	case modePush:
		attachParentConsoleForCLI()
		if isPushHelp(inv.PushArgs) {
			fmt.Println(pushUsage)
			return
		}
	case modeMCPBridge:
		if err := actions.RunStdioBridge(context.Background(), os.Stdin, os.Stdout, inv.BridgeURL, os.Getenv(actions.TokenEnv), nil); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	case modeAGYHook:
		if err := antigravity.RunPreToolHookWithApproval(
			context.Background(),
			os.Stdin,
			os.Stdout,
			os.Getenv(antigravity.PolicyEnv),
			os.Getenv(actions.ApprovalURLEnv),
			os.Getenv(actions.TokenEnv),
		); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	case modeRiskShim:
		os.Exit(risk.RunShim(context.Background(), inv.ShimArgs, os.Stdin, os.Stdout, os.Stderr))
	}

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	var taskLogFile *os.File
	if inv.Mode == modeRunTask && inv.DataDir != "" {
		taskLogFile = attachTaskSchedulerLog(inv.DataDir)
		if taskLogFile != nil {
			defer taskLogFile.Close()
		}
	}
	if inv.EnvFile != "" {
		if resolved := config.LoadEnvFile(inv.EnvFile); resolved != "" {
			_ = os.Setenv("BOT_ENV_FILE", resolved)
		}
	}
	if inv.DataDir != "" {
		_ = os.Setenv("DATA_DIR", inv.DataDir)
	}

	exeDirs := executableDirs()
	var loadedEnv string
	if !hasAnyPlatformTokenEnv() {
		loadedEnv = config.LoadEnvFile(envCandidatePaths(os.Getenv("BOT_ENV_FILE"), exeDirs)...)
	}
	if inv.Mode == modeDaemon && !inv.ExplicitDaemon && isWindowsPlatform() && !hasAnyPlatformTokenEnv() {
		if err := runSetupWizard(version); err != nil {
			attachParentConsoleForCLI()
			slog.Error("setup wizard", "err", err)
			os.Exit(1)
		}
		return
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		config.LoadUserProfile(home)
	}
	var daemonLogFile *os.File
	earlyRawDataDir := strings.TrimSpace(inv.DataDir)
	if earlyRawDataDir == "" {
		if envDir := strings.TrimSpace(os.Getenv("DATA_DIR")); envDir != "" {
			earlyRawDataDir = envDir
		} else {
			earlyRawDataDir = resolveDataDir("data", loadedEnv, exeDirs)
		}
	}
	var earlyLogDir string
	if earlyAbsDir, absErr := filepath.Abs(earlyRawDataDir); absErr == nil {
		earlyLogDir = earlyAbsDir
		if inv.Mode == modeRunTask && taskLogFile == nil {
			taskLogFile = attachTaskSchedulerLog(earlyAbsDir)
			if taskLogFile != nil {
				defer taskLogFile.Close()
			}
		} else if inv.Mode == modeDaemon {
			daemonLogFile = attachDaemonLog(earlyAbsDir)
			if daemonLogFile != nil {
				defer daemonLogFile.Close()
			}
		}
	}
	cfg, err := config.Load()
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(1)
	}
	cfg.Version = version
	if inv.DataDir != "" {
		cfg.DataDir = inv.DataDir
	} else if os.Getenv("DATA_DIR") == "" {
		cfg.DataDir = resolveDataDir(cfg.DataDir, loadedEnv, exeDirs)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		slog.Error("home dir", "err", err)
		os.Exit(1)
	}
	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		slog.Error("data dir", "err", err)
		os.Exit(1)
	}
	if inv.Mode == modeRunTask && taskLogFile == nil {
		taskLogFile = attachTaskSchedulerLog(dataDir)
		if taskLogFile != nil {
			defer taskLogFile.Close()
		}
	} else if inv.Mode == modeDaemon && (daemonLogFile == nil || !strings.EqualFold(earlyLogDir, dataDir)) {
		if daemonLogFile != nil {
			_ = daemonLogFile.Close()
		}
		daemonLogFile = attachDaemonLog(dataDir)
		if daemonLogFile != nil {
			defer daemonLogFile.Close()
		}
	}
	activeEnvFile := resolveActiveEnvFile(loadedEnv, inv.EnvFile, cfg.EnvFile, exeDirs)
	if activeEnvFile != "" {
		cfg.EnvFile = activeEnvFile
	}
	engineHome := cfg.EngineHome
	if engineHome == "" {
		engineHome = filepath.Join(home, "."+cfg.Engine)
	}
	mediaDir := filepath.Join(dataDir, "media")
	policy := sandbox.Policy{
		Home:        home,
		EngineHome:  engineHome,
		DataDir:     dataDir,
		MediaDir:    mediaDir,
		GroupBusDir: cfg.GroupBusDir,
		EnvFile:     cfg.EnvFile,
		AuthPath:    cfg.AuthPath,
		BotBin:      exePaths.TargetPath,
	}
	if inv.Mode == modePush {
		var db *store.Store
		if fileExists(filepath.Join(cfg.DataDir, "bot.db")) {
			if opened, openErr := store.Open(cfg.DataDir, cfg.DefaultModel); openErr == nil {
				db = opened
				defer db.Close()
				syncConfiguredGroupChats(context.Background(), cfg, db)
			}
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := runPushCommand(ctx, cfg, db, policy, inv.PushArgs); err != nil {
			os.Exit(1)
		}
		return
	}

	isTaskRun := inv.Mode == modeRunTask
	workspaceName := "workspace"
	if isTaskRun {
		// Isolated workspace so one-shot cron runs do not overwrite the daemon's MCP port config.
		workspaceName = "task-workspace"
	}
	workspace := filepath.Join(cfg.DataDir, workspaceName)
	if err := os.MkdirAll(workspace, 0o750); err != nil {
		slog.Error("data dir", "err", err)
		os.Exit(1)
	}
	// Prompt files of turns with images live here only while the CLI runs; only the bot may read them.
	inbox := filepath.Join(cfg.DataDir, "inbox")
	if err := os.MkdirAll(inbox, 0o700); err != nil {
		slog.Error("inbox dir", "err", err)
		os.Exit(1)
	}
	if err := os.Chmod(inbox, 0o700); err != nil {
		slog.Warn("inbox dir mode", "err", err)
	}
	if err := os.MkdirAll(mediaDir, 0o750); err != nil {
		slog.Error("media dir", "err", err)
		os.Exit(1)
	}
	db, err := store.Open(cfg.DataDir, cfg.DefaultModel)
	if err != nil {
		slog.Error("store", "err", err)
		os.Exit(1)
	}
	defer db.Close()
	syncConfiguredGroupChats(context.Background(), cfg, db)

	sandboxManager := &sandbox.Manager{
		Path:          filepath.Join(engineHome, "sandbox.toml"),
		Enabled:       sandbox.Supported(),
		DenyAvailable: sandbox.BwrapAvailable,
		Policy:        policy,
	}

	botBin := exePaths.TargetPath
	if botBin == "" {
		botBin = exePaths.LaunchPath
	}
	var (
		eng            engine.Engine
		opencodeClient *opencode.Client
	)
	switch cfg.Engine {
	case "codex":
		eng = &codex.Client{
			Bin:          cfg.EngineBin,
			NPMBin:       cfg.NPMBin,
			Workspace:    workspace,
			AuthPath:     cfg.AuthPath,
			DefaultModel: cfg.DefaultModel,
			ModelsList:   cfg.CandidateModels,
			Timeout:      cfg.EngineTimeout,
			IdleTimeout:  cfg.EngineIdleTimeout,
			MaxTurns:     cfg.EngineMaxTurns,
			InboxDir:     inbox,
		}
	case "antigravity":
		eng = &antigravity.Client{
			Bin:          cfg.EngineBin,
			BotBin:       botBin,
			Workspace:    workspace,
			AuthPath:     cfg.AuthPath,
			DefaultModel: cfg.DefaultModel,
			ModelsList:   cfg.CandidateModels,
			MediaDir:     mediaDir,
			InboxDir:     inbox,
			DenyPaths:    policy.Deny(),
			Timeout:      cfg.EngineTimeout,
			IdleTimeout:  cfg.EngineIdleTimeout,
			MaxTurns:     cfg.EngineMaxTurns,
		}
	case "opencode":
		opencodeClient = &opencode.Client{
			Bin:          cfg.EngineBin,
			BotBin:       botBin,
			NPMBin:       cfg.NPMBin,
			Workspace:    workspace,
			EngineHome:   engineHome,
			AuthPath:     cfg.AuthPath,
			DefaultModel: cfg.DefaultModel,
			ModelsList:   cfg.CandidateModels,
			MediaDir:     mediaDir,
			InboxDir:     inbox,
			DenyPaths:    policy.Deny(),
			Timeout:      cfg.EngineTimeout,
			IdleTimeout:  cfg.EngineIdleTimeout,
			MaxTurns:     cfg.EngineMaxTurns,
		}
		eng = opencodeClient
	default:
		eng = &grok.Client{
			Bin:          cfg.EngineBin,
			Workspace:    workspace,
			AuthPath:     cfg.AuthPath,
			DefaultModel: cfg.DefaultModel,
			ModelsList:   cfg.CandidateModels,
			Timeout:      cfg.EngineTimeout,
			IdleTimeout:  cfg.EngineIdleTimeout,
			MaxTurns:     cfg.EngineMaxTurns,
			InboxDir:     inbox,
		}
	}
	if !isTaskRun {
		if mcpEng, ok := eng.(engine.MCPEngine); ok {
			mcpEng.ResetLeader(context.Background())
		}
		if persistedModel, ok := core.ApplyPersistedDefaultModel(context.Background(), eng, db); ok {
			cfg.DefaultModel = persistedModel
		} else if cfg.AutoDefaultModel {
			cfg.DefaultModel = core.ResolveStartupDefaultModel(context.Background(), eng, db, cfg.DefaultModel, core.DefaultStartupModelProbeTimeout)
		}
	} else if cfg.AllowTaskAI {
		if persistedModel, ok := core.ApplyPersistedDefaultModel(context.Background(), eng, db); ok {
			cfg.DefaultModel = persistedModel
		}
	}

	// The local MCP server lets the CLI act on the chat during a turn. One-shot OS scheduled task runs never invoke AI CLI.
	var actionsForSvc *actions.Server
	if !isTaskRun {
		if actionsSrv, err := actions.Listen("127.0.0.1:0"); err != nil {
			slog.Error("actions listen; chat actions are off", "err", err)
		} else {
			switch cfg.Engine {
			case "antigravity":
				switch err := actions.WriteAntigravityMCPConfig(workspace, botBin, actionsSrv.Port()); {
				case err == nil:
					actionsForSvc = actionsSrv
				case errors.Is(err, actions.ErrUnmanaged):
					slog.Warn("workspace .agents/mcp_config.json was not written by the bot; chat actions are off", "dir", workspace)
				default:
					slog.Error("write antigravity mcp config; chat actions are off", "err", err)
				}
			case "opencode":
				switch err := actions.WriteOpenCodeMCPConfig(workspace, botBin, actionsSrv.Port()); {
				case err == nil:
					if opencodeClient != nil {
						opencodeClient.MCPURL = fmt.Sprintf("http://127.0.0.1:%d/mcp", actionsSrv.Port())
					}
					actionsForSvc = actionsSrv
				case errors.Is(err, actions.ErrUnmanaged):
					slog.Warn("workspace opencode.json was not written by the bot; chat actions are off", "dir", workspace)
				default:
					slog.Error("write opencode mcp config; chat actions are off", "err", err)
				}
			default:
				cfgPath := filepath.Join(workspace, "."+cfg.Engine, "config.toml")
				switch err := actions.WriteConfigForEngine(cfgPath, actionsSrv.Port(), cfg.Engine); {
				case err == nil:
					actionsForSvc = actionsSrv
				case errors.Is(err, actions.ErrUnmanaged):
					slog.Warn("workspace engine config.toml was not written by the bot; chat actions are off", "path", cfgPath)
				default:
					slog.Error("write engine config; chat actions are off", "err", err)
				}
			}
			if actionsForSvc == nil {
				_ = actionsSrv.Close()
			}
		}
	}
	if actionsForSvc != nil {
		defer actionsForSvc.Close()
	}

	schedBackend, schedInitErr := buildSystemScheduler(home, dataDir, activeEnvFile)
	if schedInitErr != nil && !isTaskRun {
		slog.Warn("os scheduler unavailable", "err", schedInitErr)
	}
	upgrader := &upgrade.Upgrader{
		CurrentVersion: cfg.Version,
		Paths:          exePaths,
		Repo:           cfg.UpgradeRepo,
	}
	var transcriber *media.Transcriber
	if cfg.STTAPIKey != "" || cfg.STTBaseURL != "" {
		transcriber = &media.Transcriber{
			BaseURL:  cfg.STTBaseURL,
			APIKey:   cfg.STTAPIKey,
			Model:    cfg.STTModel,
			Language: cfg.STTLanguage,
		}
	}
	var synthesizer *media.Synthesizer
	if cfg.TTSAPIKey != "" || cfg.TTSBaseURL != "" || cfg.TTSModel != "" || cfg.TTSVoice != "" {
		synthesizer = &media.Synthesizer{
			TTSBaseURL: cfg.TTSBaseURL,
			TTSAPIKey:  cfg.TTSAPIKey,
			TTSModel:   cfg.TTSModel,
			TTSVoice:   cfg.TTSVoice,
		}
	}
	var groupBus *group.Bus
	if cfg.GroupBusDir != "" && !isTaskRun {
		openedBus, busErr := group.Open(cfg.GroupBusDir)
		if busErr != nil {
			slog.Error("open group bus; multi-agent group relay is off", "dir", cfg.GroupBusDir, "err", busErr)
		} else {
			groupBus = openedBus
			defer groupBus.Close()
		}
	}
	var riskShimDir string
	if !isTaskRun && botBin != "" {
		candShimDir := filepath.Join(dataDir, "risk-shims")
		if shimErr := risk.EnsureShimDir(candShimDir, botBin); shimErr != nil {
			slog.Warn("prepare risk shim dir failed", "err", shimErr)
		} else {
			riskShimDir = candShimDir
		}
	}
	svc := &core.Service{
		Actions:             actionsForSvc,
		RiskShimDir:         riskShimDir,
		Store:               db,
		Engine:              eng,
		AllowedUsers:        map[string]map[string]struct{}{},
		AdminUsers:          map[string]map[string]struct{}{},
		AllowedGroups:       map[string]map[string]struct{}{},
		BotProfiles:         map[string]group.PeerInfo{},
		GroupBus:            groupBus,
		GroupMaxTurns:       cfg.GroupMaxTurns,
		GroupMode:           cfg.GroupMode,
		GroupTrainingOptOut: cfg.GroupTrainingOptOut,
		Transcriber:         transcriber,
		Synthesizer:         synthesizer,
		QueueLimit:          cfg.QueueLimit,
		Version:             cfg.Version,
		WebSearch:           cfg.WebSearch,
		DisableLinkPrefetch: !cfg.LinkPrefetch,
		AllowShell:          cfg.AllowShell,
		ShowProgress:        cfg.ShowProgress,
		AutoProgressDelay:   15 * time.Second,
		ProgressHeartbeat:   20 * time.Second,
		UploadDir:           filepath.Join(dataDir, "uploads"),
		MediaDir:            mediaDir,
		ImageAuditor:        media.NoopImageAuditor{},
		Sandbox:             sandboxManager,
		Senders:             map[string]platform.Replier{},
		Location:            cfg.Location,
		TaskLimit:           cfg.TaskLimit,
		TaskMinInterval:     cfg.TaskMinInterval,
		ScriptDirs:          cfg.ScriptDirs,
		ScriptTimeout:       cfg.ScriptTimeout,
		AllowTaskAI:         cfg.AllowTaskAI,
		ScriptLogDir:        filepath.Join(dataDir, "task-logs"),
		ScriptEnv:           scriptTaskEnv(dataDir, activeEnvFile),
		Scheduler:           schedBackend,
		SchedulerInitErr:    schedInitErr,
		BackupDir:           filepath.Join(dataDir, "backups"),
		Upgrader:            upgrader,
		AutoUpgrade:         cfg.AutoUpgrade,
		AutoUpgradeTime:     cfg.AutoUpgradeTime,
	}

	type runner struct {
		name string
		run  func(context.Context) error
	}
	var runners []runner
	logArgs := []any{"version", version, "engine", cfg.Engine, "default_model", cfg.DefaultModel}
	if schedBackend != nil {
		logArgs = append(logArgs, "scheduler", schedBackend.Name())
	}
	if cfg.TelegramToken != "" {
		bot, err := telegram.New(cfg.TelegramToken)
		if err != nil {
			slog.Error("telegram", "err", err)
			os.Exit(1)
		}
		svc.AllowedUsers[platform.Telegram] = cfg.TelegramUsers
		if len(cfg.TelegramAdmins) > 0 {
			svc.AdminUsers[platform.Telegram] = cfg.TelegramAdmins
		}
		if len(cfg.TelegramGroups) > 0 {
			svc.AllowedGroups[platform.Telegram] = cfg.TelegramGroups
		}
		svc.BotProfiles[platform.Telegram] = group.PeerInfo{
			BotUsername: bot.Username(),
			BotUserID:   bot.UserID(),
		}
		svc.Senders[platform.Telegram] = bot
		logArgs = append(logArgs, "telegram", bot.Username())
		runners = append(runners, runner{name: "telegram", run: func(ctx context.Context) error {
			return bot.Run(ctx, svc.Handle)
		}})
	}
	if cfg.DiscordToken != "" {
		bot, err := discord.NewWithOptions(cfg.DiscordToken, cfg.DiscordEnableGroups)
		if err != nil {
			slog.Error("discord", "err", err)
			os.Exit(1)
		}
		svc.AllowedUsers[platform.Discord] = cfg.DiscordUsers
		if len(cfg.DiscordAdmins) > 0 {
			svc.AdminUsers[platform.Discord] = cfg.DiscordAdmins
		}
		if len(cfg.DiscordGroups) > 0 {
			svc.AllowedGroups[platform.Discord] = cfg.DiscordGroups
		}
		svc.BotProfiles[platform.Discord] = group.PeerInfo{
			BotUsername: bot.Username(),
			BotUserID:   bot.UserID(),
		}
		svc.Senders[platform.Discord] = bot
		logArgs = append(logArgs, "discord", bot.Username())
		runners = append(runners, runner{name: "discord", run: func(ctx context.Context) error {
			return bot.Run(ctx, svc.Handle)
		}})
	}
	if cfg.SlackBotToken != "" {
		bot, err := slack.New(cfg.SlackBotToken, cfg.SlackAppToken)
		if err != nil {
			slog.Error("slack", "err", err)
			os.Exit(1)
		}
		svc.AllowedUsers[platform.Slack] = cfg.SlackUsers
		if len(cfg.SlackAdmins) > 0 {
			svc.AdminUsers[platform.Slack] = cfg.SlackAdmins
		}
		if len(cfg.SlackGroups) > 0 {
			svc.AllowedGroups[platform.Slack] = cfg.SlackGroups
		}
		svc.BotProfiles[platform.Slack] = group.PeerInfo{
			BotUsername: bot.Username(),
			BotUserID:   bot.UserID(),
		}
		svc.Senders[platform.Slack] = bot
		logArgs = append(logArgs, "slack", bot.Username())
		runners = append(runners, runner{name: "slack", run: func(ctx context.Context) error {
			return bot.Run(ctx, svc.Handle)
		}})
	}
	if cfg.FeishuAppID != "" {
		pref := mergeIDMaps(cfg.FeishuUsers, cfg.FeishuAdmins)
		bot, err := feishu.New(cfg.FeishuAppID, cfg.FeishuAppSecret, cfg.FeishuBaseURL, pref)
		if err != nil {
			slog.Error("feishu", "err", err)
			os.Exit(1)
		}
		svc.AllowedUsers[platform.Feishu] = cfg.FeishuUsers
		if len(cfg.FeishuAdmins) > 0 {
			svc.AdminUsers[platform.Feishu] = cfg.FeishuAdmins
		}
		if len(cfg.FeishuGroups) > 0 {
			svc.AllowedGroups[platform.Feishu] = cfg.FeishuGroups
		}
		svc.BotProfiles[platform.Feishu] = group.PeerInfo{
			BotUsername: bot.Username(),
			BotUserID:   bot.UserID(),
		}
		svc.Senders[platform.Feishu] = bot
		logArgs = append(logArgs, "feishu", cfg.FeishuAppID)
		runners = append(runners, runner{name: "feishu", run: func(ctx context.Context) error {
			return bot.Run(ctx, svc.Handle)
		}})
	}
	if cfg.DingTalkClientID != "" {
		pref := mergeIDMaps(cfg.DingTalkUsers, cfg.DingTalkAdmins)
		bot, err := dingtalk.New(cfg.DingTalkClientID, cfg.DingTalkClientSecret, cfg.DingTalkRobotCode, pref)
		if err != nil {
			slog.Error("dingtalk", "err", err)
			os.Exit(1)
		}
		svc.AllowedUsers[platform.DingTalk] = cfg.DingTalkUsers
		if len(cfg.DingTalkAdmins) > 0 {
			svc.AdminUsers[platform.DingTalk] = cfg.DingTalkAdmins
		}
		if len(cfg.DingTalkGroups) > 0 {
			svc.AllowedGroups[platform.DingTalk] = cfg.DingTalkGroups
		}
		svc.BotProfiles[platform.DingTalk] = group.PeerInfo{
			BotUsername: bot.Username(),
			BotUserID:   bot.UserID(),
		}
		svc.Senders[platform.DingTalk] = bot
		logArgs = append(logArgs, "dingtalk", cfg.DingTalkRobotCode)
		runners = append(runners, runner{name: "dingtalk", run: func(ctx context.Context) error {
			return bot.Run(ctx, svc.Handle)
		}})
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var (
		restartOnce   sync.Once
		restartTarget string
	)
	svc.RequestRestart = func(exePath string) {
		restartOnce.Do(func() {
			restartTarget = exePath
			slog.Info("restarting into upgraded binary", "exe", exePath)
			stop()
		})
	}

	if cfg.DesktopListen != "" {
		displayName := cfg.DesktopBotName
		if displayName == "" {
			if ne, ok := eng.(engine.NamedEngine); ok && strings.TrimSpace(ne.DisplayName()) != "" {
				displayName = strings.TrimSpace(ne.DisplayName())
			} else {
				displayName = cfg.Engine
			}
		}
		handle := cfg.DesktopBotHandle
		if handle == "" {
			handle = cfg.Engine
		}
		defaultUser := desktop.DefaultUserID
		for uid := range cfg.DesktopUsers {
			defaultUser = uid
			break
		}
		bot, err := desktop.New(desktop.Options{
			ListenAddr:     cfg.DesktopListen,
			Token:          cfg.DesktopToken,
			AllowedOrigins: cfg.DesktopOrigins,
			DefaultUserID:  defaultUser,
			Store:          db,
			AttachmentDir:  filepath.Join(dataDir, "desktop-attachments"),
			Meta: desktop.BotMeta{
				AgentID:         cfg.Engine,
				DisplayName:     displayName,
				BotHandle:       handle,
				Engine:          cfg.Engine,
				Version:         cfg.Version,
				GroupBusEnabled: groupBus != nil,
			},
			OnCancel: func(ctx context.Context, chatID string, isGroup bool) bool {
				return svc.CancelChat(ctx, platform.Desktop, chatID, isGroup)
			},
			OnSyncContext: func(ctx context.Context, chatID string, req desktop.ContextSyncRequest) (desktop.ContextSyncResponse, error) {
				cc, rw, err := svc.SyncDesktopChatContext(ctx, chatID, req.ProjectID, req.ProjectName, req.WorkDir, req.Background, req.WriteDirs)
				if err != nil {
					return desktop.ContextSyncResponse{}, err
				}
				resp := desktop.ContextSyncResponse{
					Context:   cc,
					WriteDirs: rw,
				}
				if req.IsGroup {
					isMember := true
					if req.GroupMember != nil {
						isMember = *req.GroupMember
					}
					rm, rmErr := svc.ConfigureDesktopGroupRoom(ctx, chatID, isMember, req.GroupEnabled, req.GroupMode, req.GroupMaxTurns)
					if rmErr != nil {
						return desktop.ContextSyncResponse{}, rmErr
					}
					resp.Room = &rm
				}
				return resp, nil
			},
			OnGetContext: func(ctx context.Context, chatID string) (desktop.ContextSyncResponse, error) {
				cc, _, err := db.ChatContext(ctx, platform.Desktop, chatID)
				if err != nil {
					return desktop.ContextSyncResponse{}, err
				}
				scopeKey := "chat:" + strings.TrimSpace(chatID)
				if strings.TrimSpace(cc.ProjectID) != "" {
					scopeKey = "project:" + strings.TrimSpace(cc.ProjectID)
				}
				dirs, err := db.ScopedDirs(ctx, platform.Desktop, scopeKey)
				if err != nil {
					return desktop.ContextSyncResponse{}, err
				}
				var rw []string
				for _, d := range dirs {
					if d.Mode == "rw" {
						rw = append(rw, d.Path)
					}
				}
				resp := desktop.ContextSyncResponse{
					Context:   cc,
					WriteDirs: rw,
				}
				if groupBus != nil {
					if rm, ok, rmErr := groupBus.RoomState(ctx, platform.Desktop, chatID); rmErr == nil && ok {
						resp.Room = &rm
					}
				}
				return resp, nil
			},
			OnShutdown: func() {
				slog.Info("desktop client requested graceful shutdown")
				stop()
			},
			OnRestart: func() error {
				slog.Info("desktop client requested graceful restart", "exe", botBin)
				if svc.RequestRestart != nil {
					svc.RequestRestart(botBin)
				}
				return nil
			},
			OnCheckUpgrade: func(ctx context.Context) (desktop.UpgradeCheckInfo, error) {
				res := svc.CheckDesktopUpgrade(ctx)
				return desktop.UpgradeCheckInfo{
					BotCurrent:     res.Bot.Current,
					BotLatest:      res.Bot.Latest,
					BotUpdateReady: res.Bot.UpdateAvailable,
					BotWritable:    res.Bot.Writable,
					BotIsDev:       res.Bot.IsDev,
					BotTargetPath:  res.Bot.TargetPath,
					BotReleaseURL:  res.Bot.ReleaseURL,
					BotWriteHint:   res.Bot.WriteHint,
					BotError:       res.Bot.Error,
					CLIDisplay:     res.CLIDisplay,
					CLISupported:   res.CLISupported,
					CLICurrent:     res.CLI.Current,
					CLILatest:      res.CLI.Latest,
					CLIUpdateReady: res.CLI.UpdateAvailable,
					CLIWritable:    res.CLI.Writable,
					CLIPath:        res.CLI.Path,
					CLIWriteHint:   res.CLI.WriteHint,
					CLIError:       res.CLI.Error,
					AutoUpgrade:    res.AutoUpgrade,
					AutoClock:      res.AutoClock,
				}, nil
			},
			OnRunUpgrade: func(ctx context.Context, req desktop.UpgradeRunRequest) (desktop.UpgradeRunInfo, func(), error) {
				res, runErr := svc.RunDesktopUpgrade(ctx, req.Target, req.ExpectedTag)
				if runErr != nil {
					return desktop.UpgradeRunInfo{}, nil, runErr
				}
				var afterReply func()
				if res.Restarting && res.RestartExe != "" && svc.RequestRestart != nil {
					targetExe := res.RestartExe
					afterReply = func() {
						svc.RequestRestart(targetExe)
					}
				}
				return desktop.UpgradeRunInfo{
					Target:     res.Target,
					BotChanged: res.BotChanged,
					BotOldVer:  res.BotOldVer,
					BotNewVer:  res.BotNewVer,
					CLIChanged: res.CLIChanged,
					CLIOldVer:  res.CLIOldVer,
					CLINewVer:  res.CLINewVer,
					Restarting: res.Restarting,
					Summary:    res.Summary,
				}, afterReply, nil
			},
		})
		if err != nil {
			slog.Error("desktop", "err", err)
			os.Exit(1)
		}
		svc.AllowedUsers[platform.Desktop] = cfg.DesktopUsers
		if len(cfg.DesktopAdmins) > 0 {
			svc.AdminUsers[platform.Desktop] = cfg.DesktopAdmins
		}
		svc.BotProfiles[platform.Desktop] = group.PeerInfo{
			AgentID:     cfg.Engine,
			DisplayName: displayName,
			BotUsername: handle,
			BotUserID:   cfg.Engine,
		}
		svc.Senders[platform.Desktop] = bot
		logArgs = append(logArgs, "desktop", cfg.DesktopListen)
		runners = append(runners, runner{name: "desktop", run: func(ctx context.Context) error {
			return bot.Run(ctx, svc.Handle)
		}})
	}

	if actionsForSvc != nil {
		go func() {
			if err := actionsForSvc.Serve(ctx); err != nil {
				slog.Error("actions server", "err", err)
			}
		}()
	}
	if isTaskRun {
		if err := svc.RunTaskByID(ctx, inv.TaskID); err != nil {
			slog.Error("run-task", "id", inv.TaskID, "err", err)
			os.Exit(1)
		}
		return
	}

	svc.InitScheduler(ctx)
	svc.StartAutoUpgrader(ctx)
	svc.StartGroupCoordinator(ctx)
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(1500 * time.Millisecond):
			svc.SendPendingUpgradeNotice(ctx)
			svc.RecoverInterruptedBackgroundTasks(ctx)
		}
	}()

	slog.Info("listening", logArgs...)
	errCh := make(chan error, len(runners))
	for _, item := range runners {
		go func(item runner) {
			err := item.run(ctx)
			if err != nil && ctx.Err() == nil {
				slog.Error(item.name, "err", err)
				stop()
				errCh <- err
				return
			}
			errCh <- nil
		}(item)
	}
	failed := false
	for range runners {
		if err := <-errCh; err != nil {
			failed = true
		}
	}

	if restartTarget != "" {
		if actionsForSvc != nil {
			_ = actionsForSvc.Close()
		}
		if groupBus != nil {
			_ = groupBus.Close()
		}
		_ = db.Close()
		if taskLogFile != nil {
			_ = taskLogFile.Close()
		}
		if daemonLogFile != nil {
			_ = daemonLogFile.Close()
			daemonLogFile = nil
		}
		if mcpEng, ok := eng.(engine.MCPEngine); ok {
			mcpEng.ResetLeader(context.Background())
		}
		if err := upgrade.RestartProcess(restartTarget, os.Args, initialEnv); err != nil {
			if inv.Mode == modeDaemon {
				daemonLogFile = attachDaemonLog(dataDir)
			}
			slog.Error("exec upgraded binary failed; rolling back", "err", err)
			rbTarget := exePaths.TargetPath
			if rbTarget == "" {
				rbTarget = restartTarget
			}
			rbOK := true
			if rbErr := upgrade.RollbackBinary(rbTarget); rbErr != nil {
				rbOK = false
				slog.Error("rollback binary failed", "err", rbErr)
			}
			if daemonLogFile != nil {
				_ = daemonLogFile.Close()
				daemonLogFile = nil
			}
			if rbOK {
				if recErr := upgrade.RecoverAfterRollback(rbTarget, os.Args, initialEnv); recErr == nil {
					return
				}
			}
			os.Exit(upgrade.ExitCodeUpgrade)
		}
		return
	}
	if failed {
		os.Exit(1)
	}
}

func hasAnyPlatformTokenEnv() bool {
	for _, k := range []string{
		"TELEGRAM_BOT_TOKEN",
		"DISCORD_BOT_TOKEN",
		"SLACK_BOT_TOKEN",
		"FEISHU_APP_ID",
		"DINGTALK_CLIENT_ID",
		"DINGTALK_APP_KEY",
		"DESKTOP_LISTEN",
	} {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	return false
}

func mergeIDMaps(maps ...map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{})
	for _, m := range maps {
		for k := range m {
			out[k] = struct{}{}
		}
	}
	return out
}

func executableDirs() []string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return nil
	}
	dirs := []string{filepath.Dir(exe)}
	if real, err := filepath.EvalSymlinks(exe); err == nil && real != "" {
		realDir := filepath.Dir(real)
		if realDir != dirs[0] {
			dirs = append(dirs, realDir)
		}
	}
	return dirs
}

func envCandidatePaths(botEnvFile string, exeDirs []string) []string {
	paths := []string{botEnvFile}
	for _, hint := range []string{os.Getenv("BOT_ENGINE"), os.Getenv("USER"), os.Getenv("LOGNAME")} {
		name := strings.ToLower(strings.TrimSpace(hint))
		switch name {
		case "agy":
			name = "antigravity"
		case "oc":
			name = "opencode"
		}
		if name == "grok" || name == "codex" || name == "antigravity" || name == "opencode" {
			paths = append(paths, "/etc/agent-bot/"+name+".env")
		}
	}
	paths = append(paths,
		"/etc/agent-bot.env",
		"/etc/grok-tg-bot.env",
		"/etc/codex-bot.env",
		".env",
	)
	for _, dir := range exeDirs {
		if dir != "" {
			paths = append(paths, filepath.Join(dir, ".env"))
		}
	}
	return paths
}

func resolveDataDir(defaultDir, loadedEnv string, exeDirs []string) string {
	if fileExists(filepath.Join(defaultDir, "bot.db")) {
		return defaultDir
	}
	if loadedEnv != "" {
		cand := filepath.Join(filepath.Dir(loadedEnv), "data")
		if fileExists(filepath.Join(cand, "bot.db")) {
			return cand
		}
	}
	for _, dir := range exeDirs {
		cand := filepath.Join(dir, "data")
		if fileExists(filepath.Join(cand, "bot.db")) {
			return cand
		}
	}
	return defaultDir
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func resolveActiveEnvFile(loadedEnv, flagEnv, cfgEnv string, exeDirs []string) string {
	candidates := []string{flagEnv, loadedEnv, os.Getenv("BOT_ENV_FILE"), cfgEnv}
	candidates = append(candidates, envCandidatePaths("", exeDirs)...)
	for _, p := range candidates {
		if p != "" && fileExists(p) {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
			return p
		}
	}
	return ""
}

// scriptTaskEnv tells script tasks where this agent-bot binary and its config live, so a script
// can push results with "$AGENT_BOT_BIN" send (or legacy "$GROK_BOT_BIN" / "$CODEX_BOT_BIN")
// without any token of its own (paths only, no secrets).
func scriptTaskEnv(dataDir, envFile string) []string {
	var env []string
	if exe, err := os.Executable(); err == nil && exe != "" {
		if real, err := filepath.EvalSymlinks(exe); err == nil && real != "" {
			exe = real
		}
		env = append(env, "AGENT_BOT_BIN="+exe, "CODEX_BOT_BIN="+exe, "GROK_BOT_BIN="+exe)
	}
	if envFile != "" {
		env = append(env, "BOT_ENV_FILE="+envFile)
	}
	if dataDir != "" {
		env = append(env, "DATA_DIR="+dataDir)
	}
	return env
}

func buildSystemScheduler(home, dataDir, envFile string) (schedule.Backend, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil && real != "" {
		exe = real
	}
	wd, _ := os.Getwd()
	return schedule.NewSystemScheduler(schedule.SystemConfig{
		BinPath: exe,
		WorkDir: wd,
		DataDir: dataDir,
		EnvFile: envFile,
		HomeDir: home,
	})
}

func attachTaskSchedulerLog(dataDir string) *os.File {
	return attachRotatingLogFile(dataDir, "task-scheduler.log", 2<<20)
}

func attachDaemonLog(dataDir string) *os.File {
	return attachRotatingLogFile(dataDir, "bot.log", 5<<20)
}

func attachRotatingLogFile(dataDir, filename string, maxBytes int64) *os.File {
	if dataDir == "" || filename == "" {
		return nil
	}
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil
	}
	logPath := filepath.Join(dataDir, filename)
	if info, err := os.Stat(logPath); err == nil && info.Size() >= maxBytes {
		_ = os.Rename(logPath, logPath+".1")
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil
	}
	var dest io.Writer = f
	if stderrInfo, sErr := os.Stderr.Stat(); sErr == nil && stderrInfo != nil {
		if logInfo, lErr := f.Stat(); lErr == nil && os.SameFile(stderrInfo, logInfo) {
			_ = f.Close()
			return nil
		}
		dest = io.MultiWriter(f, bestEffortWriter{w: os.Stderr})
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(dest, nil)))
	return f
}

type bestEffortWriter struct {
	w io.Writer
}

func (b bestEffortWriter) Write(p []byte) (int, error) {
	if b.w != nil {
		_, _ = b.w.Write(p)
	}
	return len(p), nil
}

func runSetupWizard(ver string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ws, err := winsetup.NewWizardServer(ver, nil, nil)
	if err != nil {
		return err
	}
	return ws.Run(ctx)
}

func runAutoStartCLI(action string) error {
	exe, err := os.Executable()
	if err != nil || strings.TrimSpace(exe) == "" {
		return fmt.Errorf("无法定位当前程序路径: %w", err)
	}
	if real, evalErr := filepath.EvalSymlinks(exe); evalErr == nil && real != "" {
		exe = real
	}
	exeDirs := executableDirs()
	_ = config.LoadEnvFile(envCandidatePaths(os.Getenv("BOT_ENV_FILE"), exeDirs)...)

	shortID := inferInstanceShortID(exe)
	entryName := winsetup.AutoStartEntryName(shortID)
	auto := winsetup.NewSystemAutoStarter()

	switch action {
	case "on":
		if err := auto.Set(entryName, exe, true); err != nil {
			return err
		}
		fmt.Printf("已开启开机无窗口自启动：%s -> %s\n", entryName, exe)
		return nil
	case "off":
		if err := auto.Set(entryName, exe, false); err != nil {
			return err
		}
		fmt.Printf("已关闭开机自启动：%s\n", entryName)
		return nil
	default:
		curPath, enabled, err := auto.Get(entryName)
		if err != nil {
			return err
		}
		if enabled {
			fmt.Printf("开机自启动：已开启 (%s -> %s)\n", entryName, curPath)
		} else {
			fmt.Printf("开机自启动：未开启 (%s)\n", entryName)
		}
		return nil
	}
}

func inferInstanceShortID(exePath string) string {
	base := strings.ToLower(filepath.Base(exePath))
	for _, spec := range winsetup.BuiltinEngines() {
		if strings.HasPrefix(base, spec.BinaryPrefix+"-") || base == spec.BinaryPrefix+".exe" || base == spec.BinaryPrefix {
			return spec.ID
		}
	}
	if rawEng := strings.TrimSpace(os.Getenv("BOT_ENGINE")); rawEng != "" {
		if spec, ok := winsetup.EngineSpecByID(rawEng); ok {
			return spec.ID
		}
	}
	return "default"
}
