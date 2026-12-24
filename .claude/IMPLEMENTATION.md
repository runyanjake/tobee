# Implementation

Built from `git log` (2026-03-05 → 2026-09-28) and the former `.claude/DECISIONS.md` log. Full commit bodies carry the detailed reasoning: `git log --format='%h %s%n%b'`.

## Evolution Timeline

| Date | Commits | Change |
|---|---|---|
| 2026-03-05 – 03-06 | `ed8dca2` … `30523ea` | Initial prototype: memory experiments, early agent loop, `context/*.md` prompts, `internal/ai`, `integrations/memory`. |
| 2026-04-21 | `511a714` | Large refactor into roughly today's shape: native tool-use client (old D-001), `internal/` layout (D-001), sandboxed memory (D-002), serial worker (D-003), reply router (old D-009). |
| 2026-04-22 – 05-12 | `08ff73e`, `eb48213` | Session janitor and idle rotation to `archive/` (old D-010, old D-011). Both removed later. |
| 2026-06-25 – 06-26 | `976c611`, `099438f` | Docker, `docker-compose.prod.yml` with GPU Ollama, Jenkins pipeline. |
| 2026-06-26 | `06eb684` … `19ba113` | Discord mention rewriting (both directions), addressed-only filter, persona fragments (D-006), multi-user memory plus Reporter contract (D-007, D-008), dynamic scheduled jobs (D-009). |
| 2026-06-27 | `6833ce0` … `ef2b312` | Saved session ring (old D-016), prefix-cache ordering (D-010), `cmd/tobee` plus canonical module path (D-001), workspace areas and `sandboxfs` extraction (D-011), date-stamped filenames. |
| 2026-06-28 | `ae55a49` … `ce8e26e` | Prod data at `/pwspool/software/tobee`; plan / act / replan / synthesize loop (old D-020); plan announcement; `status.summary` / `status.report` (D-008); `LOG_LEVEL`. |
| 2026-06-29 | `18aef2e` … `f4d128b` | Triage phase plus state-machine driver (old D-022) → collapsed to act-loop plus synthesis (old D-023) → restored plan → announce → execute → synthesize (old D-024). Jenkins Discord notifications. Message Content intent. |
| 2026-07-02 | `d1a3864`, `c0bb476` | Progress reactions; generated content in code blocks. |
| 2026-07-04 | `54e72ca` … `13ccc7a` | Strict tool-call protocol and no pre-loaded memory (D-012, old D-026). LLM error retries. Per-message turns: sessions, summarizer, and janitor deleted (old D-027). Prompts baked into the prod image. `prompts/persona` → `prompts/system` plus static tools catalogue (old D-028). One `Conversation` per request with state templates (D-013). |
| 2026-07-19 | `a974c76` … `1f2f5c5` | User text split from `<phase>` directives. Verbatim enforced in code, clock stamp, relative status `window` (D-014). Salvage parser added (old D-031) then reverted. Temperature default 0.7 → 0.1, now configurable. Planner `direct_reply` fast path (old D-032). |
| 2026-09-28 | `e9b81ea` … `ab78cd9` (on `main`) | MCP platform (D-015 … D-021). Tool packs → in-process MCP servers behind `mcphost.Host`; external servers over stdio / HTTP. Bus and `Integration` → ingest engine plus a durable task queue. Discord becomes a connector; email connector added. `user_ask` with parked tasks. `Strategy` interface. LLM backend fully env-configured. Tool names `<server>_<tool>`. Categorized logging of the reasoning chain (D-022): model reasoning and token usage parsed, tool calls and results logged, incremental prompt logs, `LOG_FORMAT`, `LOG_CONTENT_LIMIT`. Prompts cut to about a quarter of their size, with every `tool({args})` example removed. `llm.Model` interface; the OpenAI-compatible provider uses schema-constrained structured output instead of `tool_choice`, which Ollama ignores (D-023). MCP resources: memory and workspace files as `memory://` / `workspace://` URIs read through `resources_read`; the system prompt comes from pinned resources (D-024). Fixed a cross-user path traversal in the memory tools. Fixed plan/execute/synthesize phases replaced by one agent loop with `reply` and `plan` tools (D-025); tool categories from MCP annotations (D-026); send tools refuse the current conversation (a greeting had been answered twice). Per-person sessions across connectors (D-027, D-028), code-enforced grounding with action lines and approvals, `memory_delete` (D-029), no more date-stamped filenames (D-030). |
| 2026-09-29 | `d418f7d` … `5fd3762` | A protected `.tobee/` area for the conversation record and lessons, with a boot migration, and recovered repeats no longer warning the user (D-037). Knowing what already exists made context: the pinned `<memory-files>` manifest, a `memory_write` guard against a second home for the same thing, outcomes carried whenever a turn acted, and a ping on fired reminders (D-036). Everything code writes to a person put in the first person and cut to activity: Reporter summaries, the failure block, the `[reminder due: …]` framing and a timer branch in the turn directive (D-035). Two-tier long-term memory replacing old D-026: a capped, pinned `lessons.md` written by a reflection pass over closed sessions that failed, gated by `AGENT_REFLECT` (D-034). Failure reporting and the Reflexion record: `Turn.Problems`, the "⚠️ Didn't finish cleanly" block, repeated calls closing their tool, and `session.Outcome` carried into later turns and the transcript (D-033). One wall clock from `TZ`, stamped in `<context>` and used for every user-facing time (D-031). Discord addressing rewritten: DMs, role pings, and joined threads are addressed, each rule logged as `addressed_by`, and `DISCORD_CHANNEL_ID` no longer scopes out DMs or threads of that channel (D-032). |
| 2026-10-05 | `02771a6` | Reminders pinned as `<reminders>` and fired through the full loop so the turn retrieves its own context, plus a distinct log event per stall cause (D-041). Coarse-to-fine memory search with format-agnostic blocks and `#L..` range reads (D-038); `AGENT_MAX_STEPS` replaced by stall detection (D-039); `[TAG]` markers on every log line (D-040). |
| 2026-10-06 | `21287a9` | Search became real `grep`, executed inside the sandbox behind a thin typed handler, replacing the hand-rolled scanner: `sandboxfs.Grep`, `memory_grep` / `workspace_grep`, `memory_list name=` and loose patterns for natural-language filenames, and roughly 200 lines deleted from `sandboxfs` (D-043). `CheckGrep` runs a real search at boot rather than reading a version string, `GREP_BIN` overrides the binary and the image asserts at build time that its `PATH` grep is GNU, `TestGrepConformance` replays the battery — symlink confinement included — against any binary in `TOBEE_GREP_BINS`, and a `test` build target plus a Jenkins stage run the suite against the image's GNU grep, which is the first time CI ran `go test` at all. The same commit landed D-042: a lookup finds files, not the record of discussing them — name matching, the conversation archive out of the default search, harness notes kept out of the session, and verbatim tools closing once one has rendered. |
| 2026-10-07 | (working tree) | Read from a Discord transcript where "what is your status?" was answered twice over and "List all reminders" went to `status_summary`: the spoken line is dropped when the verbatim block already says it, the schedules summary stopped reporting what is merely waiting, and report rows name the reminder beside its id (D-044). Reminders became editable — `reminders_update` by id, and `reminders_create` refusing a duplicate of a pending job — after the model answered "change that to 1pm" with a second create whose prompt was the instruction rather than the task (D-045). The 2026-09-28 rule that prompts carry no call syntax is now a test, after a prompt rewrite reintroduced `name="Shopping List"` and the model searched memory for "shopping list" during a conversation about basketball. The new schedule tests first asserted Pacific wall-clock strings and absolute October dates; CI, which has no `TZ` and so runs in UTC, failed them. Fire-time assertions now render through `FormatWhen` and fire times are computed relative to now, so a test depends on neither the machine's zone nor the calendar (D-031). |
| 2026-10-07 | (working tree) | A name match in memory search carries the file's opening lines again, after "what is in my shopping list?" returned the bare URI and the model looped on `memory_grep` four ways before answering from history; an artifact repeating `spoken` or verbatim output is dropped, after the same reply printed the list twice; and `status_summary` stopped being verbatim, after its stray calls ended unrelated answers with tobee's own message counts (D-046). |
| 2026-10-07 | (working tree) | The `schedule` MCP server renamed to `reminders`, after "list all my reminders" spent six steps in status tools and answered with an operator report: nothing the model could see was called a reminder. The reminders and status prompts were rewritten — one had been discouraging the list tool, the other still promised D-046's removed verbatim rendering — and lessons are deduped so a recurring failure stops evicting distinct ones (D-047). |
| 2026-10-07 | (working tree) | A pass over the decision log and the lessons file. Two copyable specimens removed from prompts — the reflect prompt's own example had been copied into `lessons.md` seven times, and the turn directive carried a specimen reminder — and reflection is now told to write nothing about repeating or varying calls, which is what the harness enforces and what the pinned lessons had been contradicting. Three active decision rows retired or corrected: old D-001 and the old D-027 stub removed as restatements, D-038 trimmed to what survived D-043, D-014's cost and D-042's tool name brought up to date (D-048). |
| 2026-12-16 | (working tree) | `LLM_BACKEND` in the `Jenkinsfile` chooses between bundled Ollama and the host's shared llama.cpp server, each with its own compose file; `docker-compose.prod.yml` became `docker-compose.ollama.yml` (D-049). `AI_*` variables renamed to `LLM_*`, with `/v1` in the base URL and the model required (D-050). |
| 2026-12-20 | (working tree) | Chat management pass (D-060): per-person session locks so archiving can't delete a newer session's file; reflection moved off the turn path to the sweep; live sessions archive their oldest exchanges into one transcript, continuing in a new file only at the 64 KiB cap (a long session used to fail to archive forever); all budgets derived from `LLM_CONTEXT_TOKENS` and measured with `llm.Size`, with `prompt_bytes` logged; the `<outcome>` user message dropped in favour of the delivered reply; the strategy marks its closing call unrecorded; tool results clipped on a rune boundary. |
| 2026-12-21 | PWS-109 | User management and the settings web app. SQLite user store (`internal/store`, D-052 in part); ingest resolves accounts to user IDs and linked users' memory and sessions move to `users/<id>` (D-051 in part); `IDENTITY_<NAME>` entries imported once; per-user time zone in `<context>` (D-055); `users.Service` and `tobee user` (D-056); settings versioning, checked on every turn, which also drops disabled users (D-061); `tobee-web` as its own service in `web/` with its own Dockerfile, compose file and Jenkinsfile (D-062). |
| 2026-12-22 | PWS-109 | Repository split into `server/` (the agent and its infrastructure: code, prompts, Dockerfile, compose files, Jenkinsfile, env examples), `web/` (the settings app) and the root `internal/` (code both use). Compose projects are pinned to `tobee` / `tobee-web`; the agent pipeline removes containers left by pre-move deploys. The `IDENTITY_` import moved to `server/internal/userimport` so the shared user package no longer pulls in sessions. Migrations claim their version first, so the two services can boot together (D-062). |
| 2026-12-23 | PWS-109 | Users became independent silos (D-063): self sign-up in the web app (`WEB_SIGNUP`, `WEB_SIGNUP_CODE`), one `/settings` page acting only on the signed-in user, password change needing the current password, self-delete. Roles, owners and the users list are gone; status, links and other users' data are changed from the backend (`tobee user … disable|enable|link`). Migrations run under `BEGIN IMMEDIATE` with a retry, after the agent's CI hit `SQLITE_BUSY` when two processes opened a new database at once. |
| 2026-12-23 | PWS-114 | Sign-in by email and password (D-064). Usernames and display names are gone from the web app: sign-up asks for first and last name, email and password; settings edit first and last name. Migration 2 adds `first_name` / `last_name`; the email reuses `users.login`. `tobee user email` gives an older user an email. |
| 2026-12-23 | PWS-113 | Sign-in rate limit in `tobee-web`: 5 free attempts per email and 20 per client IP, then a delay doubling from 1s to 15m, forgotten after an hour idle. A throttled attempt gets the wrong-password answer without the password being checked and logs `authz: denied reason=rate_limited`. `WEB_TRUST_PROXY=true` (set in `web/Jenkinsfile`) takes the IP from the last `X-Forwarded-For` entry Traefik appends. |
| 2026-12-23 | PWS-112 | Reminders keyed by user ID and shown in the user's zone. Jobs moved from `data/scheduler/jobs/*.json` into a `jobs` table (migration 3) reached through `store.For(userID)`; every reminder tool and the pinned `<reminders>` block scope by user, which closes PWS-108's cross-user bug (`reminders_list` listed everyone's jobs, and update or cancel took any id). Unlinked accounts can't set reminders. Times are parsed and shown in the user's zone through `users.Directory`, and crons run in it (`CRON_TZ`). `status_report` shows only the asking user's reminders. Legacy job files are imported at boot, all or nothing; `tobee migrate -dry-run` lists orphans, `-orphans=skip` leaves them behind, and files move to `data/legacy/` (D-051, D-052, D-055, D-059). |
| 2026-12-23 | PWS-111 | Self-service account linking (D-065). `/settings` issues a one-time code; the Discord and email connectors confirm it from the sending account before emitting the message and reply in code. Migration 4 adds `user_integrations.verified_at` and `link_codes`; settings mark backend links "by the operator". |
| 2026-12-23 | PWS-116 | Features and per-user Discord channels, data layer only. Migration 5 adds `user_features` (existing users get `discord` on, `email` off) and `user_discord_channels`. `users.Features` is the feature registry (`FeatureByKey`, `Enabled`, which falls back to the registry default); `CreateUser` seeds one row per feature. `users.Service` validates `SetFeature` and `Add`/`RemoveDiscordChannel`; each write bumps `settings_version`. `store.User.FeatureFlags` is gone and `users.feature_flags` is no longer read. `Admin.DiscordWanted` backs the gateway provisioning gate (PWS-120). |
| 2026-12-23 | PWS-118 | Admission precheck (D-053 in part): `internal/authz` `Checker.Admit`, called by `ingest.Engine` before enqueue, drops unknown accounts, disabled users, a disabled feature (scheduler events included) and Discord server messages outside the sender's channels, logging one `authz: denied` per drop. `event.Event.Rooms` carries a server message's channel and thread parent. `DISCORD_CHANNEL_ID` is removed; channels are per user (D-058). |
| 2026-12-23 | PWS-119 | Features page toggles (`POST /settings/features/{key}`) and the Discord section of Integrations: install link from `DISCORD_APPLICATION_ID` (new tobee-web env var, passed through by `web/Jenkinsfile`), the three setup steps, an "off" notice, and per-user channel add/remove (`POST /settings/integrations/discord/channels[/{cid}/delete]`). |
| 2026-12-23 | PWS-120 | Discord provisioning gate: the gateway opens only while `Admin.DiscordWanted` holds, rechecked every `DISCORD_POLL_INTERVAL`, without returning from `Run`; `Send`/`Edit`/`React` fail while idle and the Reporter shows `idle`. `discord_send_message` is limited to the caller's own channels with the feature on. The Jenkins smoke test accepts `discord: idle`. |
| 2026-12-24 | PWS-122 | Backend HTTP API (D-066): `server/internal/api` on `API_ADDR` (default `:8081`, empty disables) with `GET /healthz` and `GET /v1/discord/install`, which builds the install link from server env `DISCORD_APPLICATION_ID` (Jenkins credential `tobee-discord-application-id`). JSON 404/405, C9.2 timeouts, 5s graceful shutdown on the agent's ctx. No auth yet; networking is PWS-125 and the web client PWS-124. |
| 2026-12-24 | PWS-124 | tobee-web reads the Discord install link from the backend (`web/internal/backend`, `TOBEE_API_URL`) instead of its own `DISCORD_APPLICATION_ID`, which is removed from web. 2s timeout, 60s cache of successes and `discord_not_configured`, errors uncached and logged, concurrent loads share one request; any failure renders the "ask the operator" fallback with 200. |
| 2026-12-24 | PWS-125 | `tobee`, an `--internal` Docker bridge network between the agent (alias `tobee-api`) and tobee-web. External in the prod compose files and created idempotently by both Jenkinsfiles before `compose up`; a local `internal: true` network in dev. The web job warns, never fails, when `http://tobee-api:8081/healthz` is unreachable. |

## Major Refactors & Migrations

- **How the agent loop's shape changed:**
  1. single ReAct loop (old D-001)
  2. plan / act / replan / synthesize (old D-020)
  3. triage plus state machine (old D-022)
  4. act-loop plus synthesis (old D-023)
  5. plan → announce → execute → synthesize (old D-024)
  6. strict protocol (D-012)
  7. one conversation (D-013)
  8. direct-reply fast path (old D-032)
  9. serial runtime over a task queue, with `PlanExecute` as one `Strategy` (D-016, D-019)
  10. one tool-calling agent loop with `reply` and `plan` as tools (D-025)
- **Conversation state:** rolling summary, then saved ring buffer (old D-016), then none (old D-027), then none except parked questions (D-018), then one code-recorded session per person (D-027, D-028).
- **Tools:** `tools.Registry` plus Go tool packs, then MCP servers behind `mcphost.Host` (D-015). `internal/tools/{memory,workspace,schedule,status}` → `internal/servers/*`; `internal/tools/datedname` → `internal/datedname` → deleted with D-030. `prompts/system/05-tools.md` catalogue → `prompts/servers/<name>.md` instructions.
- **Input and output:** `integrations.Bus` (drop-on-full channel) and `Envelope` → `ingest.Engine`, `taskqueue.Queue`, and `event.Event` (D-016). `agent.Replies` → `delivery.Router` (D-017). `internal/integrations/discord` → `internal/connectors/discord`. The idle static tick `Scheduler` was deleted; `JobManager` is an ingest source.
- **Memory access:** always-injected INDEX / profile / preferences, then tool-only recall (old D-026), then resource reads by URI (D-024), then two tiers — tool-read facts plus one pinned, capped `lessons.md` (D-034).
- **Security fix (2026-09-28):** memory tools joined the model's path onto the scope directory and relied on `sandboxfs`, which only confines to the whole memory tree. `../<other-user>/…` could read or overwrite another user's files. Paths are now confined to the scope root. A test covers read, write, append, and list.
- **Prompt files:** `context/{PROMPT,SOUL,TOOLS}.md` → `prompts/persona.md` (old D-006) → `prompts/personality/` → `prompts/persona/` (D-006, D-001) → `prompts/system/` plus `prompts/state/` (old D-028, D-013). `prompts/planner.md`, `synthesizer.md`, `triage.md`, `summarizer.md` were deleted.
- **Filesystem:** `internal/memory` FS extracted to `internal/sandboxfs` and shared with workspace areas (D-011).
- **Layout:** root `main.go` → `cmd/tobee/main.go`; module `tobee` → `github.com/runyanjake/tobee` (D-001).
- **Deploy:** prompts bind-mounted in prod → baked into the image (`a9ed577`). Data moved to the host path `/pwspool/software/tobee` (`e9ac2d7`).
- **Docs (2026-09-15):** `.claude/{README,ARCHITECTURE,AGENT,MEMORY,INTEGRATIONS,DECISIONS,CONVENTIONS}.md` and root `CLAUDE.md` consolidated into `.claude/{CLAUDE,GOALS,DESIGN,IMPLEMENTATION,GLOSSARY}.md`. Earlier decision text is in git history (`git show 1f2f5c5:.claude/DECISIONS.md`).

## Superseded Decisions

The decision list was renumbered on 2026-12-20. [DECISIONS.md](DECISIONS.md#old-id-index) maps every old ID, including retired ones, to its current entry. In the history below, `old D-0xx` marks a retired decision.

## Known Limitations

- **Protocol violations were `tool_choice` being ignored.** Found 2026-09-28: Ollama's OpenAI endpoint has no `tool_choice` field, so `required` was never enforced. D-023 replaces it with constrained decoding. Checked against LM Studio (Qwen3 27B: a greeting got a direct reply, a lookup made a real tool call, zero violations). Prod Ollama with `qwen2.5:7b` is not yet verified; see [GOALS.md](GOALS.md#current-operational-priorities).
- **Premature replies.** The model can call `reply` from its own knowledge instead of looking something up. Only the `turn` directive guards against this (D-025).
- **Tool choice is still the model's.** "What reminders do I have?" went to `status_summary` instead of `reminders_list` on 2026-09-29; the descriptions now say which is which, but nothing enforces it, and a verbatim tool's output cannot be dropped once called (D-014, D-035).
- **A live session can steer a fired reminder wrong.** The creation exchange sits in history, so the model's own confirmation is the nearest precedent when the reminder comes due. The timer branch in the directive counters it by instruction only (D-035).
- **A false reply is contradicted, not prevented.** Code appends what went wrong (D-033), but the model's own sentence can still be wrong — as in the 2026-09-29 "I couldn't find any reminders" turn. The warning block is what tells the user to distrust it.
- **Nothing makes the model choose the right tool.** In that same turn `reminders_cancel` was offered, needed no approval, and was never called. Closing a repeated tool ends the loop sooner but doesn't point at the tool that would have worked.
- **Existing `lessons.md` files name tools that no longer exist.** The `schedule_*` rename (D-047) does not rewrite per-person lesson files or saved transcripts, so lines like "list the schedule for the id, then cancel it" persist. They refer to nothing, and the block is explicitly guidance rather than fact, but they are noise until they age past the cap or an operator edits the file. The same files may hold lessons that are actively wrong — one held "Vary the method when using similar tools", which is the tool-hopping that D-047 diagnosed.
- **A wrong lesson is sticky.** A lesson the reflection pass gets wrong sits in every prompt for that person until it ages past the 1 KiB cap or a human edits `lessons.md` (D-034). Nothing validates a lesson against later turns.
- **Reflection depends on archiving.** Lessons are drawn when exchanges are archived — at idle close, or when a long session moves its oldest exchanges out (D-060) — and a crash before the sweep loses them.
- **Lessons don't transfer between people** (D-034), so a second user re-learns the same thing.
- **Planning is optional.** The model decides whether to call `plan`; a small model may skip it on multi-step work.
- **A turn can now use the whole 2m.** With no call cap (D-039), one slow or thorough turn blocks the queue for the full budget, where twelve calls used to end it sooner.
- **A fired reminder still has to choose to look.** The turn is told to search memory for the note's background, but nothing makes it; a note that drifted at creation is only recoverable if it does (D-041).
- **Search behaviour depends on the installed grep**, which is deployment config, not code. Prod is GNU grep inside the Alpine image (`apk add grep`, with a build-time assertion that the `grep` on `PATH` is GNU); the Ubuntu host's own grep never runs. Confirmed in CI on 2026-10-07: the package puts **GNU grep 3.12 at `/bin/grep`**, replacing the BusyBox applet, and the whole suite passes against it. An earlier attempt pinned `ENV GREP_BIN=/usr/bin/grep`, where it is not installed; the test stage caught it, and the same pin would have failed boot in prod. Paths are discovered with `command -v`, never assumed. `CheckGrep` performs a real search at boot and refuses to start if the rows are wrong, so a variant missing `-I` fails there rather than mid-turn. Verified 2026-10-06 against BSD grep 2.6.0-FreeBSD on macOS; GNU grep is covered by the `test` build target (`docker build --target test .`), which CI runs and which asserts the `grep` package really is GNU. `TOBEE_GREP_BINS` points `TestGrepConformance` at specific binaries, and a binary named there must pass rather than skip.
- **A symlinked area root is still followed.** `-r` refuses symlinks found while walking, which covers anything inside a scope, but an operator who points `WORKSPACE_AREA_*` at a path that *is* a symlink searches wherever it leads (D-043).
- **Grep patterns are grep's dialect.** `regexp=true` is POSIX extended (`-E`), not Go's `regexp`, so a pattern that works in code may not work here, and `loose` only covers separators (D-043).
- **A `#L..` span is only valid in the turn that found it.** Line numbers move when a file is rewritten; nothing detects a stale span, it just returns the wrong lines.
- **Transcripts written before D-042 still contain harness notes** — "(Same arguments as earlier…)" and `> outcome:` lines are in the archive on disk; nothing rewrites them, so a `history=true` search can still turn them up.
- **Recalling what was said is now explicit.** `history=true` is the only way into the conversation archive, and a fired reminder looking for its background has to pass it.
- **Coarse search reads whole files** (skipping anything over 1 MiB), so a large memory tree costs more per search than the old streaming scan.
- **Serial throughput.** One turn at a time, up to 2m each. A full queue (256) rejects new events with an ERROR log, and the sender is not notified.
- **At-least-once tasks.** A crash mid-turn replays the task on boot, which can repeat a reply or a side effect. A task is dropped after 2 attempts.
- **Session history is bounded.** A quarter of the prompt budget (10 KiB at the default window) of the newest exchanges; a 10-minute gap ends the conversation by design (D-028, D-060). Budgets are bytes estimated at 4 per token, not real token counts.
- **Reflection queue is in memory.** Archived parts wait for the next sweep (≤30s) to be reflected on; a crash in between loses those lessons, not the transcript (D-060).
- **Accounts must be linked by the operator** (`IDENTITY_<NAME>`) for a person to be recognized across connectors.
- **Old memory files keep their date-stamped names** from before D-030 (e.g. `2026.07.20-index.md`); nothing renames them, and they show up in `<memory-files>` looking like duplicates of `INDEX.md`.
- **The write guard is a heuristic.** It catches a directory over a file and sibling spelling variants; it won't catch `groceries.md` versus `shopping_list.md`, and it can refuse a genuinely new file whose name resembles an old one (D-036).
- **Duplicates already written are not merged.** Nothing reconciles `shopping_list.md` and `shopping_list/INDEX.md` after the fact; that is a manual clean-up.
- **A transcript can't be deleted through tobee** (D-037). Removing one is an operator's job on disk; there is no privacy-driven "forget this conversation" path.
- **The reserved-area migration guesses.** Person-root depth is inferred from the tree, shallowest match winning; a linked person with their own two-deep `conversations/` folder keeps it, but the rule is a heuristic, not a record.
- **A workspace area pointed at `data/` would reopen everything.** Nothing stops an operator configuring that (D-011, D-037).
- **Only reminders ping.** Any other reply arriving after a delay — a resumed parked task, an MCP notification — is not addressed to the person (D-036).
- **Answer matching is heuristic (D-018).** Without an explicit reply, the user's next message in that channel within 24h resumes the most recent question, even if it was about something else.
- **Logs run on one zone.** `TZ` is the instance's clock and the default for new users (D-031); a `TZ` change needs a restart. Logs are local time, so correlating them with UTC-stamped external systems means converting.
- **Every DM is a turn** (D-032). With `DISCORD_ALLOWED_USERS` empty, anyone who can DM the bot can spend a turn; the allowlist is the only gate.
- **Every message in a joined thread is a turn** (D-032). Once tobee posts in a thread it answers each following message there, even ones aimed at someone else.
- **Discord specifics:**
  - `Thread` is never set on outbound addresses, and `Send` ignores it; a thread works only because a message in one carries the thread's own channel ID.
  - Multi-chunk replies return only the last chunk's ID. Plan-message edits assume the announcement fits in one chunk.
  - Requires the privileged Message Content intent.
  - Answers to `user_ask` must be addressed (reply, mention, or name) like any message.
  - A bad token no longer exits the process; the source retries with backoff. CI checks `discord: connected` or `discord: idle (no users have Discord enabled)`; the CI DB has no users, so CI normally sees idle and never exercises the token.
  - The gateway opens up to one `DISCORD_POLL_INTERVAL` (10s) after a user turns Discord on or gets a link code. An outbound send queued in that window (or after everyone turns Discord off) fails with the idle error.
- **Email specifics:** HTML-only mail is skipped. Attachments are ignored. Subjects for reply threading are cached in memory, so replies after a restart use a generic subject.
- **External stdio servers** run inside the runtime image, which has no Node or Python.
- **External server tool lists** refresh on `list_changed`, but a server that drops is not reconnected until restart.
- **Timer events** carry no `MessageID`, so they get no progress reactions.
- **Hardcoded limits:** queue capacity (256), parked TTL (24h), task attempts (2), tool result cap (32 KiB), memory file cap (64 KiB).
- **Logs hold user content.** INFO records carry messages, tool results, and replies up to `LOG_CONTENT_LIMIT` bytes each. Anyone with log access can read them.
- **Reasoning capture depends on the server.** Only servers that return `reasoning_content` or `reasoning` separately are captured as `agent: reasoning`; a model that writes `<think>` inside its content shows up as `agent: model text`.
- **No container health endpoint.** Prod health is inferred from container state and boot log lines.

- **Email links trust the `From` header.** A self-link by email (D-065) proves the sender holds the code, not the mailbox; it is as strong as identity resolution, which trusts the same header, and only `EMAIL_ALLOWED` addresses can link.
- **A recurring reminder keeps the zone it was set in.** Changing the time zone setting moves one-shot display but not when an existing cron fires, until it is rescheduled with a new cron (D-055).
- **Orphaned legacy job files block the whole import.** Until the operator runs `tobee migrate -orphans=skip`, boot logs `jobs: legacy files not imported` and none of the old reminders fire (D-059).
- **Parked questions from before the identity import** carry the old `person:<name>` key and can only be resumed by an explicit reply or in the same channel; they expire within 24h.
- **Sign-in throttling is in memory.** Counts reset when `tobee-web` restarts and aren't shared between replicas; with one instance that's acceptable. Anyone can lock a known email out for up to 15 minutes at a time by failing its sign-in.

## Technical Debt

### Config and deploy drift

- The reflection pass has no budget of its own: it uses the model's own `LLM_TIMEOUT` and the root context, so a slow model delays the idle sweep.
- `Dockerfile` has no `USER` directive (runs as root).
- `Jenkinsfile` doesn't set `LLM_TEMPERATURE`, `LLM_API_KEY`, or any email or MCP variables; the defaults apply.

### Dead code

- `scope.UserScope.Key` carries two doc comments, the first describing the pre-D-027 `<connector>/<user>` key.

### Test coverage

Tests cover:

- `internal/agent`: context builder, `renderReply`, problem rendering and recovery, and end-to-end runtime tests against a scripted `llm.Model` (ask → park → resume; approval granted and declined; verbatim delivery; action lines; the logged chain; unreadable output dropped; a repeated read closing its tool; outcomes carried into the next turn and absent on a clean one)
- `internal/llm/openai`: request shape (structured output, no `tools` / `tool_choice`), schema building, ordering, and sanitizing, the tool menu, invalid-output rejection, native-call acceptance
- `internal/mcphost`: catalog, results, trust gating, server config, pinned resources
- `internal/taskqueue`: persistence, poison tasks, park/resume, expiry, capacity
- `internal/ingest`: dedup, allowlists, restart, runtime registration
- `internal/identity` and `internal/session`: account linking; history bounds, idle archive, transcripts
- `internal/telemetry`: categories, correlation, content limits
- `internal/connectors/email`: body parsing, threading headers, outbound allowlist
- `internal/connectors/discord`: every addressing rule that needs no gateway lookup, role-ping matching, DM scoping, the provisioning gate against a fake gateway, idle sends, `send_message` permissions
- `internal/scheduler`: local wall-clock formatting of fire times
- `internal/servers/{memory,status,system}`: memory path confinement and archiving, lessons pinning per user with caps, status rendering, pinned prompt resources
- `internal/agent` reflection: lessons drawn from recorded failures, clean sessions skipped, empty and unreadable answers dropped, disabled is safe
- `internal/agent`: the timer branch of the turn directive, present for a fired reminder and absent for a plain message
- `internal/abilities`: summary joins activity only and stays first-person; the report still lists every reporter
- `internal/servers/memory`: the pinned manifest (names only, transcripts counted, empty without a user), the duplicate-write guard and its stem matching, the reserved area (writes, appends, deletes and traversals refused; reads and search still working), the boot migration and its idempotence, and state outside the memory root being unreachable
- `internal/servers/reminders`: the pinned block appears on creation, is scoped to the user, is absent with no user, and disappears on cancellation without bookkeeping
- `internal/agent`: a stall is logged with its counters under its own tag, and the repeat and tool-closed events alongside it
- `internal/agent` and `internal/connectors/discord`: a timer reply pings the actor, a message reply doesn't, a connector without mentions is unchanged, and the ping uses the user snowflake
- `internal/sandboxfs`: path escapes rejected; grep's line, counting and context modes; loose patterns and `MatchNames`; a flag-shaped pattern staying literal and `dir` escapes refused; and `TestGrepConformance`, which replays the battery — symlink confinement and row shape included — against every grep on the machine, or those named in `TOBEE_GREP_BINS`
- `internal/servers/memory`: coarse counting mode naming files without leaking contents, line numbers reading back as `#L` spans (single and several per call), a bad fragment refused, a real file outranking a transcript that mentions the phrase far more often, the archive absent by default and ranked after user space with `history=true`
- `internal/agent`: a verbatim tool closing every verbatim tool once one has rendered
- `internal/servers/memory`: a lesson already learned dropped rather than re-dated, with its date, bullet, case and trailing stop ignored, and a new lesson still landing
- `internal/servers/memory`: a name match bringing the file's opening lines with it, the preview capped with the remainder counted, and content hits still reported by line
- `internal/servers/status`: the summary not verbatim and the report still verbatim
- `internal/agent`: an artifact dropped when `spoken` or a verbatim block already carries it, and kept when it adds something
- `internal/agent`: a spoken line dropped when the verbatim block already contains it (quoted whole, quoted in part, requoted with different case and spacing), kept when it says something of its own, and the narrowness of that test
- `internal/agent`: every prompt file scanned for call syntax and worked argument values
- `internal/scheduler`: the summary silent while reminders are only waiting, the report still listing them by text, and a fired reminder reported
- `internal/servers/reminders`: an update moving a reminder in place and keeping its id, fields not passed surviving, refusals (unknown id, nothing to change, `at` with `cron`, unparseable time) leaving the original untouched, a duplicate create refused by id with an unrelated one still allowed, and prompt normalisation with its short-prompt floor

No tests cover:

- `mcphost.sliceRanges` merging adjacent or overlapping spans — exercised through the memory server, never directly
- `internal/agent`: harness notes in their own messages and absent from the session
- the workspace and schedule servers
- `scheduler` (job replay, misfire)
- the Discord split, mention rewriting, and the two lookups behind the role and thread rules (both need a live gateway)
- IMAP polling and SMTP sending against a live server
- external servers over Streamable HTTP

## Active / Unmerged Work

- **`synth-slim-context-violations`** (obsolete since D-025: there is no synthesizer) (local, `9b07674`, 2026-07-19, not merged):
  - The synthesizer builds its own `[system, user request, directive]` messages.
  - Protocol violations become countable.
  - Addresses the "synth re-emits `step.finish.result` as text" failure.
- **`simple-continuation-fast-path`** (local, `9c3cb68`): confirmed 2026-10-07 — `git cherry main simple-continuation-fast-path` reports the patch as already upstream, so nothing is lost by deleting it.
- TODO: Delete both local branches. `simple-continuation-fast-path` is confirmed redundant; `synth-slim-context-violations` is still unmerged (`git cherry` shows `+`) but its synthesizer no longer exists, so the commit is unlandable as written.
