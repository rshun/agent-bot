package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rshun/agent-bot/internal/config"
	"github.com/rshun/agent-bot/internal/group"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/platform/dingtalk"
	"github.com/rshun/agent-bot/internal/platform/discord"
	"github.com/rshun/agent-bot/internal/platform/feishu"
	"github.com/rshun/agent-bot/internal/platform/slack"
	"github.com/rshun/agent-bot/internal/platform/telegram"
	"github.com/rshun/agent-bot/internal/sandbox"
	"github.com/rshun/agent-bot/internal/store"
)

type cliMode int

const (
	modeDaemon cliMode = iota
	modeVersion
	modeHelp
	modeRunTask
	modePush
	modeMCPBridge
	modeAGYHook
	modeRiskShim
	modeSetup
	modeAutoStart
)

type cliInvocation struct {
	Mode            cliMode
	ExplicitDaemon  bool
	AutoStartAction string
	TaskID          int64
	DataDir         string
	EnvFile         string
	PushArgs        []string
	BridgeURL       string
	ShimArgs        []string
}

const cliUsage = `用法：
  agent-bot                         启动机器人常驻服务（Windows 下首次未配置 .env 时自动打开可视化安装向导）
  agent-bot setup                   打开可视化多 AI 检测与安装配置向导
  agent-bot autostart [on|off]      查看、开启或关闭当前实例的 Windows 开机无窗口自启动
  agent-bot send [选项] "消息内容"   主动推送文字或文件（在脚本任务内默认按任务群/话题/私聊目标推送，支持管道输入）
  agent-bot run-task <任务编号>      单次执行指定编号的定时任务（供系统调度器调用）
  agent-bot --version               查看版本号
  agent-bot --help                  查看帮助说明

推送示例：
  agent-bot send "服务升级成功"                # 默认推送所有已配置平台私聊（在定时脚本内则按该任务绑定目标推送）
  agent-bot send -p tg "仅发 Telegram"        # 仅推 Telegram（-p 写在 send 前后均可）
  agent-bot send -p feishu "仅发飞书"         # 仅推飞书（支持 tg / dc / slack / feishu / dingtalk）
  agent-bot send -t 1 "按任务 #1 目标推送"    # 显式复用定时任务 #1 的群/频道/话题/私聊推送目标
  agent-bot send "日报" -f /srv/report.csv    # 推送文字并附带本机文件
  df -h | agent-bot send                      # 从标准输入管道读取内容推送`

const pushUsage = `用法：
  agent-bot send [选项] "消息内容"
  echo "消息内容" | agent-bot send [选项]

选项：
  -p, --platform <tg|dc|slack|feishu|dingtalk>  指定推送平台（默认推送所有已配置平台；在定时脚本内默认按任务目标推送）
  -c, --chat <CHAT_ID>                          指定接收会话/群聊/频道 ID（默认自动解析私聊或继承任务绑定目标）
  -t, --task <任务编号>                         按指定定时任务的推送目标发送（在定时脚本任务内默认读取 AGENT_BOT_TASK_ID）
  -f, --file <路径>                             附带发送本机文件（可重复指定，自动执行安全路径校验）
  -h, --help                                    查看推送帮助`

// parseCLI classifies os.Args[1:] before loading config or starting network pollers,
// preventing mistyped arguments from accidentally launching a duplicate daemon.
func parseCLI(args []string) (cliInvocation, error) {
	if len(args) == 0 {
		return cliInvocation{Mode: modeDaemon}, nil
	}
	if len(args) == 1 {
		switch args[0] {
		case "version", "-v", "--version", "-version":
			return cliInvocation{Mode: modeVersion}, nil
		case "help", "-h", "--help", "-help":
			return cliInvocation{Mode: modeHelp}, nil
		case "serve", "daemon":
			return cliInvocation{Mode: modeDaemon, ExplicitDaemon: true}, nil
		case "setup", "--setup", "-setup", "install", "--install":
			return cliInvocation{Mode: modeSetup}, nil
		case "autostart":
			return cliInvocation{Mode: modeAutoStart, AutoStartAction: "status"}, nil
		case "send", "notify", "push":
			return cliInvocation{Mode: modePush}, nil
		case "run-task":
			return cliInvocation{}, errors.New("run-task 需要指定任务编号，例如：agent-bot run-task 1")
		case "agy-hook":
			return cliInvocation{Mode: modeAGYHook}, nil
		case "risk-shim":
			return cliInvocation{Mode: modeRiskShim}, nil
		}
	}
	if args[0] == "autostart" {
		if len(args) == 2 {
			act := strings.ToLower(strings.TrimSpace(args[1]))
			switch act {
			case "on", "enable", "true":
				return cliInvocation{Mode: modeAutoStart, AutoStartAction: "on"}, nil
			case "off", "disable", "false":
				return cliInvocation{Mode: modeAutoStart, AutoStartAction: "off"}, nil
			case "status":
				return cliInvocation{Mode: modeAutoStart, AutoStartAction: "status"}, nil
			}
		}
		return cliInvocation{}, errors.New("用法：agent-bot autostart [on|off|status]")
	}
	if args[0] == "risk-shim" {
		return cliInvocation{Mode: modeRiskShim, ShimArgs: args[1:]}, nil
	}
	if args[0] == "mcp-bridge" {
		return parseMCPBridgeArgs(args[1:])
	}
	if args[0] == "send" || args[0] == "notify" || args[0] == "push" {
		return cliInvocation{Mode: modePush, PushArgs: args[1:]}, nil
	}
	if inv, matched, err := tryParseRunTask(args); matched {
		return inv, err
	}
	// Also accept push flags before `send` / `notify` / `push` (e.g. `agent-bot -p dc send "msg"`).
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			break
		}
		switch {
		case tok == "-p" || tok == "--platform" || tok == "-c" || tok == "--chat" || tok == "-f" || tok == "--file" || tok == "-t" || tok == "--task":
			i++
		case strings.HasPrefix(tok, "--platform=") || strings.HasPrefix(tok, "--chat=") || strings.HasPrefix(tok, "--file=") || strings.HasPrefix(tok, "--task=") || strings.HasPrefix(tok, "-t=") || tok == "-h" || tok == "--help":
		case tok == "send" || tok == "notify" || tok == "push":
			rest := make([]string, 0, len(args)-1)
			rest = append(rest, args[:i]...)
			rest = append(rest, args[i+1:]...)
			return cliInvocation{Mode: modePush, PushArgs: rest}, nil
		default:
			return cliInvocation{}, fmt.Errorf("未知命令或参数：%s", strings.Join(args, " "))
		}
	}
	return cliInvocation{}, fmt.Errorf("未知命令或参数：%s", strings.Join(args, " "))
}

func parseMCPBridgeArgs(args []string) (cliInvocation, error) {
	var bridgeURL string
	for i := 0; i < len(args); i++ {
		tok := args[i]
		switch {
		case tok == "--url":
			if i+1 >= len(args) {
				return cliInvocation{}, errors.New("mcp-bridge 参数 --url 缺少地址")
			}
			i++
			bridgeURL = strings.TrimSpace(args[i])
		case strings.HasPrefix(tok, "--url="):
			bridgeURL = strings.TrimSpace(strings.TrimPrefix(tok, "--url="))
		default:
			return cliInvocation{}, fmt.Errorf("mcp-bridge 未知参数 %s", tok)
		}
	}
	if bridgeURL == "" {
		return cliInvocation{}, errors.New("mcp-bridge 需要指定 --url")
	}
	return cliInvocation{Mode: modeMCPBridge, BridgeURL: bridgeURL}, nil
}

func tryParseRunTask(args []string) (cliInvocation, bool, error) {
	if len(args) == 0 {
		return cliInvocation{}, false, nil
	}
	matched := args[0] == "run-task"
	if !matched {
		for i := 0; i < len(args); i++ {
			tok := args[i]
			switch {
			case tok == "--data-dir" || tok == "--env-file":
				i++
			case strings.HasPrefix(tok, "--data-dir=") || strings.HasPrefix(tok, "--env-file="):
			case tok == "run-task":
				matched = true
				goto parse
			default:
				return cliInvocation{}, false, nil
			}
		}
		return cliInvocation{}, false, nil
	}

parse:
	inv := cliInvocation{Mode: modeRunTask}
	sawSubcmd := false
	for i := 0; i < len(args); i++ {
		tok := args[i]
		switch {
		case tok == "run-task" && !sawSubcmd:
			sawSubcmd = true
		case tok == "--data-dir":
			if i+1 >= len(args) {
				return cliInvocation{}, true, errors.New("参数 --data-dir 缺少目录路径")
			}
			i++
			inv.DataDir = strings.TrimSpace(args[i])
		case strings.HasPrefix(tok, "--data-dir="):
			inv.DataDir = strings.TrimSpace(strings.TrimPrefix(tok, "--data-dir="))
		case tok == "--env-file":
			if i+1 >= len(args) {
				return cliInvocation{}, true, errors.New("参数 --env-file 缺少文件路径")
			}
			i++
			inv.EnvFile = strings.TrimSpace(args[i])
		case strings.HasPrefix(tok, "--env-file="):
			inv.EnvFile = strings.TrimSpace(strings.TrimPrefix(tok, "--env-file="))
		case strings.HasPrefix(tok, "-"):
			return cliInvocation{}, true, fmt.Errorf("未知选项 %s", tok)
		default:
			if inv.TaskID != 0 {
				return cliInvocation{}, true, errors.New("用法：agent-bot run-task <任务编号>")
			}
			id, err := strconv.ParseInt(tok, 10, 64)
			if err != nil || id <= 0 {
				return cliInvocation{}, true, fmt.Errorf("无效的任务编号 %q", tok)
			}
			inv.TaskID = id
		}
	}
	if inv.TaskID <= 0 {
		return cliInvocation{}, true, errors.New("run-task 需要指定任务编号，例如：agent-bot run-task 1")
	}
	return inv, true, nil
}

func isPushHelp(args []string) bool {
	for _, tok := range args {
		if tok == "--" {
			return false
		}
		if tok == "-h" || tok == "--help" {
			return true
		}
	}
	return false
}

type pushRequest struct {
	Platform string
	ChatID   string
	TaskID   int64
	Files    []string
	Text     string
	Help     bool
}

type pushTarget struct {
	Platform string
	ChatID   string
}

func parsePushArgs(args []string, stdin io.Reader, stdinPiped bool) (pushRequest, error) {
	var req pushRequest
	var words []string
	afterDashDash := false

	for i := 0; i < len(args); i++ {
		tok := args[i]
		if afterDashDash {
			words = append(words, tok)
			continue
		}
		if tok == "--" {
			afterDashDash = true
			continue
		}
		switch {
		case tok == "-h" || tok == "--help":
			req.Help = true
			return req, nil
		case tok == "-p" || tok == "--platform":
			if i+1 >= len(args) {
				return req, errors.New("参数 --platform 缺少值")
			}
			i++
			req.Platform = normalizePlatform(args[i])
			if req.Platform == "" {
				return req, fmt.Errorf("不支持的平台 %q（可选 telegram、discord、slack、feishu 或 dingtalk）", args[i])
			}
		case strings.HasPrefix(tok, "--platform="):
			val := strings.TrimPrefix(tok, "--platform=")
			req.Platform = normalizePlatform(val)
			if req.Platform == "" {
				return req, fmt.Errorf("不支持的平台 %q（可选 telegram、discord、slack、feishu 或 dingtalk）", val)
			}
		case tok == "-c" || tok == "--chat":
			if i+1 >= len(args) {
				return req, errors.New("参数 --chat 缺少值")
			}
			i++
			req.ChatID = strings.TrimSpace(args[i])
		case strings.HasPrefix(tok, "--chat="):
			req.ChatID = strings.TrimSpace(strings.TrimPrefix(tok, "--chat="))
		case tok == "-t" || tok == "--task":
			if i+1 >= len(args) {
				return req, errors.New("参数 --task 缺少任务编号")
			}
			i++
			id, parseErr := parsePositiveTaskID(args[i])
			if parseErr != nil {
				return req, parseErr
			}
			req.TaskID = id
		case strings.HasPrefix(tok, "--task=") || strings.HasPrefix(tok, "-t="):
			_, rawID, _ := strings.Cut(tok, "=")
			id, parseErr := parsePositiveTaskID(rawID)
			if parseErr != nil {
				return req, parseErr
			}
			req.TaskID = id
		case tok == "-f" || tok == "--file":
			if i+1 >= len(args) {
				return req, errors.New("参数 --file 缺少文件路径")
			}
			i++
			req.Files = append(req.Files, strings.TrimSpace(args[i]))
		case strings.HasPrefix(tok, "--file="):
			req.Files = append(req.Files, strings.TrimSpace(strings.TrimPrefix(tok, "--file=")))
		case tok == "-":
			words = append(words, "-")
		case strings.HasPrefix(tok, "-"):
			return req, fmt.Errorf("未知选项 %s", tok)
		default:
			words = append(words, tok)
		}
	}

	text := strings.TrimSpace(strings.Join(words, " "))
	if text == "-" || (text == "" && stdinPiped && stdin != nil) {
		raw, err := io.ReadAll(io.LimitReader(stdin, 64<<10))
		if err != nil {
			return req, fmt.Errorf("读取标准输入失败：%w", err)
		}
		text = strings.TrimSpace(string(raw))
	}
	req.Text = text
	if req.Text == "" && len(req.Files) == 0 {
		return req, errors.New("请提供要发送的消息文字或 --file 附件")
	}
	return req, nil
}

func normalizePlatform(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "telegram", "tg":
		return platform.Telegram
	case "discord", "dc":
		return platform.Discord
	case "slack":
		return platform.Slack
	case "feishu", "lark", "fs", "飞书":
		return platform.Feishu
	case "dingtalk", "ding", "dt", "钉钉":
		return platform.DingTalk
	default:
		return ""
	}
}

func isNoReplyPushText(s string) bool {
	trimmed := strings.TrimSpace(s)
	trimmed = strings.TrimSpace(strings.Trim(trimmed, "`"))
	return trimmed == "[[NO_REPLY]]"
}

func runPushCommand(ctx context.Context, cfg config.Config, db *store.Store, policy sandbox.Policy, args []string) error {
	piped := false
	if fi, err := os.Stdin.Stat(); err == nil && (fi.Mode()&os.ModeCharDevice) == 0 {
		piped = true
	}
	req, err := parsePushArgs(args, os.Stdin, piped)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error()+"\n\n"+pushUsage)
		return err
	}
	if req.Help {
		fmt.Println(pushUsage)
		return nil
	}
	if isNoReplyPushText(req.Text) {
		if len(req.Files) == 0 {
			return nil
		}
		req.Text = ""
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	syncConfiguredGroupChats(ctx, cfg, db)

	for _, f := range req.Files {
		abs := f
		if !filepath.IsAbs(abs) {
			if resolved, absErr := filepath.Abs(abs); absErr == nil {
				abs = resolved
			}
		}
		if _, _, checkErr := policy.CheckSendable(abs); checkErr != nil {
			err := fmt.Errorf("文件 %s 校验未通过：%w", f, checkErr)
			fmt.Fprintln(os.Stderr, err)
			return err
		}
	}

	targets, usedTask, err := resolveTaskPushTargets(ctx, cfg, db, req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return err
	}
	if usedTask {
		var errs []error
		for _, tgt := range targets {
			tReq := req
			tReq.Platform = tgt.Platform
			tReq.ChatID = tgt.ChatID
			if sendErr := sendToPlatform(ctx, tgt.Platform, cfg, db, policy, tReq); sendErr != nil {
				wrapped := fmt.Errorf("%s 推送失败：%w", tgt.Platform, sendErr)
				fmt.Fprintln(os.Stderr, wrapped)
				errs = append(errs, wrapped)
			}
		}
		return errors.Join(errs...)
	}

	platforms, err := targetPlatforms(ctx, cfg, db, req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return err
	}

	var errs []error
	for _, plat := range platforms {
		if sendErr := sendToPlatform(ctx, plat, cfg, db, policy, req); sendErr != nil {
			wrapped := fmt.Errorf("%s 推送失败：%w", plat, sendErr)
			fmt.Fprintln(os.Stderr, wrapped)
			errs = append(errs, wrapped)
		}
	}
	return errors.Join(errs...)
}

func parsePositiveTaskID(raw string) (int64, error) {
	cleaned := strings.TrimPrefix(strings.TrimSpace(raw), "#")
	id, err := strconv.ParseInt(cleaned, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("无效的任务编号 %q（需为正整数）", raw)
	}
	return id, nil
}

func firstTaskIDEnv() int64 {
	for _, key := range []string{"AGENT_BOT_TASK_ID", "CODEX_BOT_TASK_ID", "GROK_BOT_TASK_ID"} {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			continue
		}
		if id, err := parsePositiveTaskID(raw); err == nil {
			return id
		}
	}
	return 0
}

func isPlatformConfigured(cfg config.Config, plat string) bool {
	switch plat {
	case platform.Telegram:
		return cfg.TelegramToken != ""
	case platform.Discord:
		return cfg.DiscordToken != ""
	case platform.Slack:
		return cfg.SlackBotToken != "" && cfg.SlackAppToken != ""
	case platform.Feishu:
		return cfg.FeishuAppID != "" && cfg.FeishuAppSecret != ""
	case platform.DingTalk:
		return cfg.DingTalkClientID != "" && cfg.DingTalkClientSecret != ""
	default:
		return false
	}
}

func effectiveTaskGoalsFromTask(t store.Task) []store.TaskGoal {
	if goals := store.NormalizeTaskGoals(t.TargetGoals); len(goals) > 0 {
		return goals
	}
	if chatID := strings.TrimSpace(t.TargetChatID); chatID != "" {
		plat := strings.ToLower(strings.TrimSpace(t.TargetPlatform))
		if plat == "" {
			plat = strings.ToLower(strings.TrimSpace(t.Platform))
		}
		if plat == "" {
			return nil
		}
		return []store.TaskGoal{{
			Kind:     "channel",
			Platform: plat,
			ChatID:   chatID,
			ThreadID: strings.TrimSpace(t.TargetThreadID),
			Label:    strings.TrimSpace(t.TargetLabel),
		}}
	}
	if plat := strings.ToLower(strings.TrimSpace(t.TargetPlatform)); plat != "" {
		return []store.TaskGoal{{Kind: "dm", Platform: plat}}
	}
	return nil
}

func resolveTaskPushTargets(ctx context.Context, cfg config.Config, db *store.Store, req pushRequest) ([]pushTarget, bool, error) {
	explicitTask := req.TaskID > 0
	taskID := req.TaskID
	if !explicitTask {
		if req.Platform != "" || req.ChatID != "" {
			return nil, false, nil
		}
		taskID = firstTaskIDEnv()
		if taskID <= 0 {
			return nil, false, nil
		}
	}
	if db == nil {
		if explicitTask {
			return nil, false, errors.New("未找到任务数据库（bot.db），无法按 --task 解析推送目标")
		}
		return nil, false, nil
	}
	task, ok, err := db.TaskByID(ctx, taskID)
	if err != nil {
		if explicitTask {
			return nil, false, fmt.Errorf("读取定时任务 #%d 失败：%w", taskID, err)
		}
		return nil, false, nil
	}
	if !ok {
		if explicitTask {
			return nil, false, fmt.Errorf("未找到定时任务 #%d", taskID)
		}
		return nil, false, nil
	}
	goals := effectiveTaskGoalsFromTask(task)
	if len(goals) == 0 {
		return nil, false, nil
	}
	seen := make(map[string]bool, len(goals))
	var targets []pushTarget
	var unconfigured []string
	for _, g := range goals {
		if req.Platform != "" && g.Platform != req.Platform {
			continue
		}
		if !isPlatformConfigured(cfg, g.Platform) {
			unconfigured = append(unconfigured, g.Platform)
			continue
		}
		chatID := strings.TrimSpace(req.ChatID)
		if chatID == "" && g.Kind == "channel" && strings.TrimSpace(g.ChatID) != "" {
			chatID = platform.FormatScopedChatID(g.ChatID, g.ThreadID)
		}
		key := g.Platform + "\x00" + chatID
		if seen[key] {
			continue
		}
		seen[key] = true
		targets = append(targets, pushTarget{Platform: g.Platform, ChatID: chatID})
	}
	if len(targets) == 0 {
		if req.Platform != "" {
			return nil, false, fmt.Errorf("定时任务 #%d 未配置平台 %s 的推送目标或该平台未启用", taskID, req.Platform)
		}
		if len(unconfigured) > 0 {
			return nil, false, fmt.Errorf("定时任务 #%d 的目标平台（%s）均未配置机器人凭证", taskID, strings.Join(unconfigured, "、"))
		}
		return nil, false, fmt.Errorf("定时任务 #%d 没有可用的推送目标", taskID)
	}
	return targets, true, nil
}

func firstTaskPlatformEnv() string {
	for _, key := range []string{"AGENT_BOT_TASK_PLATFORM", "CODEX_BOT_TASK_PLATFORM", "GROK_BOT_TASK_PLATFORM"} {
		if v := normalizePlatform(os.Getenv(key)); v != "" {
			return v
		}
	}
	return ""
}

func targetPlatforms(ctx context.Context, cfg config.Config, db *store.Store, req pushRequest) ([]string, error) {
	if req.Platform == "" && req.ChatID == "" {
		if envPlat := firstTaskPlatformEnv(); envPlat != "" {
			req.Platform = envPlat
		}
	}
	if req.Platform != "" {
		switch req.Platform {
		case platform.Telegram:
			if cfg.TelegramToken == "" {
				return nil, errors.New("未配置 TELEGRAM_BOT_TOKEN")
			}
			return []string{platform.Telegram}, nil
		case platform.Discord:
			if cfg.DiscordToken == "" {
				return nil, errors.New("未配置 DISCORD_BOT_TOKEN")
			}
			return []string{platform.Discord}, nil
		case platform.Slack:
			if cfg.SlackBotToken == "" || cfg.SlackAppToken == "" {
				return nil, errors.New("未配置 SLACK_BOT_TOKEN / SLACK_APP_TOKEN")
			}
			return []string{platform.Slack}, nil
		case platform.Feishu:
			if cfg.FeishuAppID == "" || cfg.FeishuAppSecret == "" {
				return nil, errors.New("未配置 FEISHU_APP_ID / FEISHU_APP_SECRET")
			}
			return []string{platform.Feishu}, nil
		case platform.DingTalk:
			if cfg.DingTalkClientID == "" || cfg.DingTalkClientSecret == "" {
				return nil, errors.New("未配置 DINGTALK_CLIENT_ID / DINGTALK_CLIENT_SECRET")
			}
			return []string{platform.DingTalk}, nil
		default:
			return nil, fmt.Errorf("不支持的平台 %q", req.Platform)
		}
	}

	var configured []string
	if cfg.TelegramToken != "" {
		configured = append(configured, platform.Telegram)
	}
	if cfg.DiscordToken != "" {
		configured = append(configured, platform.Discord)
	}
	if cfg.SlackBotToken != "" && cfg.SlackAppToken != "" {
		configured = append(configured, platform.Slack)
	}
	if cfg.FeishuAppID != "" && cfg.FeishuAppSecret != "" {
		configured = append(configured, platform.Feishu)
	}
	if cfg.DingTalkClientID != "" && cfg.DingTalkClientSecret != "" {
		configured = append(configured, platform.DingTalk)
	}
	if len(configured) == 0 {
		return nil, errors.New("未配置任何聊天平台凭证")
	}
	if len(configured) == 1 || req.ChatID == "" {
		return configured, nil
	}

	usersByPlat := map[string]map[string]struct{}{
		platform.Telegram: cfg.TelegramUsers,
		platform.Discord:  cfg.DiscordUsers,
		platform.Slack:    cfg.SlackUsers,
		platform.Feishu:   cfg.FeishuUsers,
		platform.DingTalk: cfg.DingTalkUsers,
	}
	var matched []string
	for _, plat := range configured {
		if hasID(usersByPlat[plat], req.ChatID) || hasKnownChat(ctx, db, plat, req.ChatID) {
			matched = append(matched, plat)
		}
	}
	if len(matched) == 1 {
		return matched, nil
	}
	return nil, errors.New("同时配置了多个聊天平台，使用 --chat 时请配合 -p <tg|dc|slack|feishu|dingtalk> 指定目标平台")
}

func sendToPlatform(ctx context.Context, plat string, cfg config.Config, db *store.Store, policy sandbox.Policy, req pushRequest) error {
	var sender interface {
		platform.Replier
		platform.FileSender
	}
	chatID := req.ChatID

	switch plat {
	case platform.Telegram:
		bot, err := telegram.New(cfg.TelegramToken)
		if err != nil {
			return err
		}
		sender = bot
		if chatID == "" {
			chatID = pickRecipientChat(ctx, db, platform.Telegram, cfg.TelegramUsers)
		}
		if chatID == "" {
			return errors.New("无法确定 Telegram 接收人，请用 --chat 指定 chat_id")
		}
	case platform.Discord:
		bot, err := discord.New(cfg.DiscordToken)
		if err != nil {
			return err
		}
		sender = bot
		if chatID == "" {
			resolvedChatID, dmErr := pickDiscordRecipientChat(ctx, cfg, db, bot)
			if dmErr != nil {
				return dmErr
			}
			chatID = resolvedChatID
		} else if _, isUser := cfg.DiscordUsers[chatID]; isUser {
			dmID, dmErr := bot.OpenDM(ctx, chatID)
			if dmErr != nil {
				return fmt.Errorf("创建 Discord 私聊通道失败：%w", dmErr)
			}
			if dmID != "" {
				chatID = dmID
			}
		}
		if chatID == "" {
			return errors.New("无法确定 Discord 接收频道，请用 --chat 指定")
		}
	case platform.Slack:
		bot, err := slack.New(cfg.SlackBotToken, cfg.SlackAppToken)
		if err != nil {
			return err
		}
		sender = bot
		resolvedChatID, dmErr := resolveDMChatOrExplicit(ctx, platform.Slack, "Slack", chatID, cfg.SlackGroups, cfg.SlackUsers, db, bot)
		if dmErr != nil {
			return dmErr
		}
		chatID = resolvedChatID
	case platform.Feishu:
		pref := mergeIDMaps(cfg.FeishuUsers, cfg.FeishuAdmins)
		bot, err := feishu.New(cfg.FeishuAppID, cfg.FeishuAppSecret, cfg.FeishuBaseURL, pref)
		if err != nil {
			return err
		}
		sender = bot
		resolvedChatID, dmErr := resolveDMChatOrExplicit(ctx, platform.Feishu, "飞书", chatID, cfg.FeishuGroups, cfg.FeishuUsers, db, bot)
		if dmErr != nil {
			return dmErr
		}
		chatID = resolvedChatID
	case platform.DingTalk:
		pref := mergeIDMaps(cfg.DingTalkUsers, cfg.DingTalkAdmins)
		bot, err := dingtalk.New(cfg.DingTalkClientID, cfg.DingTalkClientSecret, cfg.DingTalkRobotCode, pref)
		if err != nil {
			return err
		}
		sender = bot
		resolvedChatID, dmErr := resolveDMChatOrExplicit(ctx, platform.DingTalk, "钉钉", chatID, cfg.DingTalkGroups, cfg.DingTalkUsers, db, bot)
		if dmErr != nil {
			return dmErr
		}
		chatID = resolvedChatID
	}

	if req.Text != "" {
		if err := sender.Send(ctx, chatID, req.Text); err != nil {
			return err
		}
	}
	limit := sender.FileLimit()
	for _, rawPath := range req.Files {
		absPath := rawPath
		if !filepath.IsAbs(absPath) {
			if resolved, absErr := filepath.Abs(absPath); absErr == nil {
				absPath = resolved
			}
		}
		realPath, size, err := policy.CheckSendable(absPath)
		if err != nil {
			return fmt.Errorf("文件 %s：%w", rawPath, err)
		}
		if size > limit {
			return fmt.Errorf("文件 %s 超过平台大小上限", filepath.Base(realPath))
		}
		outFile := platform.OutFile{
			Name: filepath.Base(realPath),
			Open: func() (io.ReadCloser, int64, error) {
				f, sz, openErr := policy.OpenSendable(realPath)
				if openErr != nil {
					return nil, 0, openErr
				}
				return f, sz, nil
			},
		}
		if err := sender.SendFile(ctx, chatID, "", outFile); err != nil {
			return fmt.Errorf("发送文件 %s 失败：%w", filepath.Base(realPath), err)
		}
	}
	return nil
}

func hasID(m map[string]struct{}, id string) bool {
	if len(m) == 0 {
		return false
	}
	_, ok := m[id]
	return ok
}

type discordDMClient interface {
	OpenDM(ctx context.Context, userID string) (string, error)
	IsDMChannel(ctx context.Context, channelID string) (bool, error)
}

func syncConfiguredGroupChats(ctx context.Context, cfg config.Config, db *store.Store) {
	if db == nil {
		return
	}
	for plat, groups := range map[string]map[string]struct{}{
		platform.Telegram: cfg.TelegramGroups,
		platform.Discord:  cfg.DiscordGroups,
		platform.Slack:    cfg.SlackGroups,
		platform.Feishu:   cfg.FeishuGroups,
		platform.DingTalk: cfg.DingTalkGroups,
	} {
		if len(groups) == 0 {
			continue
		}
		ids := make([]string, 0, len(groups))
		for id := range groups {
			ids = append(ids, id)
		}
		_ = db.RegisterGroupChats(ctx, plat, ids...)
	}
	if cfg.GroupBusDir != "" {
		if rooms, err := group.KnownRoomChatIDs(ctx, cfg.GroupBusDir); err == nil {
			for plat, ids := range rooms {
				_ = db.RegisterGroupChats(ctx, plat, ids...)
			}
		}
	}
}

func resolveDMChatOrExplicit(ctx context.Context, plat, label, explicitChat string, groups, users map[string]struct{}, db *store.Store, bot discordDMClient) (string, error) {
	chatID := strings.TrimSpace(explicitChat)
	if chatID == "" {
		resolved, err := pickVerifiedDMRecipientChat(ctx, plat, label, groups, users, db, bot)
		if err != nil {
			return "", err
		}
		if resolved == "" {
			return "", fmt.Errorf("无法确定 %s 接收通道，请用 --chat 指定", label)
		}
		return resolved, nil
	}
	if _, isUser := users[chatID]; isUser && bot != nil {
		dmID, dmErr := bot.OpenDM(ctx, chatID)
		if dmErr != nil {
			return "", fmt.Errorf("创建 %s 私聊通道失败：%w", label, dmErr)
		}
		if dmID != "" {
			chatID = dmID
		}
	}
	return chatID, nil
}

func pickDiscordRecipientChat(ctx context.Context, cfg config.Config, db *store.Store, bot discordDMClient) (string, error) {
	return pickVerifiedDMRecipientChat(ctx, platform.Discord, "Discord", cfg.DiscordGroups, cfg.DiscordUsers, db, bot)
}

func pickVerifiedDMRecipientChat(ctx context.Context, plat, label string, groups, users map[string]struct{}, db *store.Store, bot discordDMClient) (string, error) {
	var verifyErr error
	if db != nil {
		if known, err := db.KnownChats(ctx, plat); err == nil {
			for _, candidate := range known {
				if hasID(groups, candidate) || store.IsPlatformGroupChatID(plat, candidate) || db.IsGroupChat(ctx, plat, candidate) {
					continue
				}
				if bot != nil {
					isDM, dmErr := bot.IsDMChannel(ctx, candidate)
					if dmErr != nil {
						verifyErr = dmErr
						continue
					}
					if !isDM {
						_ = db.RegisterGroupChats(ctx, plat, candidate)
						continue
					}
				}
				return candidate, nil
			}
		}
	}
	if uid := firstAllowedUser(users); uid != "" && bot != nil {
		dmID, dmErr := bot.OpenDM(ctx, uid)
		if dmErr != nil {
			return "", fmt.Errorf("创建 %s 私聊通道失败：%w", label, dmErr)
		}
		return dmID, nil
	}
	if verifyErr != nil {
		return "", fmt.Errorf("校验 %s 私聊频道失败（可稍后重试）：%w", label, verifyErr)
	}
	return "", nil
}

func hasKnownChat(ctx context.Context, db *store.Store, plat, id string) bool {
	if db == nil || store.IsPlatformGroupChatID(plat, id) || db.IsGroupChat(ctx, plat, id) {
		return false
	}
	known, err := db.KnownChats(ctx, plat)
	if err != nil {
		return false
	}
	for _, k := range known {
		if k == id {
			return true
		}
	}
	return false
}

func pickRecipientChat(ctx context.Context, db *store.Store, plat string, allowed map[string]struct{}) string {
	if db != nil {
		if known, err := db.KnownChats(ctx, plat); err == nil {
			for _, id := range known {
				if store.IsPlatformGroupChatID(plat, id) || db.IsGroupChat(ctx, plat, id) {
					continue
				}
				if plat == platform.Telegram && len(allowed) > 0 && !hasID(allowed, id) {
					continue
				}
				return id
			}
		}
	}
	return firstAllowedUser(allowed)
}

func firstAllowedUser(allowed map[string]struct{}) string {
	if len(allowed) == 0 {
		return ""
	}
	ids := make([]string, 0, len(allowed))
	for id := range allowed {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids[0]
}
