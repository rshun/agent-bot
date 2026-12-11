# agent-bot

[English](README.md) | 简体中文

统一的 **Telegram / Discord / Slack / 飞书 (Feishu/Lark) / 钉钉 (DingTalk)** 私人 AI 助手网关，基于 Go 单二进制构建，内置 **Grok CLI**、**Codex CLI**、**Antigravity CLI (`agy`)** 与 **OpenCode CLI (`opencode`)** 四引擎驱动（`BOT_ENGINE=grok|codex|antigravity|opencode`）。

`agent-bot` 将原 `grok-bot` 与 `codex-bot` 的全部功能融合为同一套代码基线，并原生支持 Google Antigravity CLI 与 OpenCode CLI：公共能力（跨平台会话接力、群内话题/Thread 级会话隔离、高风险操作聊天内交互审批、项目工作区一键切换、角色预设、同引擎会话导出导入与操作审计、长期记忆、多时段原生定时任务与按条独立话题路由、本地受控脚本执行、MCP 管理、语音标准发音与多模态配图、SSRF 安全外链摘要、权限隔离与零特权自升级）只维护一份；底层 CLI 差异通过 `internal/engine` 多态接口隔离。

---

## 核心特性

- **四引擎多态驱动 (`BOT_ENGINE=grok|codex|antigravity|opencode`)**：同一编译产物既可驱动 Grok CLI（`grok`）、OpenAI Codex CLI（`codex`）、Google Antigravity CLI（`agy`），也可驱动开源多模型底座 OpenCode CLI（`opencode`，支持 DeepSeek、GLM、Kimi、Ollama 等 75+ 提供商），同时完整兼容 `GROK_*` / `CODEX_*` / `AGY_*` / `OPENCODE_*` 环境变量。
- **模型自动跟随、全局一键切换与 429 自动降级 (`DEFAULT_MODEL=auto` / `FALLBACK_MODELS`)**：启动阶段自动探测底层 CLI 最新默认模型并在旧模型下线时自动自愈；支持管理员通过 `/model all <模型名>` 一键切换默认模型及全部私聊/群聊/话题会话，并支持配置备用模型降级链（`FALLBACK_MODELS=m1,m2` 或 `/model fallback <m1,m2>`），主模型触发 `429` 限流或额度耗尽时自动按序接管（主模型进入 5 分钟冷却避让）并在回复末尾附简短提示，不中断工作流。
- **五平台免公网 IP 出站长连接与群内「话题 / Thread」级会话隔离**：同时支持 **Telegram**（Long Polling + Forum Topics 话题群）、**Discord**（Gateway WebSocket + 子区/Thread）、**Slack**（Socket Mode：`SLACK_BOT_TOKEN` + `SLACK_APP_TOKEN` + `thread_ts`）、**飞书 / Lark**（长连接模式：`FEISHU_APP_ID` + `FEISHU_APP_SECRET` + 话题回复）与 **钉钉**（Stream 模式：`DINGTALK_CLIENT_ID` + `DINGTALK_CLIENT_SECRET`），全程无需公网 IP、域名或反向代理；同一群组内的不同话题/子区拥有各自独立的上下文、模型、角色预设、项目绑定、后台任务（`/bg`）与多 Agent 圆桌讨论室，并行推进多个项目互不串台。
- **高风险操作的「聊天内交互审批」(`✅ 允许一次 / 🔓 本会话允许 / ❌ 拒绝`)**：当底层触发高风险命令（如 `git push`、`git reset --hard`、`rm` 文件删除、`docker` 破坏性清理、`systemctl stop/disable` 等）或越界写入未授权目录（`.env`、`bot.db`、私钥、`auth.json` 等核心敏感禁区仍硬性拒绝、绝不弹框放行）时，自动挂起空闲超时计时并在聊天窗口弹出交互确认按钮，旁路实时处理无队列死锁，手机点一下即可放行或拦截；「本会话允许」严格按同规则或同父目录最小权限生效，执行 `/reset`、`/new`、切换会话或切换项目后自动失效。
- **项目工作区一键切换 (`/project`) 与角色预设 (`/preset`)**：
  - 支持预先登记常用项目别名与读写策略（`/project add <别名> [ro|rw] <绝对路径>`），按会话/话题发送 `/project use <别名> [--keep]` 一键绑定读写权限与主工作目录上下文，不篡改或污染业务 Git 仓库。
  - 在 `/tutor` 之外内置 `reviewer`（代码评审官）、`architect`（系统架构师）、`brief`（极简汇报）、`translator`（双语精译）并支持自定义预设（`/preset add <名称> [标题 ::] <提示词>`）；多 Bot 群聊中可通过 `/preset@某Bot use reviewer` 给不同实例分配固定角色分工。
- **同引擎绑定会话导出/导入与轻量操作审计 (`/export` / `/import` / `/audit`)**：
  - `/export` 一键将脱敏后的对话导出为带 YAML Frontmatter 的 `.agentbot.md` 文件发回聊天；`/import` **严格强制同引擎绑定**（`codex` 导出的记录仅允许 `codex` 导入，`antigravity` 导出的仅允许 `antigravity` 导入），支持本机原生会话直接激活与跨机器上下文种子无缝续聊，且绝不自动越权开启 `/shell` 或 `/dir`。
  - 自动脱敏记录 Bot 执行过的写文件、Shell 命令、权限开关、项目切换、全局模型变更与高风险审批决策，随时通过 `/audit [today|shell|write|perm|project|approval|export]` 查询或导出审计报告。
- **多模态与双向语音外教**：支持图片/文档上传理解、入站语音条识别（对接 OpenAI/Groq Whisper 兼容接口，Antigravity 引擎支持原生音频直读兜底）、发语音默认「文字+语音」双回与 `/tutor` 随身英语口语纠错外教模式，以及标准美音/英音语音合成条（`agentbot__pronounce`）、AI 生图与合规联网配图（`agentbot__send_web_image`）。
- **多 Agent 群聊圆桌互通 (`/group`) 与异步后台任务 (`/bg`)**：内置基于 SQLite WAL 的本地共享群组总线（`GROUP_BUS_DIR`），破除 Telegram 群内 Bot 互不可见限制，支持四引擎在同一群/话题内智能圆桌或 `@` 点名接力讨论；长耗时任务可通过 `/bg` 转入后台异步运行，跑完自动推送且支持引用回复多轮交互。
- **系统原生定时任务与按条独立话题推送 (`/task` / `/dest`)**：自动对接 Linux `crontab`、macOS `launchd`、Windows `Task Scheduler`，支持一日多时段（如 `每天 09:30, 15:00`）、单平台定向推送（`-p tg|dc|slack|feishu|dingtalk`）、**每条任务单独指定推送群/话题位置**（如任务 1 发到 Telegram「技术」话题、Amazon 通知发到「Amazon」话题，支持自动发现话题名、`/dest bind <名称>`、`-d <名称|here>`、`/task dest <编号> <名称|here|dm>` 及自然语言指定，`/task list` 直接显示目的地）以及 `agent-bot send` 管道推送。
- **零特权安全自升级 (`/upgrade`)**：
  - 每个服务用户在各自目录拥有独立的二进制副本（如 `/home/grok/bin/agent-bot`、`/home/codex/bin/agent-bot` 与 `/home/antigravity/bin/agent-bot`），全程无需 `sudo` 或 `root` 权限。
  - 默认 `/upgrade` 先展示版本与写权限检查面板，提供带版本锁的确认按钮（`/upgrade confirm <bot|cli|all> <tag>`）；同时支持 `/upgrade run [all|bot|cli]` 直跑与 `/upgrade auto [on|off]` 每日定时自动升级。
  - 内置官方下载源 HTTPS 白名单、常量时间 SHA-256 / SHA-512 校验、可执行文件魔数（ELF/PE/Mach-O）校验、`--version` 脱敏环境冒烟自检、SQLite 在线备份、`.prev` 自动回滚与 `syscall.Exec` 平滑进程切换（失败退回退出码 `42` 交由 `systemd` 拉起）。

---

## Debian 多用户部署指南（`grok` + `codex` + `antigravity` + `opencode`）

推荐在 Debian / Ubuntu 服务器上采用 **`systemd` 模板单元 + 每用户独立二进制副本** 架构：

| 实例服务名 | Linux 运行用户 | 二进制路径（用户自有，支持零特权自升级） | 环境配置文件 | 数据目录 (`DATA_DIR`) |
| :--- | :--- | :--- | :--- | :--- |
| `agent-bot@grok` | `grok` | `/home/grok/bin/agent-bot` | `/etc/agent-bot/grok.env` | `/home/grok/.local/share/agent-bot` |
| `agent-bot@codex` | `codex` | `/home/codex/bin/agent-bot` | `/etc/agent-bot/codex.env` | `/home/codex/.local/share/agent-bot` |
| `agent-bot@antigravity` | `antigravity` | `/home/antigravity/bin/agent-bot` | `/etc/agent-bot/antigravity.env` | `/home/antigravity/.local/share/agent-bot` |
| `agent-bot@opencode` | `opencode` | `/home/opencode/bin/agent-bot` | `/etc/agent-bot/opencode.env` | `/home/opencode/.local/share/agent-bot` |

### 1. 安装二进制到各运行用户目录

可直接使用仓库提供的安装脚本自动下载最新 Release、校验 `SHA256SUMS` 并分别写入对应用户的 `~/bin/agent-bot`：

```bash
sudo bash deploy/install-user-bin.sh grok codex antigravity opencode
```

或手动编译并分发到各用户目录：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=v0.7.0" -o agent-bot ./cmd/agent-bot

sudo install -d -m 0755 -o grok -g grok /home/grok/bin
sudo install -m 0755 -o grok -g grok ./agent-bot /home/grok/bin/agent-bot

sudo install -d -m 0755 -o codex -g codex /home/codex/bin
sudo install -m 0755 -o codex -g codex ./agent-bot /home/codex/bin/agent-bot

sudo install -d -m 0755 -o antigravity -g antigravity /home/antigravity/bin
sudo install -m 0755 -o antigravity -g antigravity ./agent-bot /home/antigravity/bin/agent-bot
```

> **提示（Codex）**：为了让底层 CLI 也能在聊天内零特权升级，建议在 `codex` 用户下将 npm 全局前缀设为用户目录：
> ```bash
> sudo -iu codex mkdir -p /home/codex/.npm-global
> sudo -iu codex npm config set prefix '/home/codex/.npm-global'
> sudo -iu codex npm install -g @openai/codex@latest
> ```
>
> **提示（Antigravity `agy`）**：在 `antigravity` 用户下安装官方 CLI 到 `~/.local/bin/agy` 并完成一次交互登录（或配置 `GEMINI_API_KEY` + `~/.gemini/antigravity-cli/settings.json` 中的 `"modelProvider": "gemini"`），`agent-bot` 会在工作区自动挂载 `.agents/mcp_config.json` 与 `.agents/hooks.json` 实施 `/dir` 与 `/shell` 权限门控：
> ```bash
> sudo -iu antigravity bash -c 'curl -fsSL https://antigravity.google/cli/install.sh | bash'
> sudo -iu antigravity ~/.local/bin/agy
> ```
>
> **提示（OpenCode `opencode`）**：在 `opencode` 用户下将 npm 全局前缀设为用户目录并安装 `@opencode/cli`，完成一次提供商登录（如 DeepSeek、OpenAI、Anthropic 或配置本地 Ollama），`agent-bot` 会在工作区自动维护受管 `opencode.json` 与 `AGENTS.md` 实施权限门控与零特权 `/upgrade`：
> ```bash
> sudo -iu opencode mkdir -p /home/opencode/.npm-global
> sudo -iu opencode npm config set prefix '/home/opencode/.npm-global'
> sudo -iu opencode npm install -g @opencode/cli@latest --foreground-scripts
> sudo -iu opencode /home/opencode/.npm-global/bin/opencode auth login
> ```

### 2. 配置环境变量文件

```bash
sudo install -d -m 0755 /etc/agent-bot
sudo cp deploy/grok.env.example /etc/agent-bot/grok.env
sudo cp deploy/codex.env.example /etc/agent-bot/codex.env
sudo cp deploy/antigravity.env.example /etc/agent-bot/antigravity.env
sudo cp deploy/opencode.env.example /etc/agent-bot/opencode.env

# 仅允许对应服务用户读取各自配置文件
sudo chown root:grok /etc/agent-bot/grok.env && sudo chmod 0640 /etc/agent-bot/grok.env
sudo chown root:codex /etc/agent-bot/codex.env && sudo chmod 0640 /etc/agent-bot/codex.env
sudo chown root:antigravity /etc/agent-bot/antigravity.env && sudo chmod 0640 /etc/agent-bot/antigravity.env
sudo chown root:opencode /etc/agent-bot/opencode.env && sudo chmod 0640 /etc/agent-bot/opencode.env
```

编辑 `/etc/agent-bot/*.env`，填入各自的 `TELEGRAM_BOT_TOKEN`、`DISCORD_BOT_TOKEN` 与 `ALLOWED_USER_IDS`（切勿将真实密钥提交到代码库）。`DEFAULT_MODEL` 默认设为 `auto`（留空或填 `latest` 同样生效），启动时会自动跟随底层 CLI 的最新默认模型；如需固定版本也可填入具体模型名。

> **可选：开启多 Agent 群聊共享总线（`GROUP_BUS_DIR`）与双向语音（`STT_API_KEY`）**
> 若希望 `grok`、`codex`、`antigravity` 三个独立服务在同一个 Telegram 群组或 Discord 频道中互相看见并接力聊天，可创建一个共享用户组与目录：
> ```bash
> sudo groupadd -f agentbot-group
> sudo usermod -aG agentbot-group grok
> sudo usermod -aG agentbot-group codex
> sudo usermod -aG agentbot-group antigravity
> sudo install -d -m 2770 -o root -g agentbot-group /var/lib/agent-bot-group
> ```
> 然后在三个 `/etc/agent-bot/*.env` 中均设置 `GROUP_BUS_DIR=/var/lib/agent-bot-group`（及可选的 `STT_API_KEY=your_stt_api_key_here`），将三个 Bot 拉入群并设为群管理员（或关闭 `@BotFather` `/setprivacy`；Discord 需在开发者后台开启 `Message Content Intent`），在群内发送 `/group on` 即可开启互通。

### 3. 注册并启动 `systemd` 模板服务

```bash
sudo cp deploy/agent-bot@.service /etc/systemd/system/agent-bot@.service
sudo systemctl daemon-reload

sudo systemctl enable --now agent-bot@grok
sudo systemctl enable --now agent-bot@codex
sudo systemctl enable --now agent-bot@antigravity

# 查看运行状态与日志
sudo systemctl status agent-bot@grok agent-bot@codex agent-bot@antigravity
sudo journalctl -u agent-bot@antigravity -f
```

---

## 从旧版 `grok-bot` / `codex-bot` 平滑迁移

`agent-bot` 的 SQLite 表结构（会话、长期记忆、定时任务、设置项）与旧项目完全兼容，启动或切回历史会话时会自动完成增量列迁移、将旧沙箱配置名（`grokbot` / `codexbot`）透明映射为 `agentbot`，并自动清理旧 `# BEGIN GROK-BOT TASKS` / `# BEGIN CODEX-BOT TASKS` crontab 块：

1. 停止旧服务前先备份原数据目录（例如 `cp -a /var/lib/grok-tg-bot /home/grok/.local/share/agent-bot` 并修正属主 `chown -R grok:grok /home/grok/.local/share/agent-bot`）。
2. 将原 `.env` 中的配置迁入 `/etc/agent-bot/grok.env`（加上 `BOT_ENGINE=grok`）与 `/etc/agent-bot/codex.env`（加上 `BOT_ENGINE=codex`）。
3. 停用旧单元并启用 `agent-bot@grok` / `agent-bot@codex`。
4. 原有外部脚本中使用的 `$GROK_BOT_BIN send` 或 `$CODEX_BOT_BIN send` 无需修改即可继续工作（`agent-bot` 会同时注入 `AGENT_BOT_BIN`、`GROK_BOT_BIN`、`CODEX_BOT_BIN`）。

---

## 常用聊天指令

| 指令 | 说明 |
| :--- | :--- |
| `/status` | 查看 `agent-bot` 与底层 CLI 版本、当前模型、会话、绑定项目、角色预设、定时任务、自动升级状态与 MCP 概览 |
| `/upgrade` | 检查 `agent-bot` 与底层 CLI 更新及目录写权限，返回带版本锁确认按钮的升级面板 |
| `/upgrade run [all\|bot\|cli]` | 跳过面板直接执行一键升级（自动在线备份 SQLite、校验校验和并平滑重启） |
| `/upgrade auto [on\|off]` | 查看、开启或关闭每日定时自动升级（默认每天 `04:30` 空闲时执行） |
| `/model [名称 \| all <名称> \| fallback <m1,m2\|clear>]` | 查看或切换当前会话/话题模型；`all` 一键全局切换全部会话；`fallback` 配置 429 限流备用模型链 |
| `/project [add <别名> [ro\|rw] <路径> \| use <别名> [--keep] \| off \| del <别名>]` | 预先登记项目别名并按会话/话题一键切换工作区目录与读写权限 |
| `/preset [use <名称> \| add <名称> [标题 ::] <提示词> \| off \| del <名称>]` | 切换内置（`reviewer`、`architect`、`brief`、`translator`）或自定义角色预设，支持多 Bot 群聊按角色分工 |
| `/bg [任务指令 \| list \| stop <编号> \| continue <编号> \| resume]` | 后台异步执行或管理长耗时任务（不阻塞当前聊天，跑完自动推送） |
| `/continue [补充说明]` | 继续执行上一轮因耗时或工具轮数上限暂停的会话 |
| `/new [标题]` / `/sessions` | 归档开启新话题 / 跨五平台查看或接力切换历史会话 |
| `/export [编号]` / `/import` | 将当前或指定会话导出为脱敏 Markdown 文件 / 附带文件导入恢复**同引擎**导出的会话上下文 |
| `/audit [today \| 条数 \| shell\|write\|perm\|project\|approval \| export]` | 查看或导出写文件、Shell 命令、权限变更与高风险审批的脱敏审计记录 |
| `/memory` | 管理跨平台共享长期记忆（`/reset` 后仍保留） |
| `/voice [auto\|on\|tutor\|off]` | 切换双向语音对讲与随身口语外教模式（或用 `/tutor` 快捷开关口语纠错外教） |
| `/group` / `/discuss <议题>` | 在群组/话题开启或管理多 Agent 互聊、切换圆桌/点名模式与发起圆桌讨论 |
| `/task` / `/dest` | 自然语言或 Cron 管理原生定时任务，并支持按任务单独绑定推送群/话题位置（`/dest bind <名称>`、`/task dest <编号> <名称\|here\|dm>`） |
| `/mcp` | 查看、诊断（`doctor`）、添加、启停、删除 MCP 服务 |
| `/usage` / `/quota` | 查看订阅剩余额度窗口与最近一轮 Token 消耗 |
| `/dir` / `/shell` | 管理沙箱可写目录白名单 / 开关服务器 Shell 执行权限（高风险操作自动弹出聊天内 `/approve` 确认按钮） |
| `/stop` / `/reset` | 立即中断当前对话与排队队列 / 清空当前会话上下文及本会话高风险临时授权 |

---

## 开发与验证

```bash
# 运行全部单元测试
go test -mod=readonly ./...

# 编译当前平台二进制
go build -mod=readonly -trimpath -o agent-bot ./cmd/agent-bot

# 查看版本与命令行推送帮助
./agent-bot --version
./agent-bot --help
```
