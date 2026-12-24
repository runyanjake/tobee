# tobee — Claude Code Project Context

## Project Overview

tobee is a self-hosted personal AI assistant, written in Go as one long-running process. It is an MCP host. Input comes from pluggable ingest sources (Discord, email, its own scheduled jobs, MCP resource notifications) through a durable task queue. A single serial runtime runs each task through a reasoning strategy (today: a tool-calling agent loop that ends when the model calls `reply`) against an LLM behind the `llm.Model` interface, where every call is a schema-constrained choice of one tool. Every tool, built-in or third-party, is served by an MCP server. The reply goes back to where the event came from. Everything it remembers is plain text under `data/`. Users, their linked accounts and settings are in a SQLite database, `data/tobee.db` (D-052); there is no vector store. A separate service, the settings web app in `web/`, edits users and settings; the agent picks changes up by settings version on the user's next message (D-061, D-062). Each person, linked across connectors, has one live session of recent exchanges, which is archived to memory as a transcript after inactivity.

## Tech Stack & Tooling

- **Language:** Go 1.25 (`go.mod`: `go 1.25.0`). Module path: `github.com/runyanjake/tobee`.
- **Direct dependencies:**
  - `github.com/modelcontextprotocol/go-sdk` v1.8.0 (the official MCP SDK)
  - `github.com/bwmarrin/discordgo` v0.29.0
  - `github.com/emersion/go-imap/v2` v2.0.0-beta.8 and `github.com/emersion/go-message` v0.18.2 (email)
  - `github.com/joho/godotenv` v1.5.1
  - `github.com/robfig/cron/v3` v3.0.1
  - `modernc.org/sqlite` v1.40.0 (pure Go, no cgo; newer versions need Go 1.26)
- **Package manager:** Go modules. There is no Makefile, task runner, or external linter config.
- **LLM backend:** any server exposing `/v1/chat/completions` with `response_format: json_schema` (structured output; grammar-constrained on Ollama). Selected entirely by `LLM_*` env vars, including `LLM_PROVIDER` and `LLM_API_KEY` (D-021, D-023).
  - Dev: LM Studio on the host (`server/docker-compose.yml`, `host.docker.internal:1234`).
  - Prod: Ollama container with an Nvidia GPU (`server/docker-compose.ollama.yml`). `server/Jenkinsfile` deploys `qwen2.5:7b`. Setting `LLM_BACKEND` to `llamacpp` there uses the host's shared llama.cpp server through `server/docker-compose.llamacpp.yml` instead (D-049).
- **Container images:** build on `golang:1.25-alpine`, run on `alpine:3.20`.
- **CI/CD:** Jenkins (`server/Jenkinsfile`). Stages: lint, test, preflight GPU check, `compose up`, health check, boot-log smoke test (`tobee is running` and `discord: connected` or `discord: idle …`, since the CI DB has no users wanting Discord), and a Discord webhook notification. Lint and test are `server/Dockerfile` targets, so they run against the image rather than the agent's Go toolchain. The compose projects have pinned names (`tobee`, `tobee-web`), so a compose file's location never changes which containers a deploy replaces. The web app has its own pipeline, `web/Jenkinsfile` (a separate Jenkins job): lint, test, compose up of `web/docker-compose.yml`, and a `/healthz` plus sign-in page check.

## Directory Structure

One Go module at the root. Both services use the same shape, `cmd/<binary>/` for wiring and `internal/` for the code only that service uses. Three areas: `server/` is the agent and the infrastructure it runs on, `web/` is the settings web app, and the root `internal/` holds the only code both use. Go's `internal` rule enforces the split: `server/internal/…` can't be imported from `web/`.

| Path | Purpose |
|---|---|
| `server/` | The agent and its infrastructure: code, prompts, `Dockerfile`, the compose files that start the agent, the LLM sidecar and the persistent data volume (`docker-compose.yml` dev, `docker-compose.ollama.yml` / `docker-compose.llamacpp.yml` prod), `Jenkinsfile`, `.env.example`, `.env.prod.example`. |
| `server/cmd/tobee/` | `main.go`: env parsing and wiring only. `user.go`: the `tobee user …` command. `migrate.go`: `tobee migrate` (legacy job files). |
| `server/internal/api/` | The backend HTTP API the web app calls (`API_ADDR`): router, JSON responses, `/healthz`, `/v1/discord/install` (the only place the bot install link is built). |
| `server/internal/ingest/` | `Source` interface and `Engine`: supervision, dedup, allowlists. |
| `server/internal/taskqueue/` | Durable task queue and parked tasks under `data/tasks/`. |
| `server/internal/agent/` | `Runtime`, `Strategy`, `Loop` (the ReAct agent loop with `reply` and `plan` tools), context builder, state templates. |
| `server/internal/mcphost/` | MCP host: sessions, catalog, trust, `MCP_SERVER_*` config, resource-subscription source. |
| `server/internal/mcpserver/` | Builder for built-in MCP servers (scope from `_meta`, error results, tobee metadata). |
| `server/internal/servers/` | Built-in MCP servers: `memory/`, `workspace/`, `reminders/`, `status/`, `user/`, `resources/` (the read path), `system/` (pinned prompts). |
| `server/internal/connectors/` | `discord/` and `email/`: each is a source, a delivery channel, and an MCP server. |
| `server/internal/linking/` | `Confirmer`: the `Linker` each connector runs on inbound messages to confirm a one-time link code (D-065). |
| `server/internal/delivery/` | `Router` from connector name to `Channel` / `Editor` / `Reactor`. |
| `server/internal/llm/` | `Model` interface (`Decide`: choose one tool), message types. `openai/`: the OpenAI-compatible provider (structured output, schema sanitizer, tool menu). |
| `server/internal/scheduler/` | `JobManager`: model-created jobs (the `jobs` table, per user), an ingest source; the one-off import of legacy job files. |
| `server/internal/abilities/` | `Reporter` contract and registry behind the `status_*` tools. |
| `server/internal/workspace/` | Parses `WORKSPACE_AREA_*` env vars into sandboxed areas. |
| `server/internal/session/` | Per-person conversation sessions: history, idle expiry, transcripts (D-028). |
| `server/internal/identity/` | Parses legacy `IDENTITY_<NAME>` env entries (D-027). |
| `server/internal/userimport/` | Imports those entries once as users, moving memory folders and sessions (D-059). |
| `server/prompts/system/` | System prompt fragments, served as pinned resources by the `system` server in filename order (D-024). |
| `server/prompts/servers/` | MCP `instructions` for each built-in server, one file per server name. |
| `server/prompts/state/` | `turn.md`: the one directive appended after the user's message. |
| `server/data/` | Dev runtime state (gitignored): `tobee.db`, `memory/`, `tasks/`, `sessions/`, `legacy/` (moved-aside files from migrations). Prod mounts `/pwspool/software/tobee` here instead. |
| `web/` | The settings web app, its own service (D-062), laid out like `server/`: `Dockerfile`, `docker-compose.yml`, `Jenkinsfile`, `.env.example`. |
| `web/cmd/tobee-web/` | `main.go`: env parsing and wiring only. |
| `web/internal/site/` | HTTP handlers, sign-in and CSRF, `templates/`, `assets/` (CSS). |
| `web/internal/backend/` | Client for the backend API (`TOBEE_API_URL`): Discord install info, 2s timeout, 60s cache, shared in-flight request. |
| `internal/store/` | Shared. SQLite: `users`, `user_integrations`, `link_codes`, `user_features`, `user_discord_channels`, `web_sessions`, `jobs`, migrations. `For(userID)` per-user handle, `Admin()` cross-user (D-052). |
| `internal/users/` | Shared. User management rules (`Service`), the feature registry (`Features`, `Enabled`), account resolution and the versioned settings cache (`Directory`, D-061), passwords. |
| `internal/sandboxfs/` | Shared. Path-sandboxed filesystem backing memory and workspace areas. |
| `internal/scope/`, `internal/event/` | Shared. Per-turn user/channel scope (on `context.Context` and in MCP `_meta`); `Event`, `Address`, `Actor`, resume keys. |
| `internal/telemetry/` | Shared. Log categories and correlation (D-022). |
| `static/images/` | Cat photos. Not referenced by code. |
| `.claude/` | This knowledge base. |

Code moves into the root `internal/` only when both services need it. Everything else the agent uses lives under `server/internal/`.

## Developer Workflow Commands

Docker builds run from the repository root (both images need the shared `internal/`); compose files and the agent's native run work from their own directory.

```bash
# Install dependencies
go mod download

# Configure (dev)
cp server/.env.example server/.env    # set DISCORD_TOKEN and/or EMAIL_*; point LLM_BASE_URL at LM Studio

# Run natively from server/ (godotenv reads ./.env; prompts/ and data/ resolve there).
# Outside Docker, use a host URL:
cd server && LLM_BASE_URL=http://localhost:1234/v1 go run ./cmd/tobee

# Run in Docker (dev: the agent plus the web app; prompts and data bind-mounted, LLM on host)
cd server && docker compose up --build

# Build
go build ./server/cmd/tobee ./web/cmd/tobee-web

# Test
go test ./...

# Search runs a real grep (D-043), so its behaviour depends on which grep is
# installed. Replay the battery against a specific binary — this is how to
# check a deployment target, and a binary named here must pass, not skip:
TOBEE_GREP_BINS=/usr/bin/grep go test ./internal/sandboxfs/ -run Conformance -v

# Format / lint / test (same checks CI runs)
gofmt -w .                      # format
gofmt -l .                      # must print nothing
go vet ./...
docker build -f server/Dockerfile --target lint .   # agent CI lint stage (whole module)
docker build -f server/Dockerfile --target test .   # agent CI test stage: go test ./... against the image's GNU grep

# Users sign up in the web app and link their own accounts with a code (D-065). The backend manages any user from the shell (D-063):
# Users are named by their sign-in email (D-064).
cd server && echo 'a long password' | go run ./cmd/tobee user create jake@example.com -first Jake -last Runyan -password-stdin
cd server && go run ./cmd/tobee user link jake@example.com discord 264301820258680834
cd server && go run ./cmd/tobee user email jake jake@example.com   # give a pre-D-064 user an email to sign in with
cd server && go run ./cmd/tobee user list
cd server && go run ./cmd/tobee user disable jake@example.com   # or enable

# Legacy reminder files (data/scheduler/jobs/*.json) are imported at boot unless one
# can't be attributed to a user; then boot logs the error and leaves them all in place (D-059):
cd server && go run ./cmd/tobee migrate -dry-run         # list what would be imported and every orphan
cd server && go run ./cmd/tobee migrate -orphans=skip    # import the rest; every file moves to data/legacy/<ts>/

# Settings web app (web/): http://localhost:8080. Point it at the agent's data.
DATA_DIR=server/data WEB_ADDR=:8080 go run ./web/cmd/tobee-web
docker build -f web/Dockerfile --target lint .   # web CI lint stage
docker build -f web/Dockerfile --target test .   # web CI test stage
docker compose -f web/docker-compose.yml up -d --build   # prod; its Jenkins job uses web/Jenkinsfile

# Prod (Linux + Nvidia GPU); its Jenkins job uses server/Jenkinsfile
cp server/.env.prod.example server/.env.prod
docker compose -f server/docker-compose.ollama.yml up -d --build
docker compose -f server/docker-compose.ollama.yml logs -f tobee
```

## Agent Guidelines & Guardrails

### Scope

- tobee is becoming a multi-user live service: [DESIGN.md](DESIGN.md#multi-user-platform-accepted-not-built), D-051–D-059, accepted but not built. New code must not add state keyed by anything but the user ID, must not add per-user env vars, and must not add a tool without an ownership rule for its arguments. Until a decision lands, the older row it supersedes still describes the running code.
- Don't build deferred features without discussing them first: vector search, exposing tobee as an MCP server, streaming replies, a non-OpenAI provider abstraction. See [GOALS.md](GOALS.md#non-goals--out-of-scope).
- Anything pinned into the system prompt needs a hard cap in code, and a turn without a user pins nothing from memory (D-034, D-036). Give it a `PinPriority` below the system fragments' 1 if it changes per turn, so the stable prefix stays cacheable (D-010).
- Before the agent can be expected to check whether it has done something already, the answer has to be in front of it: what exists goes in `<memory-files>`, what was done goes in the action lines code writes under the reply, which the session records as delivered (D-060). Where a duplicate would be silent, refuse it in code (D-036).
- A connector's user ID is what pings a person (`delivery.Mentioner`); the display name never is. Only replies the person isn't waiting for are addressed to them.
- No backwards-compatibility shims or parallel old/new code paths. Pick one path.
- Don't add an interface until a second implementation exists. There is one `sandboxfs.FS`. `agent.Strategy` (D-019) and `llm.Model` (D-023) are deliberate exceptions.
- Don't add parsers that recover tool calls the model wrote as text, and don't accept prose where a phase requires a tool call (D-012). A salvage parser was built and reverted in `3e818f9`.

### Go style

- Idiomatic Go, formatted with `gofmt`. CI fails on `gofmt -l` output, `go vet` errors, or a failing test.
- Comments follow the PWS code cleanliness docs ([runyanjake/agents `tasks/code-architecture-review`](https://github.com/runyanjake/agents/tree/main/tasks/code-architecture-review)): single-line `//` or `#` only, and only for a security assumption, a platform or API workaround, a non-obvious invariant or ordering constraint, or a ticket reference. No narration, no doc comments that repeat the name, no decision-ID citations, no commented-out code. The reasons behind a change go in its commit message; design rationale goes in `.claude/` (DECISIONS, DESIGN).
- Wrap errors at package boundaries: `fmt.Errorf("<context>: %w", err)`.
- Log with `log/slog` using structured fields. Prefix messages with the subsystem: `"agent: …"`, `"discord: …"`, `"jobs: …"`.
- Log prefixes for the new layers: `"ingest: …"`, `"taskqueue: …"`, `"mcphost: …"`, `"mcpserver: …"`, `"email: …"`.
- Every line opens with a `[TAG]` the handler derives from the message, so write messages as `"<subsystem>: <short event>"` and the tag follows (D-040). Keep the event to three words or fewer, or the tag gets cut. Don't pass a tag.
- A way for the loop to stall is a distinct log event with the counters behind it, not a field on a shared line: `turn stalled`, `turn too large`, `turn out of time`, `tool closed` (D-041).
- Anything in the reasoning chain logs through `telemetry.Log(ctx, level, telemetry.<Category>, …)` with the turn's `ctx`, so it carries `cat`, `task`, `phase`, and `step`. Wrap message and tool text in `telemetry.Content` so it is capped. Plain `slog` calls are fine elsewhere; they are tagged `cat=system` automatically. Don't log the whole conversation per LLM call; `decide` logs only new messages (D-022).
- Tools live on an MCP server and are exposed as `<server>_<tool>` (`memory_write`). Server names are lowercase `[a-z0-9_-]`. Never use dots: hosted APIs reject them (D-015).
- Name a server and its tools what the user calls the thing. "Can you list all my reminders" went to `status_summary` because nothing in the catalog said *reminder* — the tools said *schedule* (D-047). An internal package can keep its own name; what the model reads must match the request.
- A prompt that explains why a tool is unnecessary will stop it being called when it is necessary. `server/prompts/servers/reminders.md` said the pinned block meant "you don't need to list them", and a request to list went elsewhere (D-047).

### Filesystem & memory

- Search is real `grep`, run inside the sandbox through `sandboxfs.Grep` (D-043). Add a capability by adding a typed field that maps to a flag; never parse grep's output into a richer model, and never rebuild in Go what a flag already does. The argv is the security boundary: options are typed, the pattern and `.` go after `--`, `cmd.Dir` is the resolved scope root, and `-r` stays `-r`.
- Looking something up is two rungs, not one: `memory_grep count=true` (or `memory_list name=`) to find the documents, then `context=N` or a `#L..` range to read the part that matters. Spans are blank-line blocks, so nothing assumes a file format (D-038). Search matches names as well as contents, and the conversation archive is out of it unless `history=true` (D-042).
- Every read or write under `data/memory/` or a workspace area goes through `sandboxfs.FS`. Never call `os.*` on those paths. `resolve()` is the security boundary (D-002, D-011).
- tobee's own state is not the model's to edit. Anything code owns goes under `.tobee/` in a scope, or outside `data/memory/` entirely; tool handlers refuse writes and deletes there, and code writes it through the FS directly (D-037). Don't put code-owned state in user space and rely on the model leaving it alone.
- Warn the user about a problem only when it cost them something: record everything on the turn, mark what the loop recovered from, and let a stalled or timed-out turn promote it (D-037, D-039).
- Never commit `data/`, `.env`, or `.env.prod`.

### Agent loop

- Tasks are processed one at a time on purpose (D-003). Don't parallelize consumption ad hoc: the accepted replacement is a worker pool with at most one turn per user (D-054).
- History is the person's session, recorded by code: user messages, tool calls with real results, and delivered replies (D-028). Don't store model drafts or summaries in it, and don't key it by channel or connector; key by person (D-027).
- Every prompt budget is measured with `llm.Size` and derived from `llm.Window` (`LLM_CONTEXT_TOKENS`); don't add a byte constant that ignores the window (D-060). Anything that reads or changes a person's session holds that person's lock, and nothing slow (a model call) runs under it.
- A strategy keeps its closing call out of the record with `Conversation.Unrecord`; the runtime records the delivered text, and nothing is injected between turns as a fake user message (D-060).
- Anything the reply says happened must be backed by code: action lines come from real tool results, and destructive calls go through the code-written approval (D-029). Never make a prompt instruction the only guard against a false claim or a destructive action.
- What went wrong is reported by code too. Record it on the turn with `AddProblem` (or `AddRecovered` when a retry fixed it) and let `renderReply` carry it into the delivered reply, which is what the session records; a nudge asking the model to admit a failure is not a guard (D-033).
- Text code puts in front of a person speaks as tobee, in the first person, about what it did — Reporter summaries, the failure block, action lines. Counts of connected things are operator detail and belong in `status_report`, not in a reply (D-035). Write the sentence where the fact is known, so `Problem.Detail` is already the finished line.
- When the loop stops making progress, take the option away instead of asking it to stop: an identical repeat closes that tool for the turn by leaving it out of the schema (D-033).
- New reasoning schemes implement `agent.Strategy` and are selected by `AGENT_STRATEGY` (D-019). The runtime owns scope, budget, delivery, and parking; a strategy only fills `Turn.Reply` or `Turn.Await`.
- Keep the turn budget. There is no cap on tool calls: a turn ends when it replies, when three calls in a row return nothing new, or when the clock runs down to the reply reserve (D-039). Bound the resource that actually breaks — time, context size, progress — never the call count.
- Every model call goes through `llm.Model.Decide`: the model picks exactly one of the offered tools. The loop offers the MCP catalog plus its own `reply` and `plan`. Never call a provider directly, and keep request shape, output mode, and wire quirks inside `server/internal/llm/<provider>` (D-023).
- Keep the turn a single loop (D-025). Don't reintroduce fixed phases (a planning call, per-step executors, a synthesis pass); structure the model needs is a tool it can choose, like `plan`.
- Give every built-in tool honest annotations: `ReadOnly` for reads, `OpenWorld` for anything reaching people or outside systems, `Destructive` for anything that deletes or irreversibly overwrites. Categories are derived from them and only group the menu (D-026); `Destructive` makes the user approve each call (D-029).
- Output that isn't a valid choice is never appended to the conversation; the phase appends its nudge and retries once.
- A reply says each thing once. Verbatim output is appended by code, so a spoken line the verbatim block already contains is dropped, and so is an artifact already in `spoken` or in a verbatim block (D-044, D-046). Two fields that can hold the same content will hold it twice; dedupe where the reply is assembled, not by asking the model.
- A tool result has to leave the turn able to take the next step. A row naming a file with nothing in it is a dead end: the model re-ran `memory_grep` four ways rather than reading the file, so a name match now carries the file's opening lines (D-046). When a result can only be acted on by calling something else, say enough that the next call is obvious — or just answer.
- `Verbatim` means the result *is* the reply, appended whether or not the reply is about it. Use it only where a stray call would still be worth showing: `status_report` yes, `status_summary` no (D-014, D-046).
- A Reporter's summary is what happened; a count of what is merely waiting is inventory and belongs in `status_report`, whose rows must name the thing, not just its id (D-035, D-044). A summary sentence that reads like another tool's answer will be chosen instead of that tool.
- Changing something that already exists gets its own tool, and the create tool refuses the duplicate and names the id (D-045). With no update tool the model re-creates, and both copies stay live.
- Anything that must be shown to the user word for word is enforced in code (`mcpserver.Tool.Verbatim` → `tobee/verbatim`), never by prompt instruction (D-014). A verbatim tool renders the finished answer, so the first one to run closes them all for that turn (D-042).
- A note the loop writes to the model is harness text: append it with `AppendHarness` in its own message, never onto a tool result. Anything on a tool result is saved to the session and ends up in a transcript, where a later search will find it (D-042).
- Never merge the user's text into a phase template. Directives go in `<phase>` tags (D-013).

### Connectors, sources & tools

- A deferred action — a fired reminder, a resource notification — runs the full agent loop and retrieves its own context. Don't assemble its message in code or push the payload through the record; give the turn what it needs to find the background (D-041).
- Every input is an `ingest.Source` emitting `event.Event`s. Register it with the ingest engine in `main.go`; never write to the task queue directly. Give events a stable `ID`: it is the dedup key (D-016).
- A new external system is a connector under `server/internal/connectors/<name>/`: a `Source`, a `delivery.Channel` (plus `Editor` / `Reactor` if supported), an MCP server, and a Reporter, all named with one `Name` constant (D-017).
- The reply to the event's origin, and progress reactions, are delivered in code, not by tools. Tools are for actions the model chooses, including messages elsewhere and `user_ask` (D-017).
- Readable content is an MCP resource or resource template with a URI that mirrors its folder path, read through `resources_read`. A `#L<from>-<to>` fragment is parsed in the host and never sent to a server, so range reads work for third-party servers too (D-038). Don't add per-server read tools. Only trusted servers may pin a resource into the system prompt (D-024). From memory, only the capped `lessons.md` is pinned; facts, preferences and transcripts stay tool-read (D-034).
- Anything that turns a model-supplied path into a file path confines it to its scope root first. `sandboxfs` only confines to its own root.
- New capabilities are MCP tools, never a side channel. A built-in server uses `server/internal/mcpserver`, gets a `server/prompts/servers/<name>.md` instructions file, and is connected with `host.ConnectInProcess`. Every tool needs a real JSON-Schema `InputSchema`; set `ReadOnly` when it doesn't write (D-015).
- Third-party tools arrive through `MCP_SERVER_<NAME>_*`, not code. Don't relax trust: untrusted servers get no scope, no prompt instructions, no verbatim/await, and no subscriptions (D-020).
- A source that admits third-party text (like email) needs an allowlist, enforced in code.
- Whether an inbound message is for tobee is decided by the connector, and each rule names itself in the log so a dropped message can be explained (D-032). A channel restriction scopes group chatter, never DMs.

### Prompts & config

- A prompt never shows a specimen of what the model is asked to produce. The reflect prompt's example lesson came back as the literal lesson seven times, and the turn directive's example reminder came back as the reminder (D-048). Describe the shape; don't write one out.
- A lesson is never about call mechanics. Code refuses a repeated call and ends a circling turn (D-033, D-039); a lesson saying "use it once" or "vary the tool" fights that guard, and the guard wins while the turn burns steps (D-048). Lessons carry which tool answers what, what to read before acting, an order that worked.
- Prompts carry no call syntax and no worked argument values: the model copies `tool({args})` as text, and copies a literal example value as a literal value (D-044). Describe what an argument does in words. `TestPromptsCarryNoCallSyntaxOrWorkedArguments` fails on `name(` + `{`/`"` and on any `word=`.
- Prompt text lives in `server/prompts/`, not in Go string literals. Existing exceptions:
  - protocol nudges and the `reply` / `plan` / `lessons` schemas in `loop.go`, `reply.go`, `plan.go`, `reflect.go`
  - the `<lessons>` framing in the memory server
  - tool `Description` fields
  - the tool menu the provider appends to each request (`server/internal/llm/openai/schema.go`)
  - the `<servers>` / `<context>` scaffolding in `context.go`
  - the workspace area list appended to its instructions
- Prompts are baked into the prod image (a rebuild ships changes). Dev compose bind-mounts them (a restart picks up changes).
- LLM settings and calls follow the AI style guide shared by every app on the host's model servers: `ai/STYLE_GUIDE.md` in `olomana-repo` (D-050).
- `.env` is the config surface. New agent variables go in `server/.env.example` with a one-line comment and are read in `server/cmd/tobee/main.go`. Anything the prod deploy needs also goes in `server/.env.prod.example` and `server/Jenkinsfile`'s rendered env file. Web app variables go in `web/.env.example`, `web/cmd/tobee-web/main.go` and `web/Jenkinsfile`.
- Infrastructure the app runs on (containers, the LLM sidecar, data volumes, and any future database or cache service) is defined in `server/`'s compose files. The web app's compose file only starts the web app and mounts the same data directory.
- `TZ` pins `time.Local` at boot and is the zone for logs and the default for new users (D-031). Times a person reads are in their own zone: `<context>`, reminder confirmations, lists and reports go through `users.Directory.Location` / `scheduler.JobManager.Zone`, never `.Local()` or `.UTC()` (D-055).
- Per-user values (time zone, allowlists, integrations, feature flags) are user settings, not env (D-056, D-058). Env holds only app-level config: bot token and application ID, the agent's mailbox, the API address, LLM, defaults.
- A user setting is a column on `users`, added by a new numbered migration in `internal/store` (never by editing an applied one), validated in `users.Service`, shown in `web/internal/site/templates/settings.html`, and read by the agent from `users.Directory.Current`, never from its own copy. Writes go through `UpdateSettings`, which bumps the version the agent checks (D-061).
- The two services deploy independently and in any order, and whichever boots first runs pending migrations. A migration must therefore be additive (new tables, or new columns with defaults), so the service still on the older build keeps working until it redeploys. Never rename or drop a column in the same release that stops using it.
- The web app is served at `https://tobee.whitney.rip` by the host's Traefik: `web/docker-compose.yml` joins the external `traefik` network and sets the router labels (router and service name `tobee`, `lets-encrypt` resolver). It publishes no host port. The agent stays off that network.
- The agent serves an HTTP API to the web app (D-066), `server/internal/api` on `API_ADDR` (default `:8081`, empty disables it). Every response is JSON and every error is `{"error":"<code>"}`. The port is never under `ports:` and has no Traefik labels; the web app reaches it as `http://tobee-api:8081` over the `--internal` bridge network `tobee` (external in prod, created by both Jenkinsfiles), never by IP. It has no auth yet, so it serves no user-scoped data until web→backend auth exists. Neither service may need the other up to boot or pass its smoke test.
- The web app and the agent are separate services (D-062). The agent never calls the web app; anything it needs from it goes through the database. Web pages are server-rendered with `html/template`; every POST form carries the `csrf` field, and every rule lives in `users.Service`, not in a handler.
- Users are silos (D-063). There are no roles or admin users, and no user acts on another. A web handler acts only on the signed-in user (`rq.me.ID`), and no route takes a user ID. Anything that changes another user's data (status, links, fixes) belongs to the backend: `tobee user`, a backend-only admin API, or the database. Don't add an admin page to the web app.
- A user links a connector account only by proving they hold it: a one-time code from `/settings/integrations`, sent from that account, confirmed by the connector before the message is emitted (D-065). A new connector calls its `linking.Linker` on every inbound message, passes the sender it authenticated (never a name or a header the sender picks freely, beyond what identity resolution already trusts), and says whether others could read the message.
- TODO: The runtime image has no `USER` directive, so the container runs as root. Decide whether non-root is required.

### Git

- Commit subjects are imperative, sentence case, with no type prefix and no trailing period (e.g. `Let the planner answer directly; zero steps is the fast path`).
- Commit bodies explain the failure, the fix, and the cost, citing `D-0xx` IDs.
- AI-assisted commits end with a `Co-Authored-By:` trailer.
- Branches: the existing local branches use descriptive kebab-case (`synth-slim-context-violations`). TODO: Confirm the branch naming convention and which branch Jenkins deploys from.

### Documentation

- Decisions are a numbered list in [DECISIONS.md](DECISIONS.md), cited as `D-0xx` in docs and commit messages. A changed decision edits its entry; a new one is appended with the next free ID (listed at the top of that file) and marks what it replaces. A retired entry is deleted only together with every reference to it, and noted in the file's old ID index. Log notable changes in [IMPLEMENTATION.md](IMPLEMENTATION.md).
- Routine code changes don't need doc edits. Update docs when shape, contracts, or config change.

### Working with the user

- Be terse. State decisions; don't narrate deliberation.
- Ask before destructive actions: deleting files, wiping `data/`, force-pushing, rewriting history.

## Knowledge Base Links

- [GOALS.md](GOALS.md): capabilities, audience, environment, non-goals, priorities.
- [DECISIONS.md](DECISIONS.md): every decision in force, numbered, with status, why and cost.
- [DESIGN.md](DESIGN.md): architecture, turn lifecycle, reasoning patterns, memory model, rejected alternatives.
- [IMPLEMENTATION.md](IMPLEMENTATION.md): history, milestones, superseded decisions, known limitations, technical debt.
- [GLOSSARY.md](GLOSSARY.md): project terms and protocols.
