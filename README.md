# tobee

A self-hosted personal AI agent (named after the family cat 🐾): it takes tasks from Discord, email, and its own timers, acts on them through MCP tools with a local tool-calling LLM, and keeps its memory in plain text files.

## Key Features

- **Pluggable inputs.** Discord, an IMAP inbox, scheduled jobs, and MCP resource notifications all feed one durable task queue. Sources restart on failure and can be registered at runtime.
- **MCP tool platform.** Built-in capabilities (memory, workspace, schedules, status, messaging) are MCP servers. Add third-party servers over stdio or HTTP with env vars alone. External servers are sandboxed by default.
- **One agent loop, on rails.** Each model call is schema-constrained JSON choosing one tool, so the model cannot ramble or write tool calls as text. It replies as soon as it can: a greeting is one call, and only multi-step work shows a live checklist. Tools are grouped by MCP annotations into read / write / external. Simple messages get a one-call answer. Every model output is a forced tool call.
- **Conversations that follow you.** Each person has one session across Discord, email, and other connectors. After 10 idle minutes it's saved to memory as a transcript.
- **Grounded replies.** Every change tobee makes is reported under the reply by code, deletions need your yes, and it can ask clarifying questions and resume on the answer.
- **Plain-text memory as MCP resources.** Per-user and shared folder trees under `data/memory/`, addressed as `memory://user/…` and `memory://shared/…` and read through one `resources_read` tool. No database, no vector store, no chat history.
- **Swappable model and reasoning.** The agent talks to an `llm.Model` interface; the OpenAI-compatible provider covers local and hosted backends by env. The reasoning strategy is an interface too.
- **Traceable reasoning.** Every log line is tagged `input`, `thinking`, `action`, `output`, `llm`, or `system`, and turn logs carry a task ID.

## System Design

```mermaid
flowchart LR
    user(["👤 User"])
    discordAPI[["Discord<br/>Gateway + REST"]]
    mail[["Mail server<br/>IMAP + SMTP"]]
    extMCP[["External MCP servers<br/>stdio · Streamable HTTP"]]

    subgraph host["🖥️ Prod host — Linux + Nvidia GPU (docker compose)"]
        subgraph tobee["📦 tobee — Go service"]
            direction TB
            ingest["Ingest engine<br/>sources: discord · email · schedule · mcp"]
            queue["Task queue<br/>durable · parked questions"]
            runtime["Agent runtime<br/>serial · agent loop until reply"]
            mcphost["MCP host<br/>tool catalog · trust"]
            builtin["Built-in MCP servers<br/>memory · workspace · schedule<br/>status · user · discord · email"]
            delivery["Delivery router<br/>reply to origin"]
        end
        ollama["📦 ollama<br/>GPU · /v1/chat/completions"]
        data[("/pwspool/software/tobee → /app/data<br/>tobee.db · memory · tasks")]
    end

    user <--> discordAPI
    user <--> mail
    discordAPI --> ingest
    mail --> ingest
    extMCP -. notifications .-> ingest
    ingest --> queue --> runtime
    runtime <-->|chat completions| ollama
    runtime -->|tools/call| mcphost
    mcphost --> builtin
    mcphost <--> extMCP
    runtime --> delivery
    delivery --> discordAPI
    delivery --> mail
    builtin <--> data
    queue <--> data
```

- Every input becomes an event. The ingest engine dedups events, checks sender allowlists, and queues them. One worker runs one task at a time.
- The agent reaches every capability through the MCP host. The reply to the sender is sent by code; messages anywhere else are tool calls.
- Dev points at LM Studio on the host instead of the bundled Ollama container.
- Prod can use the host's shared llama.cpp server instead of Ollama: see [Choosing the LLM backend](#choosing-the-llm-backend).

Architecture, the turn lifecycle, and trust rules are in [.claude/DESIGN.md](.claude/DESIGN.md); decisions are in [.claude/DECISIONS.md](.claude/DECISIONS.md).

## Repository Layout

| Path | What | Deploys with |
|---|---|---|
| `server/` | The agent and the infrastructure it runs on: code, prompts, Dockerfile, the compose files that start the agent, the LLM sidecar and the data volume. | `server/Jenkinsfile` |
| `web/` | The settings web app (`tobee-web`). | `web/Jenkinsfile` |
| `internal/` | Code both use: the user store and rules, the sandboxed filesystem, scope, logging. | both |

One Go module covers all three. Docker images build from the repository root.

## Local Dev Prerequisites

- **Go 1.25+** for native runs and tests.
- **Docker** with **Docker Compose v2**. The prod compose file uses `env_file` entries with `required:`.
- **An OpenAI-compatible LLM server that supports `response_format: json_schema`** (Ollama, LM Studio, vLLM, llama.cpp, OpenAI). Dev uses [LM Studio](https://lmstudio.ai/) on port 1234.
- **At least one connector:**
  - a Discord bot with the privileged **Message Content** intent enabled, and/or
  - a mailbox with IMAP and SMTP access (an app password).
- **Prod only:** Linux host with an Nvidia driver and [nvidia-container-toolkit](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html).
- **Optional:** the runtime for any stdio MCP server you add (for example Node for `npx` servers). The prod image doesn't include one.

```bash
go mod download
```

## Configuration & Environment Variables

Read from `.env` (dev) or `.env.prod` (prod compose). `server/.env.example` has every variable with comments.

| Variable | Required | Default | Purpose |
|---|---|---|---|
| `LLM_PROVIDER` | no | `openai` | LLM provider implementation. `openai` covers every OpenAI-compatible server. |
| `LLM_BASE_URL` | yes | — | OpenAI-compatible base URL including the version (`http://host:port/v1`); `/chat/completions` is appended. |
| `LLM_MODEL` | yes | — | Model name. Must support tool calling (prod: `qwen2.5:7b`). |
| `LLM_API_KEY` | no | — | Bearer token for hosted APIs. |
| `LLM_TEMPERATURE` | no | `0.1` | Keep low; every call is a structured decision. |
| `LLM_MAX_TOKENS` / `LLM_TIMEOUT` | no | `2048` / `10m` | Per-completion token cap and HTTP timeout. |
| `AGENT_STRATEGY` | no | `react` | Reasoning strategy: the tool-calling agent loop. |
| `AGENT_TURN_BUDGET` | no | `2m` | Wall-clock cap per turn, and the only hard bound on one turn's work — tool calls are not counted. |
| `GREP_BIN` | no | `grep` | Binary behind `memory_grep` / `workspace_grep`, run inside the sandbox; resolved on `PATH` unless given a path. Boot runs a real search with it and refuses to start if the results are wrong, so a variant that lacks `-I` (BusyBox) fails immediately instead of mid-turn. The image additionally asserts at build time that its `grep` is GNU. |
| `TZ` | no | UTC | IANA zone the instance thinks in — reminders, status reports, logs, and the default for new users. A user's own `<context>` uses their time zone setting. A container has no zone, so leaving this unset means UTC. |
| `DB_PATH` | no | `DATA_DIR/tobee.db` | SQLite database of users, linked accounts and settings. Shared with the web app. |
| `IDENTITY_<NAME>` | no | — | Legacy. Each entry, e.g. `discord:2643…,email:me@example.com`, is imported once at boot as a user (memory folder and session included); remove it afterwards and manage users in the web app. |
| `AGENT_REFLECT` | no | `true` | When a conversation with failures ends, draw up to 3 lessons from it into `memory://user/.tobee/lessons.md`, which is pinned into every prompt. One extra model call per such conversation. |
| `SESSION_IDLE_TIMEOUT` | no | `10m` | Inactivity before a conversation is saved to memory and a new one starts. |
| `API_ADDR` | no | `:8081` | Listen address of the backend HTTP API the web app calls (`GET /healthz`, `GET /v1/discord/install`). Set it empty to run no API server. Never published as a host port. |
| `DISCORD_TOKEN` | one connector | — | Enables the Discord connector. |
| `DISCORD_APPLICATION_ID` | no | — | The bot's public application ID. The API builds the install link from it; empty or not a 17–20 digit ID makes `/v1/discord/install` return `404 discord_not_configured`. Works while the gateway is idle. |
| `DISCORD_ALLOWED_USERS` | no | *(all)* | Comma-separated user IDs to accept. |
| `DISCORD_POLL_INTERVAL` | no | `10s` | How often to recheck whether anyone wants the gateway. It stays closed until an active user has the Discord feature on with a linked account or a pending link code, and closes again when none does. |
| `EMAIL_IMAP_ADDR` | one connector | — | Enables the email connector (`host:993` for TLS). |
| `EMAIL_SMTP_ADDR`, `EMAIL_USERNAME`, `EMAIL_PASSWORD`, `EMAIL_FROM` | with email | — | Mailbox credentials and sender address. |
| `EMAIL_ALLOWED` | with email | — | Comma-separated addresses tobee reads from and may send to. |
| `EMAIL_MAILBOX` / `EMAIL_POLL_INTERVAL` | no | `INBOX` / `1m` | Folder and poll rate. |
| `MCP_SERVER_<NAME>_COMMAND` or `_URL` | no | — | External MCP server over stdio or HTTP. Companions: `_BEARER_TOKEN`, `_ENV_<VAR>`, `_TRUSTED`, `_TIMEOUT`, `_SUBSCRIBE`, `_REPLY_TO`. |
| `WORKSPACE_AREA_<NAME>` | no | — | Host directory exposed as workspace area `<name>`. `_DESC` for a description, `_READONLY=true` to block writes. |
| `WORKSPACE_MAX_FILE_SIZE` | no | `262144` | Per-file byte cap for workspace areas. |
| `DATA_DIR` / `PROMPTS_DIR` | no | `data` / `prompts` | State and prompt roots. |
| `LOG_LEVEL` | no | `info` | `info` logs the reasoning chain; `debug` adds every prompt message and raw response. |
| `LOG_FORMAT` | no | `text` | `text` or `json`. |
| `LOG_CONTENT_LIMIT` | no | `4000` | Max bytes of content per log field; `0` = unlimited. |
| `OLLAMA_KEEP_ALIVE` | no | `5m` (Ollama) | Prod compose only. How long the model stays in VRAM. |

Prod secrets in Jenkins: `tobee-discord-token`, `tobee-discord-application-id`, `tobee-log-level`, `discord-pws-builds-channel-webhook`. All are Secret text credentials, and the agent job fails to start until each exists.

## Operational Runbook

### Local setup & development

```bash
git clone git@github.com:runyanjake/tobee.git
cd tobee/server                            # the agent and its infrastructure live here
cp .env.example .env                       # set DISCORD_TOKEN and/or EMAIL_*; start LM Studio with a tool-capable model
docker compose up --build                  # agent + web app; prompts and data/ are bind-mounted; restart to pick up prompt edits
# or run natively (from server/):
LLM_BASE_URL=http://localhost:1234/v1 go run ./cmd/tobee
```

### Testing & linting

```bash
go test ./...
go test -race ./...
gofmt -l .                                 # must print nothing
go vet ./...
docker build -f server/Dockerfile --target lint .   # same lint stage Jenkins runs (from the repo root)
```

### Production build & run

```bash
cp server/.env.prod.example .env.prod             # set DISCORD_TOKEN and a tool-capable LLM_MODEL
sudo mkdir -p /pwspool/software/tobee && sudo chown "$(id -u):$(id -g)" /pwspool/software/tobee
docker compose -f server/docker-compose.ollama.yml up -d --build   # waits for Ollama health and the model pull
```

#### Choosing the LLM backend

| Backend | Compose file | `LLM_BASE_URL` | Model set by |
|---|---|---|---|
| `ollama` (default) | `server/docker-compose.ollama.yml` | `http://ollama:11434/v1` | `LLM_MODEL` |
| `llamacpp` | `server/docker-compose.llamacpp.yml` | `http://llm-server:8080/v1` | `LLM_MODEL`, a section in the llama_cpp stack's `models.ini` |

In Jenkins, set `LLM_BACKEND` in the `server/Jenkinsfile`; it picks the rest. By hand, set `LLM_BASE_URL` and `LLM_MODEL` in `.env.prod` and use the matching compose file, adding `--remove-orphans` when switching so the other backend's containers are removed. The `ollama-models` volume is kept.

On the shared `llm-server`, the model needs at least 12288 tokens of context (`ctx-size`; 16384 recommended) because llama.cpp rejects an oversized prompt with a 400. Use a model that chooses tools well: Qwen2.5 7B answered a greeting in one call where Llama 3.1 8B looped until the turn stalled (D-049). It keeps one model loaded at a time, so tobee's first call after another app used a different model waits for a reload.

Jenkins (`server/Jenkinsfile`, set as the agent job's Script Path) runs the same flow: lint → render `.env.prod` → backend preflight → `down` → `up -d --build` → health check → boot-log smoke test → Discord notification.

### Users and the settings web app

Users, their linked Discord/email accounts and their settings (first and last name, time zone, locale, status, feature flags) live in `data/tobee.db`. Every user is independent: people sign up with their email in the settings web app (`web/`, its own service) and manage only their own account. Users link their own Discord or email account from settings: they get a one-time code and send it to tobee from that account (a Discord DM, or an email from the address, which must be on `EMAIL_ALLOWED`). There are no admin users; anything that changes another user's data (disabling someone, linking an account for them) is done from the backend with `tobee user`. The agent reads a user's settings version on every message and reloads them when it changed, so edits apply from the next message without a restart.

```bash
# Backend user management, from the agent's container (or `go run ./cmd/tobee user …` locally, from server/)
docker exec tobee-tobee-1 ./tobee user list
docker exec tobee-tobee-1 ./tobee user link jake discord 264301820258680834   # operator fix; users link their own from settings
docker exec tobee-tobee-1 ./tobee user disable jake                           # or enable, passwd, delete
docker exec tobee-tobee-1 ./tobee migrate -dry-run                            # reminders still in scheduler/jobs/*.json that can't be attributed
docker exec tobee-tobee-1 ./tobee migrate -orphans=skip                       # import the rest; every old file moves to data/legacy/<ts>/

# Web app: dev (with the agent) and prod (its own compose project)
(cd server && docker compose up --build)                    # dev, with the agent: http://localhost:8080
cp web/.env.example web/.env.web
docker compose -f web/docker-compose.yml up -d --build     # https://tobee.whitney.rip via Traefik (needs the `traefik` network)
```

The web app reads its variables from `web/.env.web` (see `web/.env.example`). `TOBEE_API_URL` (default `http://tobee-api:8081`) is the backend API it asks for the Discord install link. When the backend returns one, Integrations shows an **Add tobee to a Discord server** link (`https://discord.com/oauth2/authorize?client_id=<id>&scope=bot&permissions=274877975616`: View Channels, Send Messages, Add Reactions, Read Message History, Send Messages in Threads). When the backend has no application ID, or is down, slow (2s) or failing, users are told to ask the operator to add tobee to their server and the page still loads. The answer is cached for 60s, so a changed application ID shows within a minute without redeploying the web app.

Users turn features on and off under **Features** (Discord is on by default; Email is "coming soon"), and list the server channels tobee may answer them in under **Integrations**. DMs need no channel.

One-time operator setup for other people's servers, in the Discord Developer Portal:

1. Turn on **Public Bot** (Bot page), so people other than the owner can install it.
2. Keep the **Message Content** privileged intent on. Bots in fewer than 100 servers need no verification for it.
3. Copy the **Application ID** (General Information) into a Jenkins credential **`tobee-discord-application-id`** (Secret text) and redeploy the agent. `server/Jenkinsfile` writes it to the agent's `DISCORD_APPLICATION_ID`, and the backend serves the install link at `GET /v1/discord/install`. The ID is set on the agent's job only; the web app picks it up from the backend within 60s and needs no redeploy.

Jenkins: create a second job with Script Path `web/Jenkinsfile` (lint → test → render `web/.env.web` → `down` → `up -d --build` → `/healthz` and sign-in page check → Discord notification). It reuses the `discord-pws-builds-channel-webhook` credential. The app is served at https://tobee.whitney.rip by the host's Traefik: the container joins the external `traefik` network and carries the router labels, and publishes no host port.

#### The internal network

The web app reaches the agent's API (`API_ADDR`, `:8081`) at `http://tobee-api:8081` over **`tobee`**, a Docker bridge network created with `--internal` (no egress, no host ports). Prod compose files declare it `external: true`, and **both** Jenkins jobs create it if it is missing right before `compose up`, so either job can deploy first; no `compose down` removes it. To deploy by hand, create it once:

```bash
docker network inspect tobee >/dev/null 2>&1 || docker network create --driver bridge --internal tobee
docker network inspect tobee --format '{{range .Containers}}{{.Name}} {{end}}'   # tobee-tobee-1 and tobee-web-tobee-web-1
docker exec tobee-web-tobee-web-1 wget -qO- -T 3 http://tobee-api:8081/healthz          # {"status":"ok"}
```

The agent keeps `default` (ollama) or `ai` (llamacpp) for its LLM, Discord and mail traffic. The web job's API check only warns, because the agent may be down or not deployed yet. Dev (`server/docker-compose.yml`) defines the same network locally.

### Common operations

```bash
# Tail logs (dev: docker compose logs -f tobee)
docker compose -f server/docker-compose.ollama.yml logs -f tobee

# Confirm boot: both lines must appear
docker compose -f server/docker-compose.ollama.yml logs tobee | grep -E "tobee is running|discord: connected"

# See which MCP servers connected and how many tools the model has
docker compose -f server/docker-compose.ollama.yml logs tobee | grep -E "mcphost: (connected|catalog ready)"

# Follow one category of the reasoning chain (input | thinking | action | output | llm | system)
docker compose -f server/docker-compose.ollama.yml logs -f tobee | grep "cat=thinking"

# Replay one turn end to end (task id from any of its lines)
docker compose -f server/docker-compose.ollama.yml logs tobee | grep "task=t-1a2b3c4d"

# With LOG_FORMAT=json
docker compose -f server/docker-compose.ollama.yml logs --no-log-prefix tobee | jq -c 'select(.cat=="action")'

# Find protocol violations and failing sources
docker compose -f server/docker-compose.ollama.yml logs tobee | grep -E "PROTOCOL VIOLATION|ingest: source stopped"

# Inspect queued and parked tasks, memory, and scheduled jobs on the prod host
ls /pwspool/software/tobee/tasks/pending /pwspool/software/tobee/tasks/parked
ls -R /pwspool/software/tobee/memory
sqlite3 /pwspool/software/tobee/tobee.db 'SELECT id, user_id, cron, datetime(at, "unixepoch"), prompt FROM jobs'

# Check which models Ollama has pulled
docker compose -f server/docker-compose.ollama.yml exec ollama ollama list

# Restart after prompt or config changes (prod prompts are baked in: rebuild)
docker compose -f server/docker-compose.ollama.yml up -d --build tobee

# Stop (named volumes and data persist)
docker compose -f server/docker-compose.ollama.yml down
```
