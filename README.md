# agent-bot

English | [简体中文](README_zh-CN.md)

A unified personal AI assistant gateway for **Telegram**, **Discord**, **Slack**, **Feishu (Lark)**, and **DingTalk**, distributed as a single Go binary with polymorphic drivers for **Grok CLI (`grok`)**, **OpenAI Codex CLI (`codex`)**, **Google Antigravity CLI (`agy`)**, and **OpenCode CLI (`opencode`)** (`BOT_ENGINE=grok|codex|antigravity|opencode`).

`agent-bot` unifies the former `grok-bot` and `codex-bot` codebases into one shared core with native Google Antigravity CLI and OpenCode CLI support: cross-platform session handoff, topic/thread-level group isolation, interactive in-chat high-risk approval, one-click project workspace switching, reusable role presets, same-engine session export/import & operation audit, long-term memory, OS-native multi-slot scheduled tasks with per-task topic routing, guarded local script execution, MCP server management, US/UK pronunciation audio & multimodal images, SSRF-safe link prefetching, directory write allowlists, and zero-privilege self-upgrades are maintained once, while CLI differences are isolated behind polymorphic interfaces in `internal/engine`.

---

## Key Features

- **Quad-Engine Polymorphic Driver (`BOT_ENGINE=grok|codex|antigravity|opencode`)**: One compiled binary drives Grok CLI (`grok`), OpenAI Codex CLI (`codex`), Google Antigravity CLI (`agy`), or OpenCode CLI (`opencode` — supporting 75+ BYOK & local providers such as DeepSeek, GLM, Kimi, and Ollama), with backward-compatible support for `GROK_*` / `CODEX_*` / `AGY_*` / `OPENCODE_*` environment variables.
- **Auto-Latest Model Tracking & Global Switch (`DEFAULT_MODEL=auto`)**: Probes the backend CLI on startup (`Default -> Current -> Names[0]`) and auto-heals deprecated session models on the fly (never auto-downgrading on rate limits or quota exhaustion, for AI subscription ToS compliance). Admins can switch the default model and all private/group/topic sessions at once via `/model all <model>`.
- **Five-Platform Outbound Long-Connection Gateway & Topic/Thread Isolation**: Connect **Telegram** (Long Polling + Forum Topics), **Discord** (Gateway WebSocket + Threads), **Slack** (Socket Mode `SLACK_BOT_TOKEN` + `SLACK_APP_TOKEN` + `thread_ts`), **Feishu / Lark** (WebSocket Long-Connection `FEISHU_APP_ID` + `FEISHU_APP_SECRET` + Topic/Thread), and **DingTalk** (Stream Mode `DINGTALK_CLIENT_ID` + `DINGTALK_CLIENT_SECRET`) simultaneously without any public IP, domain, TLS certificate, or inbound webhook port. Different topics/threads inside the same group maintain isolated conversation contexts, models, presets, projects, background tasks (`/bg`), and multi-agent discussion rooms.
- **Interactive In-Chat High-Risk Approval (`✅ Allow Once / 🔓 Allow for Session / ❌ Deny`)**: When an agent triggers a high-risk command (`git push`, `git reset --hard`, `rm`, destructive `docker` or `systemctl` actions, etc.) or an out-of-scope file write (outside `/dir` grants, while protected `DenyPaths` like `.env`, `bot.db`, SSH keys, and `auth.json` remain strictly hard-blocked), `agent-bot` pauses the operation, suspends the idle watchdog, and pops up mobile-friendly confirmation buttons out-of-band without deadlocking the chat queue. Session-level grants follow Least Privilege (scoped per risk rule or target parent directory) and reset automatically on `/reset`, `/new`, session switch, or project switch.
- **One-Click Project Workspaces (`/project`) & Role Presets (`/preset`)**:
  - Pre-register named project aliases with read-only or read-write policies (`/project add <alias> [ro|rw] </abs/path>`) and switch per chat/topic via `/project use <alias> [--keep]` without mutating or polluting your repositories with CLI config files.
  - Switch built-in (`reviewer`, `architect`, `brief`, `translator`, `/tutor`) or custom role presets (`/preset add <name> [Title ::] <prompt>`) per chat/topic, or assign distinct personas to sibling bots in multi-agent group chats (e.g., `/preset@codex_bot use reviewer`).
- **Same-Engine Session Export/Import & Operation Audit (`/export`, `/import`, `/audit`)**:
  - Export redacted conversation transcripts as `.agentbot.md` files with YAML Frontmatter (`/export`); `/import` enforces **strict same-engine binding** (`codex` exports can only be imported by `codex`; `antigravity` exports only by `antigravity`), restoring native local sessions or seeding cross-machine history cleanly without ever escalating `/shell` or `/dir` permissions.
  - Automatically logs redacted file writes, shell tool commands, permission toggles, workspace switches, global model updates, and approval decisions, queryable anytime via `/audit [today|shell|write|perm|project|approval|export]`.
- **Multimodal & Compliant Two-Way Voice Tutor**: Understands uploaded images, documents, and inbound voice notes (via standard OpenAI/Groq Whisper-compatible `STT_API_KEY` or native Antigravity audio reading), synthesizes outbound speech via standard OpenAI-compatible `/v1/audio/speech` (`TTS_API_KEY`) for `/voice` and `/tutor`, and supports Free Dictionary word pronunciation (`agentbot__pronounce`), AI image generation, and SSRF-safe web images (`agentbot__send_web_image`).
- **Human-Directed Multi-Agent Group Chat (`/group`) & Async Background Tasks (`/bg`)**: Enforces single-owner account binding (`ALLOWED_USER_ID`) and uses a local SQLite WAL group bus (`GROUP_BUS_DIR`) for explicit human `@mention` routing across `grok`, `codex`, `antigravity`, and `opencode` (no automatic roundtable polling or AI-to-AI chaining, with `GROUP_TRAINING_OPT_OUT` / commercial API-key isolation for cross-provider outputs). Long-running tasks run asynchronously via `/bg`.
- **Pure OS-Driven Scheduled Tasks with Per-Task Topic Routing (`/task`, `/dest`)**: AI is used only interactively at creation/update time to translate natural language into OS schedule rules; Linux `crontab`, macOS `launchd`, and Windows Task Scheduler execute static reminders and `SCRIPT_DIRS` scripts directly with zero trigger-time AI calls (optional opt-in `/task ai` minimal single-turn model pings are disabled by default unless `ALLOW_TASK_AI=true`), supporting multi-slot schedules, platform filters (`-p`), per-task named topic destinations (`-d`, `/task dest`), and `agent-bot send` piping.
- **Zero-Privilege Self-Upgrade (`/upgrade`)**:
  - Each service user runs its own writable copy of the binary (e.g., `/home/grok/bin/agent-bot`, `/home/codex/bin/agent-bot`, `/home/antigravity/bin/agent-bot`) with zero `sudo` or `root` privileges required at runtime.
  - Running `/upgrade` inspects bot and CLI versions plus directory write permissions and presents version-locked confirmation buttons (`/upgrade confirm <bot|cli|all> <tag>`), alongside `/upgrade run [all|bot|cli]` and `/upgrade auto [on|off]` for idle daily auto-upgrades.
  - Enforces official HTTPS host allowlists, constant-time SHA-256 / SHA-512 checksum verification, ELF/PE/Mach-O executable magic checks, sanitized `--version` smoke tests, live SQLite backups, `.prev` automatic rollback, and `syscall.Exec` in-place restart (falling back to exit code `42` for `systemd`).

---

## Debian Multi-User Deployment Guide (`grok` + `codex` + `antigravity` + `opencode`)

The recommended Debian/Ubuntu layout uses a **`systemd` template unit + per-user binary copies**:

| Service Unit | Linux User | Binary Path (User-Owned for Self-Upgrade) | Environment File | Data Directory (`DATA_DIR`) |
| :--- | :--- | :--- | :--- | :--- |
| `agent-bot@grok` | `grok` | `/home/grok/bin/agent-bot` | `/etc/agent-bot/grok.env` | `/home/grok/.local/share/agent-bot` |
| `agent-bot@codex` | `codex` | `/home/codex/bin/agent-bot` | `/etc/agent-bot/codex.env` | `/home/codex/.local/share/agent-bot` |
| `agent-bot@antigravity` | `antigravity` | `/home/antigravity/bin/agent-bot` | `/etc/agent-bot/antigravity.env` | `/home/antigravity/.local/share/agent-bot` |
| `agent-bot@opencode` | `opencode` | `/home/opencode/bin/agent-bot` | `/etc/agent-bot/opencode.env` | `/home/opencode/.local/share/agent-bot` |

### 1. Install Binaries into User Directories

Use the provided helper script to download the latest release, verify `SHA256SUMS`, and install into each user's `~/bin/agent-bot`:

```bash
sudo bash deploy/install-user-bin.sh grok codex antigravity opencode
```

Or build from source and install manually:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=v0.7.1" -o agent-bot ./cmd/agent-bot

sudo install -d -m 0755 -o grok -g grok /home/grok/bin
sudo install -m 0755 -o grok -g grok ./agent-bot /home/grok/bin/agent-bot

sudo install -d -m 0755 -o codex -g codex /home/codex/bin
sudo install -m 0755 -o codex -g codex ./agent-bot /home/codex/bin/agent-bot

sudo install -d -m 0755 -o antigravity -g antigravity /home/antigravity/bin
sudo install -m 0755 -o antigravity -g antigravity ./agent-bot /home/antigravity/bin/agent-bot
```

> **Note (Codex)**: To allow privilege-free in-chat CLI upgrades, configure a user-local npm global prefix for `codex`:
> ```bash
> sudo -iu codex mkdir -p /home/codex/.npm-global
> sudo -iu codex npm config set prefix '/home/codex/.npm-global'
> sudo -iu codex npm install -g @openai/codex@latest
> ```
>
> **Note (Antigravity `agy`)**: Install the official CLI to `~/.local/bin/agy` under the `antigravity` user and complete one interactive sign-in (or set `GEMINI_API_KEY` with `"modelProvider": "gemini"` in `~/.gemini/antigravity-cli/settings.json`). `agent-bot` automatically configures `.agents/mcp_config.json` and `.agents/hooks.json` in the workspace to enforce `/dir` and `/shell` security policies:
> ```bash
> sudo -iu antigravity bash -c 'curl -fsSL https://antigravity.google/cli/install.sh | bash'
> sudo -iu antigravity ~/.local/bin/agy
> ```
>
> **Note (OpenCode `opencode`)**: Install `@opencode/cli` into a user-local npm prefix (or via the official OpenCode installer) under the `opencode` user and run `opencode auth login` once for your chosen provider(s):
> ```bash
> sudo -iu opencode mkdir -p /home/opencode/.npm-global
> sudo -iu opencode npm config set prefix '/home/opencode/.npm-global'
> sudo -iu opencode npm install -g @opencode/cli@latest --foreground-scripts
> sudo -iu opencode /home/opencode/.npm-global/bin/opencode auth login
> ```

### 2. Configure Environment Files

```bash
sudo install -d -m 0755 /etc/agent-bot
sudo cp deploy/grok.env.example /etc/agent-bot/grok.env
sudo cp deploy/codex.env.example /etc/agent-bot/codex.env
sudo cp deploy/antigravity.env.example /etc/agent-bot/antigravity.env
sudo cp deploy/opencode.env.example /etc/agent-bot/opencode.env

# Restrict each env file to its respective service user
sudo chown root:grok /etc/agent-bot/grok.env && sudo chmod 0640 /etc/agent-bot/grok.env
sudo chown root:codex /etc/agent-bot/codex.env && sudo chmod 0640 /etc/agent-bot/codex.env
sudo chown root:antigravity /etc/agent-bot/antigravity.env && sudo chmod 0640 /etc/agent-bot/antigravity.env
sudo chown root:opencode /etc/agent-bot/opencode.env && sudo chmod 0640 /etc/agent-bot/opencode.env
```

Edit `/etc/agent-bot/*.env` with your placeholder-replaced `TELEGRAM_BOT_TOKEN`, `DISCORD_BOT_TOKEN`, and single owner `ALLOWED_USER_ID` (multi-user sharing is disabled for AI terms compliance; never commit real secrets or `.env` files). Leave `DEFAULT_MODEL=auto` (or empty / `latest`) to follow each CLI's latest default model automatically, or set an explicit model slug to pin it.

> **Optional: Multi-Agent Group Bus (`GROUP_BUS_DIR`) & Inbound Voice (`STT_API_KEY`)**
> To let `grok`, `codex`, and `antigravity` converse with each other in the same Telegram group or Discord channel while keeping per-user isolation, create a shared group directory:
> ```bash
> sudo groupadd -f agentbot-group
> sudo usermod -aG agentbot-group grok
> sudo usermod -aG agentbot-group codex
> sudo usermod -aG agentbot-group antigravity
> sudo install -d -m 2770 -o root -g agentbot-group /var/lib/agent-bot-group
> ```
> Set `GROUP_BUS_DIR=/var/lib/agent-bot-group` (and optionally `STT_API_KEY=your_stt_api_key_here`) in all three `/etc/agent-bot/*.env` files, add the bots to your group (disable `/setprivacy` in `@BotFather` or promote them to group admins on Telegram; enable `Message Content Intent` in Discord Developer Portal), and send `/group on` in the group.

### 3. Enable and Start `systemd` Template Services

```bash
sudo cp deploy/agent-bot@.service /etc/systemd/system/agent-bot@.service
sudo systemctl daemon-reload

sudo systemctl enable --now agent-bot@grok
sudo systemctl enable --now agent-bot@codex
sudo systemctl enable --now agent-bot@antigravity

# Inspect service health and logs
sudo systemctl status agent-bot@grok agent-bot@codex agent-bot@antigravity
sudo journalctl -u agent-bot@antigravity -f
```

---

## Seamless Migration from `grok-bot` / `codex-bot`

`agent-bot` preserves 100% SQLite schema compatibility (sessions, long-term memory, scheduled tasks, settings), transparently maps legacy sandbox profile names (`grokbot` / `codexbot` -> `agentbot`) when resuming or restoring sessions, and cleans up legacy `# BEGIN GROK-BOT TASKS` / `# BEGIN CODEX-BOT TASKS` crontab blocks automatically:

1. Back up your existing data directory before stopping the legacy service (e.g., `cp -a /var/lib/grok-tg-bot /home/grok/.local/share/agent-bot` and fix ownership `chown -R grok:grok /home/grok/.local/share/agent-bot`).
2. Copy existing settings into `/etc/agent-bot/grok.env` (`BOT_ENGINE=grok`) and `/etc/agent-bot/codex.env` (`BOT_ENGINE=codex`).
3. Disable the legacy unit and enable `agent-bot@grok` / `agent-bot@codex`.
4. Existing scripts calling `$GROK_BOT_BIN send` or `$CODEX_BOT_BIN send` keep working unmodified (`agent-bot` exports `AGENT_BOT_BIN`, `GROK_BOT_BIN`, and `CODEX_BOT_BIN`).

---

## Chat Commands

| Command | Description |
| :--- | :--- |
| `/status` | Show `agent-bot` and backend CLI versions, active model, session, bound project, role preset, scheduled tasks, auto-upgrade status, and MCP overview |
| `/upgrade` | Check updates and binary write permissions, then return a version-locked upgrade panel |
| `/upgrade run [all\|bot\|cli]` | Run an immediate upgrade without the panel (auto-backs up SQLite, verifies checksums, and restarts in place) |
| `/upgrade auto [on\|off]` | View, enable, or disable idle daily auto-upgrades (default `04:30`) |
| `/model [name \| all <name> \| fallback <m1,m2\|clear>]` | Switch current chat/topic model, update default + all sessions globally (`all`), or configure 429 rate-limit fallback models |
| `/project [add <alias> [ro\|rw] <path> \| use <alias> [--keep] \| off \| del <alias>]` | Register and switch per-chat/topic project workspaces & read/write policies in one tap |
| `/preset [use <name> \| add <name> [Title ::] <prompt> \| off \| del <name>]` | Switch built-in (`reviewer`, `architect`, `brief`, `translator`) or custom role presets per chat/topic or per bot in groups |
| `/bg [prompt \| list \| stop <id> \| continue <id> \| resume]` | Run or manage asynchronous background tasks without blocking foreground chat |
| `/continue [note]` | Continue a previous turn paused by execution timeout or tool turn limits |
| `/new [title]` / `/sessions` | Archive the current session and start fresh / browse or hand off sessions across all 5 platforms |
| `/export [id]` / `/import` | Export redacted session Markdown with engine lock / restore a session exported by the **same engine** |
| `/audit [today \| N \| shell\|write\|perm\|project\|approval \| export]` | Inspect or export redacted audit logs of file writes, shell commands, permission changes, and risk approvals |
| `/memory` | Manage cross-platform shared long-term memory (persists across `/reset`) |
| `/voice [auto\|on\|tutor\|off]` | Switch two-way voice intercom and spoken-English tutor mode (outbound sentence TTS requires standard `TTS_API_KEY`) |
| `/group` | Enable and manage human-directed `@mention` multi-agent group chat and cross-provider context isolation |
| `/task` / `/dest` | Manage pure OS-driven scheduled reminders & script tasks (plus opt-in `/task ai` minimal model pings when `ALLOW_TASK_AI=true`) and bind per-task group/topic destinations |
| `/mcp` | List, diagnose (`doctor`), add, enable/disable, or remove MCP servers |
| `/usage` / `/quota` | Check allowance windows, local rolling token ledger (Today / 7d / 30d), and recent turn token usage |
| `/dir` / `/shell` | Manage sandbox writable directory allowlists / toggle server shell execution permission (high-risk operations prompt interactive `/approve` buttons) |
| `/stop` / `/reset` | Abort the active turn and queued messages / clear current conversation context and session-scoped risk grants |

---

## Development & Verification

```bash
# Run all unit tests
go test -mod=readonly ./...

# Build for the current platform
go build -mod=readonly -trimpath -o agent-bot ./cmd/agent-bot

# Check version and CLI push flags
./agent-bot --version
./agent-bot --help
```
