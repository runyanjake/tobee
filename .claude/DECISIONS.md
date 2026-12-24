# Decisions

Every design decision currently in force, numbered in the order it was made. Code comments and the other docs cite these IDs.

- **Status** is one of: *in force* (describes the running code), *in force, to be replaced by D-0xx* (an accepted decision will supersede it when built), or *accepted, not built*.
- To change a decision, edit its entry, or add a new one at the end and mark the old one replaced. Delete an entry only when nothing it describes remains, and update every reference in the same commit.
- Rejected designs are in [DESIGN.md](DESIGN.md#rejected-alternatives). History is in [IMPLEMENTATION.md](IMPLEMENTATION.md).
- The list was renumbered on 2026-12-20 to close gaps left by retired decisions. Commit messages from before that use the old numbers; the [old ID index](#old-id-index) maps them.

The next free ID is **D-067**.

## Foundations

### D-001 Standard Go layout
*In force.* Packages live under `internal/`, the binary is `server/cmd/tobee`, and the module is `github.com/runyanjake/tobee`.
**Why:** idiomatic Go.

### D-002 Memory is sandboxed
*In force.* Every memory read and write goes through `sandboxfs`, rooted at `data/memory`.
**Why:** the agent writes without approval, so any damage has to stay bounded.
**Cost:** no host-file access except through workspace areas (D-011).

### D-003 One serial worker
*In force, to be replaced by D-054.* One worker drains the task queue, one task at a time.
**Why:** no races on memory writes; replies stay in order.
**Cost:** one turn blocks every other turn for up to the turn budget.

### D-004 No command-prefix control plane
*In force.* There are no `!command` prefixes.
**Why:** they turned into a second control plane.
**Cost:** poking at tools needs Go tests or a live LLM.

### D-005 `data/` is never committed
*In force.* `data/` is fully gitignored, with no seed files.
**Why:** memory is private to each install.
**Cost:** a fresh install starts empty.

### D-006 System prompt is ordered fragments
*In force.* The system prompt is `server/prompts/system/*.md`, ordered by numeric prefix, served as pinned resources (D-024).
**Why:** small fragments are easy to edit.
**Cost:** order is a filename convention.

### D-007 Shared and per-user memory trees
*In force, to be replaced by D-051 and D-052.* Memory is split into `shared/` and a per-person tree, `users/<person>/` (`users/<connector>/<account>/` when unlinked). Scope travels on `ctx` and in MCP `_meta`.
**Why:** per-user isolation without a user table.
**Cost:** search and list must never cross user trees.

### D-008 Reporters own their status text
*In force.* Each subsystem exposes `Reporter.Render → (full, summary)`, and the status tools compose those.
**Why:** consistent wording, and no reaching into other packages.
**Cost:** each Reporter formats its own text.

### D-009 Model-created jobs survive restarts
*In force.* One JSON file per job; robfig cron for recurring jobs and `AfterFunc` for one-shots; replayed at boot; a missed one-shot is skipped.
**Why:** a reminder must survive a restart and reach the channel it came from.
**Cost:** a missed one-shot is dropped silently.

### D-010 Stable sections first in the system message
*In force.* The parts of the system message that rarely change come first.
**Why:** the LLM server can cache the prefix.
**Cost:** any reordering has to keep stable sections first.

### D-011 Workspace areas
*In force.* Operator-configured, sandboxed host directories (`WORKSPACE_AREA_*`). The area list is part of the workspace server's instructions.
**Why:** access only to directories the operator opts in to, with no discovery calls.
**Cost:** area names and descriptions are visible to the model.

## Model protocol

### D-012 Every model output is a tool call
*In force.* One nudge and one retry on unreadable output, then give up. No text fallbacks and no parsing tool calls out of prose (a salvage parser was reverted in `3e818f9`).
**Why:** every text escape hatch became its own class of "the model decided" bug.
**Cost:** an unreadable call costs a retry.

### D-013 One conversation per request
*In force.* One `Conversation` per request. The harness directive is its own `<phase>`-tagged message, and every call offers every tool.
**Why:** one system message makes prefix caching possible, and the user's words are never mixed with directives.
**Cost:** the whole transcript is resent on every call.

### D-014 Verbatim output is enforced in code
*In force.* A trusted tool marked `tobee/verbatim` has its result appended to the reply by code. `<context>` stamps the clock, and status takes a relative `window`.
**Why:** "relay verbatim" in a prompt was ignored, and the model invented windows and state.
**Cost:** a verbatim result is appended even when the reply isn't about it, so only `status_report` is verbatim (D-046).

### D-015 MCP is the only tool plane
*In force.* Built-ins are in-process MCP servers. The host aggregates `tools/list` into one catalog named `<server>_<tool>`, and each server's instructions come from `server/prompts/servers/`. The loop adds its own `reply` and `plan`.
**Why:** one path for built-in and third-party tools, a catalog that can't drift from what is callable, and names that are valid on every backend (no dots).
**Cost:** in-process servers can't see the turn's `ctx`, so scope rides in `_meta`.

### D-016 Ingest engine and durable task queue
*In force; the allowlists are to be replaced by D-053.* `Source`s register and unregister at runtime and restart with backoff. Events are deduped and allowlisted per source. Tasks stay on disk until done, with at most 2 attempts.
**Why:** any number of inputs through one path, with nothing lost on restart.
**Cost:** delivery is at least once, so a crash mid-turn can repeat a reply.

### D-017 A connector is a source, a channel and a server
*In force; the send destinations are to be replaced by D-058.* Code sends the reply to the origin. Messages anywhere else (`discord_send_message`, `email_send`) and questions (`user_ask`) are tools. The plan message is shown only where edits work.
**Why:** the reply can't be skipped or reworded, and the model can still reach people deliberately.
**Cost:** there are two ways to send text, and the prompts must say which is which.

### D-018 Clarifying questions park the task
*In force; resume matching is to be replaced by D-053.* `user_ask` sends the question and returns `tobee/await` keys. A matching answer within 24h resumes the task as request → question → answer.
**Why:** a turn can't wait minutes or hours for a person, and keeping a full transcript would bring back session state.
**Cost:** a resumed turn replans from scratch, and an unrelated next message can be taken as the answer.

### D-019 Pluggable reasoning strategy
*In force.* Reasoning schemes implement `Strategy`; `react` is the only one, selected by `AGENT_STRATEGY`.
**Why:** the operator can try other schemes without touching the runtime.
**Cost:** an interface with one implementation, by explicit choice.

### D-020 Trust is per MCP server
*In force; per-user server grants are added by D-053.* Built-in servers are trusted. An external server is untrusted unless `_TRUSTED=true`: it gets no scope, no prompt instructions, no verbatim/await and no subscriptions. Stdio servers get a minimal environment.
**Why:** third-party servers are the widest prompt-injection surface.
**Cost:** untrusted servers get less context and may be less useful.

### D-021 The LLM backend is configuration
*In force.* The backend is set entirely by `LLM_*` variables, and the OpenAI-compatible chat API is the contract.
**Why:** switching models or hosts needs no code change.
**Cost:** a backend without an OpenAI-compatible endpoint needs a proxy.

### D-022 Logs follow the reasoning chain
*In force.* Every record has a category (`input`, `thinking`, `action`, `output`, `llm`, `system`) and carries `task` / `step` from a context logger. INFO carries content capped at `LOG_CONTENT_LIMIT`; DEBUG adds the exact prompts, logged incrementally.
**Why:** one turn can be reconstructed and filtered without DEBUG.
**Cost:** user messages and tool output appear in INFO logs.

### D-023 One decision per model call
*In force.* The agent reaches a model only through `llm.Model.Decide`, which returns exactly one call to one offered tool. The provider enforces this with `response_format: json_schema` rather than `tools`/`tool_choice`, and appends a tool menu. `LLM_PROVIDER` selects the provider.
**Why:** Ollama ignores `tool_choice`; constrained decoding makes prose answers impossible.
**Cost:** one tool call per model call, menu tokens on every request, and the server must support `json_schema`.

### D-024 Readable content is MCP resources
*In force.* Servers expose content as resources whose URIs mirror the folder tree, read through the one `resources_read` tool. Trusted servers can pin resources into the system prompt (capped at 32 KiB, highest priority first).
**Why:** one read path for built-in and third-party content, using the same mechanism as the system prompt.
**Cost:** pinned resources are read every turn, and untrusted servers can't pin.

### D-025 A turn is one tool-calling loop
*In force.* Each model call picks one tool from the catalog plus `reply` and `plan`, until it calls `reply`. `plan` is a model-maintained checklist, shown only for two or more steps where the message can be edited.
**Why:** fixed plan/execute/synthesize phases turned a greeting into a plan, a checklist and two replies.
**Cost:** multi-step structure depends on the model choosing to call `plan`.

### D-026 Tool categories come from MCP annotations
*In force.* `read` (readOnlyHint), `write` (openWorldHint false), `external` (anything else), and `finish` for the loop's own tools. They group the tool menu and nothing else.
**Why:** helps the model tell answering apart from acting, using standard fields.
**Cost:** annotations are hints, and untrusted servers can mislabel tools.

## People, memory and grounding

### D-027 A person is a set of linked accounts
*Replaced for linked accounts by D-051 and D-056.* A linked account's person is its user ID, so sessions, memory and parked questions key on that. An unlinked account is still its own person (`<connector>:<account>`) until admission requires a user (D-053). `IDENTITY_<NAME>` entries are only imported once as users.
**Why:** memory follows the human, not the account.
**Cost:** a file already in the user's folder blocks the same name from an account's old folder; those are logged and merged by hand.

### D-028 One live session per person
*In force.* Each session holds the person's messages, tool calls with real results, and delivered replies. It is injected as history until `SESSION_IDLE_TIMEOUT`, then archived by code as a transcript.
**Why:** follow-ups need the previous turn, and a record of what happened can't hallucinate the way a model-written summary did.
**Cost:** history takes up to a quarter of the prompt budget (D-060), and a long idle gap loses context by design.

### D-029 Grounding is enforced in code
*In force.* Every non-read call becomes an action line under the reply with its real outcome. A destructive call runs only after a plain yes to a code-written confirmation.
**Why:** the model claimed deletions it never made, and no prompt can prevent that.
**Cost:** an extra round trip for every destructive call.

### D-030 Paths are used as given
*In force.* Memory and workspace paths are written exactly as given, with no date prefix or renaming.
**Why:** date-stamping made `INDEX.md` unreachable.
**Cost:** dated file names are now the model's choice.

### D-031 One wall clock
*In force; user-facing times replaced by D-055.* `TZ` pins `time.Local` at boot and is the zone for logs and new users. Everything a person reads — `<context>`, reminder times — is in their own zone (D-055).
**Why:** a UTC-only container set reminders at the wrong time and showed times nobody could check.
**Cost:** one zone per instance.

### D-032 Discord addressing rules
*In force; `DISCORD_ALLOWED_USERS` is to be replaced by D-053 and D-058.* A message is for tobee if it is a DM, mentions it, replies to it, names it, pings a role it holds, or is in a thread it belongs to. Each rule names itself in the log. Which server channels are answered is the sender's own channel list, checked at admission (D-058); DMs are never scoped out.
**Why:** role pings and DMs were being dropped as ambient chatter.
**Cost:** role and thread checks need cached lookups, and every DM is a turn.

### D-033 Problems are recorded in code
*In force.* A turn records what went wrong (`Turn.Problems`). Unrecovered problems are shown under the reply, which is what the session records; all of them also go into the exchange's `Outcome`, kept in the transcript and read by reflection (D-060). A repeated call isn't re-run, and a tool refused twice is closed for the turn.
**Why:** the model looped twelve times and then denied there was anything to do, and nothing contradicted it.
**Cost:** a warning block on any turn with a problem, and a stuck loop still costs three steps.

### D-034 Two memory tiers
*In force.* **Core** is one capped file, `.tobee/lessons.md` (1 KiB), pinned into every prompt and written by a reflection pass over failed sessions (gated by `AGENT_REFLECT`). **Everything else** stays tool-read.
**Why:** a lesson the model must always follow can't depend on the model choosing to look it up.
**Cost:** one model call per failed session, and a wrong lesson persists until it ages out or is deleted.

### D-035 Code speaks as tobee, in the first person
*In force.* Reporter summaries, the failure block and fallbacks speak about what tobee did. Summaries report activity, never inventory. A fired reminder is said, not described.
**Why:** status plumbing in the third person was being delivered as answers.
**Cost:** Reporter wording lives in Go, next to the facts.

### D-036 What exists is context
*In force.* `<memory-files>` pins the user's saved paths (capped). A write that would create a second home for something is refused. What a turn did is carried by the action lines in its recorded reply (D-060). A fired reminder pings its person.
**Why:** tobee wrote a second shopping list because nothing showed it the first one.
**Cost:** two capped pinned blocks, and the write guard can refuse a legitimately new file.

### D-037 tobee's own state is protected
*In force.* Sessions, tasks and jobs live outside the memory sandbox. `.tobee/` in any scope is code-owned: readable, never writable by a tool.
**Why:** a request or an injection shouldn't be able to rewrite the record or the lessons.
**Cost:** deleting a transcript is an operator's job.

### D-038 Look up coarse, then fine
*In force.* Count or list first, then read the part that matters with a `#L<from>-<to>` fragment, which the host parses for any server.
**Why:** twenty snippets that answered nothing led the model to re-read whole files.
**Cost:** a line range is valid only within the turn that found it.

### D-039 No cap on tool calls
*In force.* A turn ends when it replies, stalls (three calls in a row with nothing new), passes the size backstop, or reaches the reply reserve of `AGENT_TURN_BUDGET`.
**Why:** a count punished honest work and still let tight loops run.
**Cost:** a turn that needs many distinct calls can use the whole budget.

### D-040 Every log line has a tag
*In force.* Each log line opens with a `[TAG]` derived from its message.
**Why:** the reasoning chain is easy to follow by eye.
**Cost:** a tag is only as good as the message wording.

### D-041 A fired reminder is a full turn
*In force.* Pending reminders, keyed by user ID (D-051), are pinned as `<reminders>`. A fire runs the full loop, which searches memory for whatever background the note leaves out. Each kind of stall has its own log event.
**Why:** the job store owns *when* and memory owns *what*, and every feature gets context the same way.
**Cost:** a fire costs a full turn.

### D-042 A lookup finds the thing, not the talk about it
*In force.* Search matches file names, saved conversations need `history=true`, harness notes are their own messages and never saved, and the first verbatim result closes every verbatim tool for the turn.
**Why:** a shopping-list search returned twenty transcript hits and never the file.
**Cost:** recalling what was said needs `history=true`.

### D-043 Search is real grep
*In force.* `sandboxfs.Grep` runs `grep(1)` inside the sandbox from typed options. The argv is the security boundary, and boot runs a real search before serving.
**Why:** a grep rewritten in Go was where the bugs lived.
**Cost:** a process per search, and behaviour depends on the installed grep (the image ships GNU grep).

### D-044 A reply says each thing once
*In force.* A spoken line already contained in a verbatim block is dropped. Summaries carry only what happened, and report rows name the reminder.
**Why:** the user read the same status line twice, and a reminder count made `status_summary` look like the reminder tool.
**Cost:** an intended introduction that quotes the block is dropped.

### D-045 Reminders are edited, not re-created
*In force.* `reminders_update` patches a job by id. `reminders_create` refuses a plain duplicate and names the id.
**Why:** a "move it to 1pm" request created a second reminder whose prompt was the instruction.
**Cost:** a text test can refuse a genuinely new reminder with overlapping words.

### D-046 Every step leaves a next step
*In force.* A name match carries the file's first 12 lines. An artifact repeating `spoken` or a verbatim block is dropped. `status_summary` is no longer verbatim.
**Why:** a bare URI sent the model round four more searches, and the answer was then printed twice.
**Cost:** a preview reads a file per name match.

### D-047 Tools are named the way users talk
*In force.* The schedule server is `reminders`. Prompts never explain why a tool is unnecessary, and duplicate lessons are dropped.
**Why:** "list my reminders" went to status tools because nothing was called a reminder.
**Cost:** a rename leaves stale names in saved lessons and transcripts.

### D-048 Prompts never show a specimen
*In force.* No example of what the model should produce appears in any prompt, and a lesson is never about call mechanics.
**Why:** the reflect prompt's example came back as the literal lesson seven times.
**Cost:** lessons are vaguer without a specimen.

### D-049 Two prod LLM backends
*In force.* `LLM_BACKEND` in the `Jenkinsfile` chooses the bundled Ollama sidecar or the host's shared llama.cpp server. Preflight refuses llama.cpp with under 12288 tokens of context.
**Why:** both servers together put two 7–8B models on one 8 GB GPU.
**Cost:** the shared server's models are configured outside this repo, and it reloads after another app's call.

### D-050 LLM settings follow the host style guide
*In force.* Variables are `LLM_*`, `LLM_BASE_URL` includes `/v1`, and `LLM_MODEL` is required, per `ai/STYLE_GUIDE.md` in `olomana-repo`.
**Why:** every app on the shared server uses the same names and URL shape.
**Cost:** an existing `.env` needs a one-time edit.

## Multi-user platform

Accepted 2026-12-20 (PWS-108). The target design is in [DESIGN.md](DESIGN.md#multi-user-platform-accepted-not-built).

### D-051 The user ID is the root key
*Built (PWS-109, PWS-112, PWS-118): ingest resolves accounts through `user_integrations`, a linked user's sessions, memory and reminders key on the user ID, and admission drops an unknown account (D-053).* `u-<uuid>` is the only identity. Connector accounts are properties of a user, resolved once at ingest. Everything a person owns is keyed by it, and an unknown account is not a user.
**Why:** each subsystem had chosen its own key, and every mismatch was a cross-user or lost-data bug.
**Cost:** someone has to create a user before tobee will answer them.

### D-052 SQLite, through a per-user handle
*Partly built (PWS-109, PWS-112): `users`, `user_integrations`, `web_sessions` and `jobs` are in `internal/store`. Sessions and tasks are still files.* Users, integrations, jobs, sessions and tasks live in `data/tobee.db` (`modernc.org/sqlite`); memory stays as files. Per-user tables are reachable only through `store.For(userID)`, which adds the filter itself. Cross-user access is an operator-only handle that tools never receive.
**Why:** scoping should be impossible to forget, and provisioning and migration need transactions.
**Cost:** a new dependency, and backups need the database file too.

### D-053 One permission layer
*Partly built (PWS-118): the admission precheck, `authz.Checker.Admit`, runs in `ingest.Engine` before enqueue and drops unknown accounts, inactive users, a disabled feature and a Discord server channel the user hasn't added. Not yet: rate limits, per-tool checks, resume.* `internal/authz` is checked at admission (active user, rate limit), before every tool call (grants, ownership of the thing touched, no user writes to `shared/`; only the backend changes it, D-063), and on resume (only the asked user's answer counts). A denial is a `permission` problem: logged as `authz: denied`, returned to the model, and shown under the reply. Feature flags are read through it too.
**Why:** ownership checks were missing or scattered, and a prompt is never a guard.
**Cost:** every tool needs an ownership rule, and one without a rule is denied.

### D-054 Worker pool, one turn per user
*Accepted, not built.* `AGENT_WORKERS` workers dispatch round-robin across users, running at most one turn per user at a time. `LLM_CONCURRENCY` gates model calls, and waiting for that gate doesn't count against the turn budget.
**Why:** one user's turn blocked everyone, and serial order only ever mattered within one user.
**Cost:** shared state needs locks, and one GPU still serializes model calls.

### D-055 Time zone is a user setting
*Built (PWS-109, PWS-112).* `<context>`, reminder confirmations, `reminders_list`, `<reminders>` and the `schedules` report use the user's zone; an `at` without an offset is read in it, and a cron runs in the zone the user had when it was set or last rescheduled (`jobs.timezone`). `users.timezone` is used for everything a person reads. The instance `TZ` is the default and the zone for logs.
**Why:** one instance zone was wrong for everyone outside it.
**Cost:** log times and reply times can differ.

### D-056 Users are provisioned by code
*Built (PWS-109): `users.Service`, the `tobee user` command and the web app (D-062).* `CreateUser` inserts the row with default settings and creates the user's memory folder in one transaction. Linking an integration is a separate step. There are no per-user env vars, and a `tobee user …` command stands in until the web app exists.
**Why:** adding a person used to mean a redeploy.
**Cost:** a schema change for each new setting.

### D-057 One turn record, presented per connector
*Accepted, not built.* Each turn produces input, plan, steps (each with its authz decision), problems, status and reply. Each connector renders that record through `delivery.Presenter` (`Start` / `Update` / `Finish`). The turn is still one loop (D-025).
**Why:** progress and failure display were wired to Discord, and permission denials need a place in the reply.
**Cost:** a presenter per connector.

### D-058 Per-user connector settings
*Partly built (PWS-116, PWS-118): each user's Discord channels are a setting, and admission answers in a server channel only if it (or a thread's parent) is one of the sender's; `DISCORD_CHANNEL_ID` is gone. Not yet: send destinations.* Webhooks, allowed channels and email recipients are per-user settings. App credentials (bot token, application ID, the agent's mailbox) stay in env. Send tools post only to a destination the user has configured, chosen by name.
**Why:** one user could make tobee post or mail anywhere it could reach.
**Cost:** users must configure destinations before tobee can post for them.

### D-059 A migration that can't half-run
*Built for jobs (PWS-112): `tobee migrate`; sessions and tasks not yet.* Migrations are numbered and transactional. `--dry-run` lists records it can't attribute to a user, the real run fails on them unless they are explicitly skipped, and legacy files are moved, not deleted. The cross-user reminder and resume bugs are fixed on the file-backed code first.
**Why:** rekeying every store at once can strand a reminder or merge two users' memory.
**Cost:** a slower boot on the migrating release, and the operator has to read the dry run.

### D-060 Chat state is sized, locked and recorded one way each
*In force.* **Size:** every prompt budget is measured with `llm.Size` and derived from `LLM_CONTEXT_TOKENS`. History gets a quarter of the prompt budget, and the turn backstop gets all of it. **Growth:** a live session over the prompt budget moves its oldest exchanges into its one transcript, which continues in a new file only at the 64 KiB memory cap. **Locking:** a per-person lock covers history, recording and archiving, and reflection runs from the sweep, never on a turn's path. **Recording:** the strategy marks its closing call unrecorded (`Conversation.Unrecord`), and the runtime records the delivered reply, action lines included. No `<outcome>` message is injected between turns.
**Why:** fixed byte constants ignored the real context window; a long session could never be archived; archiving could delete a newer session's file; and the `<outcome>` message repeated what the reply already said.
**Cost:** budgets are estimated at 4 bytes per token, not counted. Lessons waiting for the next sweep are lost in a crash.

### D-061 Settings sync by version
*In force.* Every settings write bumps `users.settings_version`, and only if the writer still holds the version it read (`ErrStale` otherwise). The agent caches each user's settings with their version; at the start of every turn it reads just the version, reloads the row only if it moved, and refuses a disabled user (`authz: denied`). A form submitted with an old version is refused and shows the current settings.
**Why:** settings are edited in another process, and the agent must pick them up on the next message without a restart or a push channel; the same number stops two editors silently overwriting each other.
**Cost:** one indexed read per turn, and a settings change applies from the next message, not mid-turn.

### D-062 The web app is its own service
*In force.* The repository has three areas: `server/` (the agent and the infrastructure it runs on: containers, LLM sidecar, data volume), `web/` (the settings web app, binary `tobee-web`) and the root `internal/` (only code both use). Each service has its own Dockerfile, compose project (pinned name) and Jenkins pipeline. It shares only `data/tobee.db` and the memory root with the agent, and picks up settings changes through D-061. The rule that the services never call each other is replaced by D-066: the web app calls the agent's HTTP API. Server-rendered `html/template` pages, no JavaScript. People sign themselves up (`/signup`, closable with `WEB_SIGNUP=false`, gated by `WEB_SIGNUP_CODE`). Sign-in is an email and password (D-064, PBKDF2-SHA256), a random cookie token stored hashed, and a per-session CSRF token on every form. Failed sign-ins are throttled in memory per email and per client IP with exponential backoff (PWS-113); the client IP comes from `X-Forwarded-For` only when `WEB_TRUST_PROXY=true`. Users link their own Discord and email accounts with a one-time code (D-065).
**Why:** the web app deploys, restarts and fails independently of the agent, and keeping it server-rendered adds no frontend toolchain.
**Cost:** two processes on one SQLite file (WAL, one host).

### D-063 Users are independent silos
*In force.* Every user signs up and uses tobee on their own. There are no roles, no admin or owner users, and no user acts on another: the web app only ever acts on the signed-in user, and no URL names a user. Changes to anyone else's data (disabling a user, linking an account for someone, fixing a record) are made from the backend: the `tobee user` command, a future backend-only admin API, or direct database access. `users.role` is no longer read or written and is dropped in a later release (D-059). This replaces the owner/member roles of the first PWS-109 build, and D-053's owner-only `shared/` writes become backend-only.
**Why:** users are not managed by other users; one admin user would be the one account whose compromise reaches everyone.
**Cost:** operator work needs shell or database access to the host.

### D-064 Sign in with an email; a user is named by first and last name
*In force.* A user signs in with their email address and password; there is no username. Sign-up asks only for first name, last name (optional), email and password, and everything else is set later in settings. Emails are trimmed and lowercased, and must be a bare address with a dotted domain. The email lives in the existing `users.login` column (unique), so no column is renamed; `first_name` and `last_name` were added by migration 2, which copied each existing `display_name` into `first_name`. `display_name` is still written as the full name and dropped in a later release (D-059). A user created before this, or imported from `IDENTITY_<NAME>`, keeps their old login until the backend sets an email with `tobee user email <old> <new>`.
**Why:** the sign-in page asked for a "Login" without saying what that was, and a username added nothing a name and an email don't already give.
**Cost:** users from before the change can't sign in to the web app until an email is set for them, and email changes are backend-only for now (no verification flow).

### D-065 Users link their own accounts with a one-time code
*In force.* On `/settings` a user gets a code (`TOBEE-XXXX-XXXX`, 40 random bits, valid 15 minutes, stored as a SHA-256 hash in `link_codes`, one pending per user; a new one replaces it). They send it to tobee from the account to link: a Discord DM, or an email from the address. The connector looks for a code in every inbound message before it emits anything, so the message never becomes a task or reaches the model; it confirms the link (or refuses it) with a code-written reply. The link is the account the connector authenticated as the sender, written with `user_integrations.verified_at` (migration 4, NULL for backend links). A code is spent only when the link is made: an unknown, expired or replaced code, a disabled user, or an account already linked to anyone is refused and the code, if valid, stays usable until it expires. A code seen in a Discord guild channel is revoked, since anyone reading it could link their own account to its owner. Linking merges the account's old unlinked memory folder, as a backend link does. `tobee user link` stays for operator fixes.
**Why:** users are silos (D-063) and must be able to link without the operator, but a self-link the account's owner didn't prove would hand that account's messages and memory to whoever claimed it.
**Cost:** email proof rests on the `From` header, the same trust identity resolution already gives it, and only addresses on `EMAIL_ALLOWED` can link, because other mail is never read. A Discord user not on `DISCORD_ALLOWED_USERS` can link but is still dropped at ingest. Codes have no attempt limit; 40 bits over 15 minutes is out of reach at Discord and email rates.

### D-066 The backend serves an HTTP API to the web app
*In force (PWS-122); replaces the "services never call each other" part of D-062.* The agent runs a `net/http` server (`server/internal/api`) on `API_ADDR` (default `:8081`; empty runs none) and is the web app's API for stateful operations: the backend is a set of APIs and jobs that keep the persistence stores in sync. Responses are always JSON; errors are `{"error":"<code>"}` (`not_found`, `method_not_allowed`, …). Timeouts: read header 5s, read 10s, write 10s, idle 60s; on shutdown it drains for up to 5s. The first endpoints are `GET /healthz` and `GET /v1/discord/install`, which returns the bot's application ID and install link, or `404 discord_not_configured`. The ID is server env `DISCORD_APPLICATION_ID` (Jenkins credential `tobee-discord-application-id`), validated once at boot as a 17–20 digit snowflake; an invalid value is logged and treated as unset. The API is reachable only on the internal Docker network, never on a host port or through Traefik. The web app still reads `tobee.db` directly for everything else until later tickets move it behind the API.
**Why:** the web app should not hold the agent's config or rebuild what the agent owns, and an API gives later stateful operations one owner. The install link no longer depends on the Discord gateway being open.
**Cost:** there is no web→backend auth yet, so the API serves only data that isn't user-scoped and relies on network isolation. The web app must render a fallback whenever the agent is down.

## Old ID index

Commits and notes from before 2026-12-20 use these numbers. Retired decisions were superseded entirely; their text is in git history (`git show 1f2f5c5:.claude/DECISIONS.md`, and `.claude/DESIGN.md` before this commit).

| Old | New | | Old | New | | Old | New |
|---|---|---|---|---|---|---|---|
| D-001 | retired → D-012, D-023 | | D-027 | retired → D-028 | | D-053 | D-035 |
| D-002 | D-001 | | D-028 | retired → D-015 | | D-054 | D-036 |
| D-003 | D-002 | | D-029 | D-013 | | D-055 | D-037 |
| D-004 | retired (non-goals in GOALS.md) | | D-030 | D-014 | | D-056 | D-038 |
| D-005 | D-003 | | D-031 | retired (reverted) | | D-057 | D-039 |
| D-006 | retired → D-006 | | D-032 | retired → D-025 | | D-058 | D-040 |
| D-007 | D-004 | | D-033 | D-015 | | D-059 | D-041 |
| D-008 | D-005 | | D-034 | D-016 | | D-060 | D-042 |
| D-009 | retired → D-017 | | D-035 | D-017 | | D-061 | D-043 |
| D-010 | retired → D-028 | | D-036 | D-018 | | D-062 | D-044 |
| D-011 | retired → D-028 | | D-037 | D-019 | | D-063 | D-045 |
| D-012 | D-006 | | D-038 | D-020 | | D-064 | D-046 |
| D-013 | D-007 | | D-039 | D-021 | | D-065 | D-047 |
| D-014 | D-008 | | D-040 | D-022 | | D-066 | D-048 |
| D-015 | D-009 | | D-041 | D-023 | | D-067 | D-049 |
| D-016 | retired → D-028 | | D-042 | D-024 | | D-068 | D-050 |
| D-017 | D-010 | | D-043 | D-025 | | D-069 | D-060 |
| D-018 | D-001 | | D-044 | D-026 | | D-070 | — |
| D-019 | D-011 | | D-045 | D-027 | | D-071 | — |
| D-020 | retired → D-025 | | D-046 | D-028 | | D-072 | — |
| D-021 | D-008 | | D-047 | D-029 | | D-073 | — |
| D-022 | retired → D-025 | | D-048 | D-030 | | D-074 | — |
| D-023 | retired → D-025 | | D-049 | D-031 | | D-075 | — |
| D-024 | retired → D-025 | | D-050 | D-032 | | D-076 | — |
| D-025 | D-012 | | D-051 | D-033 | | D-077 | — |
| D-026 | retired → D-034 | | D-052 | D-034 | | | |

D-069 is the chat-state decision merged from PR #1. The multi-user decisions were briefly drafted as D-069 to D-077 in PWS-108 before renumbering; they are D-051 to D-059.
