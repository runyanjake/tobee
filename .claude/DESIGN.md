# Design

The container-level deployment diagram is in the [README](../README.md#system-design). This file covers what happens inside the `tobee` process.

## Architecture

One Go process, organized as an input side, a core, and an output side:

- **Ingest.** Sources (Discord, email, scheduled jobs, MCP resource subscriptions) emit `event.Event`s. The ingest engine supervises the sources, drops duplicates and senders that aren't allowed, and writes each event to a durable task queue (D-016).
- **Core.** A single serial runtime takes one task at a time and hands it to a reasoning `Strategy` (D-003, D-019). The runtime handles scope, the turn budget, delivery, and parking.
- **Tools.** Everything the model can do goes through the MCP host. Built-in capabilities are in-process MCP servers. External servers connect over stdio or Streamable HTTP. The model sees one catalog of `<server>_<tool>` names (D-015).
- **Delivery.** The reply to the event's origin is sent by code through the delivery router. Messages anywhere else are tool calls (D-017).

A **connector** is one package that plays all three roles for an external system. For example, `connectors/discord` is an ingest source, a delivery channel, and an MCP server.

```mermaid
flowchart LR
    subgraph sources["Ingest sources"]
        discordSrc["discord.Bot"]
        emailSrc["email.Mailbox"]
        jobs["scheduler.JobManager"]
        resSrc["mcphost.ResourceSource<br/>(per subscribed server)"]
    end
    engine{{"ingest.Engine<br/>supervise · dedup · allowlist"}}
    queue[("taskqueue.Queue<br/>data/tasks/{pending,parked}")]
    subgraph core["agent.Runtime (1 goroutine)"]
        ctxb["ContextBuilder"]
        strat["Strategy: Loop (ReAct)<br/>one tool per call until reply"]
    end
    llm["llm.Model<br/>openai provider · json_schema"]
    host["mcphost.Host<br/>catalog · trust · _meta"]
    subgraph builtin["Built-in MCP servers (in-memory)"]
        mem["memory"]
        ws["workspace"]
        sch["schedule"]
        st["status"]
        usr["user"]
        res["resources"]
        sys["system<br/>(pinned prompts)"]
        dsrv["discord"]
        esrv["email"]
    end
    ext["External MCP servers<br/>(stdio / HTTP)"]
    out["delivery.Router"]

    discordSrc & emailSrc & jobs & resSrc --> engine --> queue --> core
    ctxb -.->|servers + instructions| host
    strat --> llm
    strat -->|tools/call| host
    host --> builtin
    host --> ext
    sch --> jobs
    usr -->|question| out
    core -->|reply to origin| out
    out --> discordSrc & emailSrc
```

### Components

| Component | Package | Responsibility |
|---|---|---|
| `Event`, `Address` | `internal/event` | Normalized inbound event: ID (dedup key), source, kind (`message` / `timer` / `notification`), actor, origin address, message ID, in-reply-to, content. `ResumeKeys` builds the keys that match parked tasks. |
| `ingest.Engine` | `server/internal/ingest` | `Register` / `Unregister` sources at any time. Supervises each `Source.Run` and restarts it with backoff (1s doubling to 1m; reset after 1m of health). Dedups on `(source, ID)` over the last 1024 events. Applies per-source actor allowlists. `ingest` Reporter. |
| `taskqueue.Queue` | `server/internal/taskqueue` | Durable FIFO. One JSON file per pending task; capacity 256. A task is removed only on `Done` or `Park` (at-least-once). A task dequeued 2 times without finishing is dropped at boot. Also holds parked tasks (24h TTL). `tasks` Reporter. |
| `agent.Runtime` | `server/internal/agent/runtime.go` | Serial worker. For each task: attach scope, build the system message, run the strategy, then deliver the reply or park the task. |
| `Strategy` / `Loop` | `server/internal/agent` | A reasoning scheme: fills `Turn.Reply` or `Turn.Await`. `Loop` (`react`) is the tool-calling agent loop and the only one (D-019, D-025). |
| `ContextBuilder` | `server/internal/agent/context.go` | Builds the system message: prompt fragments, `<servers>`, `<context>`. |
| `Plan` / `reply` | `server/internal/agent/plan.go`, `reply.go` | The loop's own tools: `plan` keeps the checklist the user sees; `reply` ends the turn, rendered by `renderReply`. |
| `mcphost.Host` | `server/internal/mcphost` | One MCP client session per server. Aggregates `tools/list` into the catalog and refreshes on `notifications/tools/list_changed`. Routes calls with a per-call timeout (30s default) and caps results at 32 KiB. Enforces trust (D-020). `mcp` Reporter. |
| `mcphost.LoadServers` | `server/internal/mcphost/config.go` | Parses `MCP_SERVER_<NAME>_*` into external server configs and builds their transports. |
| `mcphost.ResourceSource` | `server/internal/mcphost` | Ingest source over `resources/subscribe`. Each update is read and emitted as a `notification` event. |
| `mcpserver.Server` | `server/internal/mcpserver` | Builder for built-in servers. Re-attaches scope from `_meta`, turns handler errors into error results, recovers panics, and carries tobee metadata (`tobee/verbatim`, `tobee/await`). |
| Built-in servers | `server/internal/servers/{memory,workspace,schedule,status,user,resources,system}` | `memory_*`, `workspace_*`, `reminders_*`, `status_*`, `user_ask`, `resources_*`; `system` serves the pinned prompt resources. |
| Discord connector | `server/internal/connectors/discord` | Gateway source (provisioning gate, addressed-message filter, mention rewriting), `Send` / `Edit` / `React` channel with 2000-character splitting, `discord_send_message` (checked against the caller's settings), `discord` Reporter (`idle` / connected). |
| Email connector | `server/internal/connectors/email` | IMAP poller source (allowlisted senders, unseen only, ≤20 per poll, quoted history stripped), SMTP channel with `In-Reply-To` threading, `email_send`, `email` Reporter. |
| `JobManager` | `server/internal/scheduler` | Model-created jobs as an ingest source: robfig cron for recurring, `time.AfterFunc` for one-shots, the `jobs` table keyed by user, `schedules` Reporter scoped to the asking user. |
| `delivery.Router` | `server/internal/delivery` | Connector name → `Channel`; optional `Editor` and `Reactor` interfaces. |
| `llm.Model` | `server/internal/llm` | The agent's only interface to a model: `Decide(ctx, msgs, tools)` returns exactly one tool call. `ErrInvalidDecision` marks unreadable output (D-023). |
| OpenAI-compatible provider | `server/internal/llm/openai` | Implements `llm.Model` with `response_format: json_schema` — no `tools`, no `tool_choice`. Builds the decision schema, sanitizes tool schemas to grammar-safe keywords, appends the tool menu, parses the choice, and reads reasoning and token usage. Bearer key optional. |
| `abilities.Registry` | `server/internal/abilities` | Collects `Reporter.Render` output from each subsystem, sorted by name. |
| `sandboxfs.FS` | `internal/sandboxfs` | Filesystem rooted at one directory. Rejects paths that escape it. Per-instance file size cap. |
| `telemetry` | `internal/telemetry` | Log categories, a context-carried logger for correlation attributes, content truncation, and the handler that tags untagged records `cat=system` (D-022). |
| `identity.Directory` | `server/internal/identity` | Links connector accounts to one person from `IDENTITY_<NAME>`. Unlinked accounts are their own person, `<connector>:<account>` (D-027). |
| `session.Store` | `server/internal/session` | Each person's live conversation across connectors: saved to `data/sessions/`, injected as history, archived to memory after `SESSION_IDLE_TIMEOUT` (D-028). |
| `scope.UserScope` | `internal/scope` | Connector, user, user name, channel, and thread. Travels on `ctx` in the runtime and as `_meta["tobee/scope"]` to trusted servers. `Dir()` returns the person's memory tree, `users/<person>` (or `users/<connector>/<account>` when unlinked), sanitized. |

### Wiring order (`server/cmd/tobee/main.go`)

1. Load `.env`. Read env vars (see the [README](../README.md#configuration--environment-variables)).
2. Create the LLM client, the memory FS (`DATA_DIR/memory`, 64 KiB cap), and the workspace areas.
3. Create the abilities registry, delivery router, task queue (`DATA_DIR/tasks`), and ingest engine. Load `IDENTITY_*` into the identity directory, give it to the engine, move any newly linked memory folders (D-027), open the session store (`DATA_DIR/sessions`, `SESSION_IDLE_TIMEOUT`, archiving through the memory server) (D-028), and create the MCP host.
4. For each configured connector (Discord if `DISCORD_TOKEN`; email if `EMAIL_IMAP_ADDR`), register its delivery channel, ingest source, allowlist, MCP server, and Reporter. Exit if there are none.
5. Import any legacy `DATA_DIR/scheduler/jobs/*.json` (refused, with an error log, if one can't be attributed), create `JobManager` on the store and register it as a source.
6. Connect the built-in servers `memory`, `status`, `schedule`, `user`, `resources`, `system` (pinned prompts; a load failure is logged, not fatal), and `workspace` (only if areas are configured). Each one's instructions come from `server/prompts/servers/<name>.md`.
7. Connect external servers from `MCP_SERVER_*`. A failure is logged and skipped. Register a `ResourceSource` for each server with subscriptions.
8. Load the system prompt fragments and state templates. If any are missing, log `prompts: MISSING` at ERROR and keep running.
9. Build the strategy named by `AGENT_STRATEGY` and the runtime.
10. Start the backend API on `API_ADDR` (skipped when empty; a failed bind exits), then the engine and the runtime. Log `tobee is running`. A source that fails to start is retried in the background; CI also waits for `discord: connected` or, with no users wanting Discord, `discord: idle (no users have Discord enabled)`.

## Ingest and Tasks

### Event flow

1. A source calls `emit(event)`.
2. The engine fills in `Source`, `ID`, `Received`, and `Actor.Person` if they are missing. It drops duplicates, then drops events whose actor is not on that source's allowlist. Events with no actor, such as timers, skip the allowlist.
3. `Queue.Enqueue` checks the event's resume keys against parked tasks. If one matches, the new task carries a `Resume`.
4. The task is written to `data/tasks/pending/<nanos>-<id>.json` and the runtime is signalled.
5. The runtime dequeues the task, increments `Attempts` on disk, and runs the turn. Then it calls `Done`, which deletes the file, or `Park`.

### Sources

| Source | Kind | Actor | Origin | Admission |
|---|---|---|---|---|
| `discord` | `message` | author ID / display name | `discord:<channel>` | Addressed messages only (below). `DISCORD_ALLOWED_USERS` narrows further; admission then needs a server message to be in one of the sender's channels. |
| `email` | `message` | sender address | `email:<sender>`, thread = Message-ID | `EMAIL_ALLOWED` (required). Unlisted mail is never fetched past the envelope and stays unread. |
| `schedule` | `timer` | the job creator | the creating channel | Always |
| `mcp_<server>` | `notification` | none | `_REPLY_TO` | Server must be `_TRUSTED` |

- **Discord provisioning gate** (PWS-120). The gateway is held open only while someone wants it: `Config.Wanted` (`Admin.DiscordWanted`: an active user with `discord` on and a linked account or unexpired link code) is checked at start and every `DISCORD_POLL_INTERVAL` (`10s`). Wanted opens the gateway and logs `discord: connected`; not wanted closes it and logs `discord: idle (no users have Discord enabled)`, once per transition. A failed check logs a warning and keeps the current state. Neither transition returns from `Run`, so the engine never restarts the source for it; only a failed `Open` does. While idle, `Send` / `Edit` / `React` return `discord: not connected (no users have Discord enabled)`.
- **`discord_send_message` enforcement** (PWS-115 C6). After refusing the current conversation, the tool looks up `scope.Person` in the user directory: no linked user → `not permitted: link your Discord account first`; feature off → `not permitted: Discord is turned off in your settings`; `channel_id` not in the user's channels → `not permitted: that channel isn't in your Discord settings`.
- **Discord addressing** (D-032). Drops messages from bots and from itself, and answers a link code before anything else. A server message carries `Rooms` (its channel, plus the parent for a thread) for the admission channel check; a DM carries none. A message is then addressed if any rule matches, checked in this order:

  | Rule | `addressed_by` | Test |
  |---|---|---|
  | It's a DM | `dm` | `GuildID == ""` — a DM has no ambient chatter |
  | Mentions the bot's user | `mention` | `m.Mentions`, or a raw `<@id>` / `<@!id>` token |
  | Replies to one of the bot's messages | `reply` | `ReferencedMessage.Author` is the bot; also sets `InReplyTo` |
  | Names it | `name` | `\btobee\b`, case-insensitive; also catches plain-text `@TOBEE` |
  | Pings a role the bot holds | `role` | `m.MentionRoles` ∩ the bot's roles in that guild, `@everyone` excluded |
  | Is in a thread the bot is in | `thread` | the channel is a thread and `ThreadMember` finds the bot |

  The first four need no lookup. The last two use a per-guild role set and a per-channel thread record (10m TTL, dropped when the bot posts to that channel so a thread it just joined counts at once).
  - Rewrites inbound `<@id>` to `@name` and `<@&id>` to `@rolename`, so a role ping doesn't reach the model as a raw snowflake.
- **Email:**
  - Takes the first `text/plain` part; HTML-only mail is skipped.
  - Cuts the body at an `On … wrote:` line or `-----Original Message-----`, and drops `>` lines.
  - Content is `Subject: <subject>\n\n<body>`.
  - Marks fetched mail `\Seen`. If that fails, dedup absorbs the repeat on the next poll.

### Parked tasks (D-018)

- `user_ask` sends the question to the turn's origin and returns `_meta["tobee/await"] = {question, keys}`. The keys are:
  - `reply:<connector>:<channel>:<questionMsgID>`
  - `actor:<connector>:<channel>:<userID>`
  - `person:<person>`, so an answer can arrive on another connector
- A destructive tool call parks the same way, with a code-written question and the exact call stored as `Pending` (D-029).
- The executor ends the step and the turn, and the runtime calls `Queue.Park`. The parked record holds the original request, the question, the keys, and the time asked. It never holds a transcript or plan.
- A later `message` event matches reply keys first, then actor keys, then the person key; the most recent question wins. Expired records (over 24h) are deleted when found.
- The resumed turn opens with `user: <request>`, `assistant: <question>`, `user: <answer>`, then plans from scratch.
- On Discord the answer must still be addressed, and replying to the question is the natural way. On email any reply from the same sender matches.

## Sessions (D-027, D-028)

- **Who:** a person, resolved from `IDENTITY_<NAME>=<connector>:<account>,…`. Linked accounts share one session and one memory tree, `users/<name>/`. Unlinked accounts keep `users/<connector>/<account>/`. At boot, linking moves an existing account folder to `users/<name>/`; if several exist, the first moves and the rest are logged for a manual merge.
- **What:** each exchange's user messages, tool calls, and tool results (results truncated at 1,000 bytes), plus the reply as delivered. Model drafts and harness directives are not kept — including the loop's own notes, which ride in their own messages precisely so they stay out of the record (D-042).
- **Injection:** the newest whole exchanges, up to a quarter of the prompt budget (10 KiB at the default `LLM_CONTEXT_TOKENS`), go between the system message and the new request (D-060).
- **Expiry:** after `SESSION_IDLE_TIMEOUT` (default 10m) without a message, checked every 30s and on the person's next message. The session is written by code as a markdown transcript to `memory://user/.tobee/conversations/YYYY/MM/DD-HHMM.md`, then dropped. A failed archive is retried.
- **Size (D-060):** a live session over the prompt budget (40 KiB at the default) moves its oldest exchanges to its transcript until it is back under the history share. The transcript path is kept on the session, so one conversation stays one file; only a transcript that would pass the 64 KiB memory file cap continues in the next free name, headed `(continued)`.
- **Locking (D-060):** each person's session has its own lock, held across history, recording and archiving. A turn that arrives mid-archive waits for it; the archive can no longer delete a newer session's file. Reflection runs on the sweep's goroutine after archiving, outside every lock.
- **Durability:** live sessions are saved to `data/sessions/<person>.json` on every exchange and reloaded at boot.
- **Grounding:** the system prompt says earlier replies are only what was said; tool results and memory are facts. The session keeps real tool results, so later turns can check.
- **Outcomes (D-033, D-036, D-060):** each exchange also carries a code-written `Outcome` — status, steps spent, the actions taken, and what failed — recorded in the archived transcript as `> outcome:` / `> did:` / `> failed:` lines and read by reflection. Later turns don't get it as a separate message: the recorded reply already ends with the action lines and failure block the person was shown, and a turn that sent nothing is recorded as `(no reply was sent)` plus the same lines. The strategy marks its closing call unrecorded (`Conversation.Unrecord`); the runtime records the delivered text.

## Tools (MCP)

### Catalog

- Tool names are `<server>_<tool>`, sanitized to `[A-Za-z0-9_-]` and capped at 64 characters. This matches the function-name pattern hosted APIs enforce. A name that collides is skipped with a warning.
- Every model call offers the whole catalog plus the loop's `reply` and `plan` (D-013).
- Each tool has a category, derived from standard MCP annotations (D-026):
  - `read`: `readOnlyHint`.
  - `write`: not read-only, and `openWorldHint: false`.
  - `external`: everything else, following MCP's defaults.

  `reply` and `plan` are `finish`. The provider's tool menu groups tools by category, with `finish` first. Categories only group tools; nothing is allowed or refused because of them. Built-in tools always send `openWorldHint` explicitly.
- `ContextBuilder` renders `<servers>`: one `## <name>` section per server, with its instructions and tool names. External servers are marked `(external)` and get no instructions.

### Built-in servers

| Server | Tools | Notes |
|---|---|---|
| `memory` | `write`, `append`, `delete`, `search`, `list`; template `memory://{scope}/{+path}`; pinned `memory://user/.tobee/lessons.md` and `memory://user/.files` | See [Memory Model](#memory-model). |
| `workspace` | `areas`, `list`, `write`, `search`; template `workspace://{area}/{+path}` | Only when areas exist. Area names, flags, and descriptions are appended to the instructions (never host paths). |
| `schedule` | `create`, `cancel`, `list`; pinned `schedule://pending` | `create` needs a connector and channel in scope. The pinned block is the user's waiting reminders (D-041). |
| `status` | `summary`, `report` | Verbatim. Reporters: `discord`, `email`, `ingest`, `mcp`, `schedules`, `tasks`. `summary` is tobee's own activity in the first person; `report` is the operator's detail (D-035). Neither is where the user's reminders or notes live. |
| `user` | `ask` | Parks the task (D-018). Needs a user in scope. |
| `resources` | `list`, `read` | The one read path for every server's resources, routed by the host (D-024). |
| `system` | none; pinned resources `system://prompt/<file>` | `server/prompts/system/*.md`, read fresh each turn (D-024). |
| `discord` | `send_message` | Only a channel in the caller's Discord channel list, with the Discord feature on and the account linked; refused otherwise. Not for replying to the current conversation. |
| `email` | `send` | Allowlisted recipients only, enforced in code. |

### Trust (D-020)

| | Trusted (built-in, or `_TRUSTED=true`) | Untrusted (external default) |
|---|---|---|
| `_meta["tobee/scope"]` sent on calls | yes | no |
| Instructions in the system prompt | yes | no (name and tools only) |
| `tobee/verbatim`, `tobee/await` honored | yes | no |
| May feed tasks via `_SUBSCRIBE` | yes | no (config rejected) |

- A stdio server's process gets only `PATH`, `HOME`, and its `_ENV_*` values.
- Tool output from any server is capped at 32 KiB. Non-text content blocks are named, not dropped.

## Turn Lifecycle (`Loop`, D-025)

### Conversation shape (one request)

```
0    system  pinned resources + <servers> + <context>
…    …       session history: earlier exchanges of this person's live conversation (D-028)
1    user    the user's message, verbatim, untagged     (resumed: request, assistant question, answer)
2    user    <phase name="turn">…</phase>
3    asst    tool call: <one tool>                      offered: reply, plan, catalog
4    tool    <result or "error: …">
             ── repeat until reply, a user_ask, or the step budget ──
N    asst    tool call: reply                           ends the turn
```

### The loop

1. Append the request messages and the one `turn` directive, which is kept separate (D-013).
2. Each iteration is one model call offering `reply`, `plan`, and the catalog:
   - **`reply`** renders `spoken`, `artifacts`, and any verbatim blocks, and ends the turn. A greeting is one call.
   - **`plan`** stores the checklist and acknowledges `ok`. It is shown only on connectors that can edit the message, and only with two or more steps; later calls edit it.
   - **A destructive tool** (MCP `destructiveHint`, true by default for non-read-only tools) doesn't run. The loop sends a code-written "Confirm: <tool> <args>" question and parks the task with the exact call. On resume, a plain yes runs that call unchanged; anything else cancels it. Either way, the model then continues (D-029).
   - **Any other tool** runs through the host and its result is appended. A verbatim result tells the model it is already shown. A `user_ask` result ends the turn so the runtime can park it (D-018).
   - **A verbatim result closes every verbatim tool** for the rest of the turn: the answer is rendered, and a second rendering is noise (D-042).
   - **A call whose arguments were already used** returns the earlier result, and a note in its own message asks for different arguments or a different tool, and is not run again. The same tool with *different* arguments always runs: widening a search that came back empty is the right next move. Only a tool refused `maxSuppressed` (2) times is closed, by leaving it out of the next call's schema, which is the last way to break a stuck loop (D-033). Any non-read call clears both records.
   - **Every non-read call is recorded as an action** with its real outcome.
3. Before each call the loop checks whether the turn has stalled: three consecutive calls that returned nothing new, a conversation past the size backstop, or less than the reply reserve left on the clock (D-039). Any of those appends the nudge and makes one last call offering only `reply`. If that fails, the verbatim blocks and the problem list are delivered on their own.
4. The runtime delivers `Turn.Reply`: non-empty clears the progress reactions; empty adds ❌. A parked turn clears its reactions.
5. The runtime records the exchange in the person's session. It records this turn's user, tool-call, and tool-result messages; the reply is stored as the delivered text. Harness directives are left out. Parked turns are recorded when their task finishes.

Replying to the origin is never a tool, and the send tools refuse the current conversation in code (D-017). An earlier design let `discord_send_message` answer the channel it was in, which duplicated the reply.

### Progress feedback

| Signal | Where | Values |
|---|---|---|
| Ping on the reply | `timer` turns on a connector with a mention syntax | The actor's connector user ID, e.g. `<@264…>` (D-036) |
| Reactions on the inbound message | Events with a `MessageID` on a connector that supports reactions (Discord) | ✅ received → 🧠 thinking → 💭 using tools. Cleared on success or park; ❌ on failure. |
| Plan message | Only when the model calls `plan` with 2+ steps, on connectors with edit support | ⏳ pending, 🔄 active, ✅ done, ⏭️ skipped |

### Budgets and limits

| Limit | Value | Source |
|---|---|---|
| Turn wall-clock budget | 2m | `AGENT_TURN_BUDGET` |
| Model calls per turn | unbounded | Ended by stalling or the clock, not a count (D-039) |
| Consecutive calls returning nothing new | 3 | `agent.maxStaleCalls`, then one reply-only call |
| Context window | 12288 tokens | `LLM_CONTEXT_TOKENS`; bytes are estimated at `llm.BytesPerToken` (4) |
| Conversation size backstop | (window − max tokens) × 4 = 40 KiB | `llm.Window.PromptBytes` |
| Session history per turn / live session | 10 KiB / 40 KiB | `llm.Window.HistoryBytes` / `PromptBytes` (D-060) |
| Reply reserve off the turn budget | 15s, capped at ¼ of the budget | `agent.replyReserve` |
| Search block span | 40 lines | `sandboxfs.maxBlockLines` |
| File size searched | 1 MiB | `sandboxfs.maxSearchFileSz` |
| LLM HTTP timeout / max tokens | 10m / 2048 | `LLM_TIMEOUT` / `LLM_MAX_TOKENS` (the turn context cancels first) |
| Temperature | 0.1 | `LLM_TEMPERATURE` (`openai.DefaultTemperature`) |
| Tool call timeout | 30s | `MCP_SERVER_<NAME>_TIMEOUT`; built-ins use the default |
| Tool result size | 32 KiB | `mcphost.maxResultBytes` |
| Task queue capacity | 256 pending | `main.go` |
| Task attempts | 2 | `taskqueue.maxAttempts` |
| Parked task TTL | 24h | `taskqueue.ParkTTL` |
| Dedup window | 1024 events | `ingest.dedupSize` |
| Discord channel/thread record | 10m | `discord.channelInfoTTL` |
| Source restart backoff | 1s → 1m | `ingest` |
| Email per poll / body | 20 messages / 16 KiB | `connectors/email` |
| Memory / workspace file size cap | 64 KiB / 256 KiB | `main.go` / `WORKSPACE_MAX_FILE_SIZE` |
| Status window | default 1h, max 30d | `server/internal/servers/status` |
| Discord message length | 2000 chars | `discord/split.go` |

## Reasoning Patterns

| Pattern | Where it appears |
|---|---|
| **ReAct / tool-calling agent loop** | One tool per model call, results appended, until `reply`. The same shape as the OpenAI Agents SDK runner or LangGraph's tool-calling agent. |
| **Answer as a tool** | `reply` is a tool the model chooses when it can answer, so a trivial message is one call and no separate synthesis pass exists. |
| **Model-maintained checklist** | `plan` is a todo list the model sets and updates, like Claude Code's todo tool, and only for multi-step work. |
| **Human-in-the-loop clarification** | `user_ask` suspends the task and resumes on the answer, like LangGraph's `interrupt`, with state limited to request + question. |
| **Constrained decoding (structured output)** | Every call sends a JSON Schema admitting exactly one call to one offered tool; the server enforces it by grammar. |
| **Corrective retry ("re-asking")** | Unreadable output is dropped, a short nudge is appended, and the call is retried once. |
| **Coarse-to-fine retrieval** | `count=true` (or `memory_list name=`) finds the documents, `context=N` or a `#L..` range reads the part that matters. Two-stage retrieval with the loop as the retriever (D-038, D-043). |
| **Progress-based termination** | A turn ends when it stops learning, not after N calls (D-039). |
| **Tool errors returned to the model** | A tool error becomes the tool result (`error: …`) and the model decides what to do next. |
| **Content/presentation separation** | `reply` provides `spoken` and `artifacts`; Go writes the code fences. |
| **Return-direct passthrough** | Output from verbatim tools is appended by code and never rewritten by the model. Same idea as LangChain's `return_direct`. |
| **Spotlighting** (delimiting) | The harness directive is wrapped in a `<phase>` tag; user text never is. |
| **Tool-driven memory recall** | Facts, preferences and transcripts are never pre-loaded; the model reads `memory://` resources (D-034). |
| **Deferred action as a full turn** | A fired reminder runs the whole loop and retrieves its own context rather than being delivered by code, so every feature gets context the same way (D-041). |
| **Reflexion** | A closed session that failed is distilled into a few verbal lessons, written to the core memory tier and pinned into later prompts. Shinn et al.'s loop, with the actor's own recorded outcomes as the evidence (D-033, D-034). |
| **Core / archival memory split** | A small always-present block plus a larger searched store, as in MemGPT/Letta core vs archival memory (D-034). |

### Retry and failure handling

| Failure | Handling | Exhausted |
|---|---|---|
| Unreadable output (`ErrInvalidDecision`) | Dropped; nudge; retry. At most 1 per turn. | Turn ends with no reply; ❌ |
| Model call error | Retry once per turn | Turn ends with no reply; ❌ |
| Tool call error, timeout, panic (recovered in built-ins) | No retry; sent to the model as `error: …` | — |
| Step budget spent | One reply-only call | Verbatim blocks and the problem list, else ❌ |
| Any of the above | Recorded on the turn as a `Problem`; unrecovered ones are rendered under the reply and all are saved to the session (D-033) | — |
| Source | Restart with backoff, forever | Logged; `ingest` Reporter shows `down` |
| Task | Redelivered after a crash, up to 2 attempts | Dropped at boot with an ERROR |
| Plan message, react, send | No retry | Logged; turn continues |

Violations (output that was not a valid tool choice, `llm.ErrInvalidDecision`) are logged at ERROR as `agent: PROTOCOL VIOLATION` (`cat=llm`) with `phase`, `err`, `raw_chars`, `raw_preview`. With constrained decoding they mean the server ignored the schema. The unreadable output is never appended to the conversation.

### Model calls (D-023)

Each call is `llm.Model.Decide(ctx, messages, tools)`. The OpenAI-compatible provider:

1. Builds a schema: `{"call": {"tool": <const name>, "arguments": <that tool's schema>}}`, with one `anyOf` branch per offered tool. `tool` precedes `arguments` so the model names its choice first. The root is an object because hosted APIs require one.
2. Sanitizes each tool schema to `type`, `properties`, `required`, `items`, `enum`, `const`, `anyOf` (from `oneOf`), bounds, and boolean `additionalProperties`. `$ref`, `pattern`, `format`, and descriptions are dropped.
3. Appends a `<tools>` menu as the last user message: each tool's name, description, and arguments in compact form. The schema constrains the output, but the model never sees it. The menu is per-request and never stored.
4. Sends `response_format: {type: "json_schema", json_schema: {schema, strict: false}}`, with no `tools` and no `tool_choice`. On Ollama this becomes the grammar-constrained `format`.
5. Parses `call` into a tool call with a fresh ID. A native `tool_calls` answer from a server is accepted as the same choice. Anything else is `ErrInvalidDecision`.

The conversation keeps standard tool-call form (an assistant message with `tool_calls`, then `tool` results), so it is valid history for every OpenAI-compatible server.

## Logging (D-022)

Every record has a `cat` attribute. Records from a turn also carry `task`, and records from a model call or tool call carry `step` (the loop iteration). The attributes ride on a logger in the context (`telemetry.With`).

| `cat` | Level | Record (`msg`) | Content |
|---|---|---|---|
| `input` | INFO | `agent: input` | Event source, kind, connector, channel, user, `content`; on a resumed task also `resumes`, `request`, `question` |
| `thinking` | INFO | `agent: reasoning` | The model's separate reasoning (`reasoning_content` / `reasoning`), when the server returns it |
| `thinking` | INFO | `agent: model text` | Any text the model wrote alongside its tool call |
| `thinking` | INFO | `agent: plan` | `goal`, `steps` (`status: title`) |
| `action` | INFO / WARN | `agent: tool call` / `tool result` | `tool`, `call_id`, `args`; `status` (`ok` / `verbatim` / `await` / `error` / `failed`), `duration_ms`, `content` |
| `output` | INFO | `agent: output` | `kind` (`reply` / `plan` / `question`), destination, `content` |
| `llm` | INFO | `agent: llm call` | `duration_ms`, `prompt_tokens`, `completion_tokens`, `finish`, `tool_calls` |
| `llm` | ERROR | `agent: llm call failed`, `agent: PROTOCOL VIOLATION` | Error, or the unreadable output's preview |
| `llm` | DEBUG | `agent: llm message` / `llm response` | Each message added since the previous call, and the raw response, unabridged |
| `system` | any | everything else | Lifecycle, connectors, ingest, MCP host |

- A turn's INFO trail runs input → thinking / action → output, so it can be read without DEBUG. DEBUG adds the exact prompt, logged incrementally rather than re-printing the transcript on every call.
- `content`-style fields are cut at `LOG_CONTENT_LIMIT` bytes (default 4000; 0 = unlimited), with a `<field>_chars` companion holding the full length. DEBUG message logs are never cut.
- Reasoning is logged but never sent back to the model.
- `LOG_FORMAT=json` makes categories filterable with `jq`; in text, `grep cat=<category>`.

### Output formatting (`renderReply`)

The model writes item 1 and item 2. Code writes item 3 and item 4, so what the reply says about the world matches what happened.

1. Trimmed `spoken` text.
2. Each non-empty artifact as ```` ```<lang>\n<body>\n``` ````.
3. Each verbatim block: single-line output is appended as plain text; multi-line output is wrapped in a bare code fence. Blocks with identical text appear once per turn.
4. One line per action taken this turn: `✅ <tool>: <first line of the result>` or `❌ <tool>: <error, or "not run: not approved">` (D-029).
5. `⚠️ I didn't finish this cleanly:` and one bullet per unrecovered problem, each a first-person sentence written where the fact was known (D-035). A repeat the loop absorbed is recovered, so a turn that answered correctly says nothing about it; a stalled or timed-out turn promotes every recorded problem, since the wasted calls are then why the answer is thin (D-037, D-039) — a tool error (reads included), a repeat that closed a tool, a spent step budget, a declined approval, a model failure. A retry that worked is recorded but not shown (D-033).
6. Connector rendering. Discord turns outbound `@displayname` into `<@id>`, then splits at ≤2000 characters. Preferred break points, in order: after a closing fence, a paragraph break, a sentence end, a newline, then a hard cut. Email sends the text as a plain-text body.

## Prompt Architecture

- **System message** (built once per request, `ContextBuilder.ComposeSystem`), in order:
  1. Pinned resources from trusted servers, highest priority first, capped at 32 KiB, read fresh each turn: `server/prompts/system/*.md` from the `system` server at priority 1 (identity, voice, behaviour, safety, tools), then from the `memory` server the current user's `lessons.md` as `<lessons>` (0.6; guidance, not fact — D-034) and their saved paths as `<memory-files>` (0.5; names only, transcripts counted — D-036), then the `schedule` server's `<reminders>` (0.4; what is waiting — D-041). A turn with no user pins none of the three.
  2. `<servers>`: each connected server's name, trusted instructions, and tool names. Built-in instructions are `server/prompts/servers/<name>.md`. The workspace server appends its area list.
  3. `<context>`: `now` (RFC3339 plus a readable date and time), `tz=<IANA zone>`, source, kind, connector, channel, thread, and user name and ID, or `user=none`. The zone is what lets "4:40pm" become an instant (D-031).
- **Turn directive** is one user-role message rendered from `server/prompts/state/turn.md`, wrapped in `<phase name="turn">`. It takes the event's `Kind`, so a `timer` turn is told the note it left itself has come due — one template, no second phase (D-025, D-035).
- **Prompts carry no call syntax, and no worked arguments.** No `tool({args})` examples anywhere: the local model copied them as text instead of making a tool call (2026-09-28). A literal argument value is copied too — an instruction reading `name="Shopping List"` produced a real search for "shopping list" mid-way through a conversation about reminders (D-044). Tool names appear bare, arguments are described in words, and `TestPromptsCarryNoCallSyntaxOrWorkedArguments` enforces it rather than leaving the rule as prose.
- **What each file owns.**
  - `server/prompts/system/` holds rules true for every turn.
  - `server/prompts/servers/` holds how to use one server.
  - `server/prompts/state/turn.md` holds how to work a turn: reply early, plan only multi-step work, ask when unclear.
  - Phase rules placed in the system prompt leak into other phases.
- **Prefix caching.**
  - Across turns, sections 1–2 are identical until a server connects, disconnects, or changes its tool list.
  - `<context>` changes every turn.
  - Within a turn, message 0 never changes and the list only grows.

## Memory Model

### Taxonomy (loosely CoALA)

| Kind | Lives at | Written by | How it reaches the model |
|---|---|---|---|
| Working | The current turn's `Conversation`; never saved | The strategy | In the prompt |
| Episodic | The person's live session, then `conversations/YYYY/…` | Code (D-028, D-033) | Injected while live; tool-read once archived |
| Semantic | `user.md`, `facts/*.md` under a scope | `memory_write` / `memory_append` | Tool-read (D-034) |
| Procedural | `preferences.md`, `feedback/*.md` under a scope | `memory_write` / `memory_append` | Tool-read (D-034) |
| Core | `lessons.md` under the user scope, capped at 1 KiB | The reflection pass (D-034) | Pinned into every system prompt |
| Scheduled | No file: the `jobs` table in `data/tobee.db`, per user | `reminders_create`, `reminders_update` | Pinned as `<reminders>`, derived per read (D-041). An existing reminder is edited by id, never re-created (D-045) |
| Structural | No file: the list of paths under the user scope | — (derived) | Pinned as `<memory-files>`, capped at 1 KiB (D-036) |

Episodic memory is the person's live session, recorded by code and archived to `conversations/` on idle (D-028); the model never writes a summary of it. The one thing the model does write about the past is a lesson from a failure, and only into the capped core tier (D-034). Parked tasks keep only a request and a question, for up to 24h (D-018).

### Layout

```
data/
├─ memory/                           # the only tree any tool can reach
│  ├─ shared/                        # scope="shared"
│  └─ users/<person>/                # scope="user": a linked person's name, or <connector>/<account>
│     ├─ .tobee/                     # code-owned: readable and searchable, never writable (D-037)
│     │  ├─ lessons.md               # core tier: pinned, capped at 1 KiB (D-034)
│     │  └─ conversations/YYYY/MM/DD-HHMM.md   # session transcripts (D-028)
│     └─ …                           # user space: the model's to write
├─ tobee.db                         # users, integrations, web sessions, jobs (ids "j-<8 hex>")
├─ legacy/<timestamp>/…              # files moved aside by a migration, never deleted (D-059)
├─ sessions/<person>.json          # live conversations (D-028)
└─ tasks/
   ├─ pending/<nanos>-<id>.json      # queued and in-flight tasks; ids are "t-<8 hex>"
   └─ parked/<id>.json               # questions waiting on an answer
```

- The prompts name only `INDEX.md` as the table of contents. File layout within a scope is left to the model.
- Paths are written exactly as given (D-030). `conversations/` holds session transcripts written by code.
- An unlinked email user gets their own tree, keyed by address: `users/email/me_example_com/`. Linking that address to a Discord account with `IDENTITY_<NAME>` gives both one tree, `users/<name>/` (D-027).

### Tools

| Tool | Args | Default scope | Notes |
|---|---|---|---|
| `resources_read` | `uri`, optionally with a `#L<from>-<to>[,…]` fragment | — | The read path; `user` resolves to the current user's tree. A fragment returns only those spans, each under a header naming it (D-038) |
| `memory_write` | `path`, `content`, `scope` | `user` | Path used as given; overwrites. Refused inside `.tobee/` (D-037), and refused when an existing file is plainly the same thing — a directory segment matching a file, or a sibling with the same name in another spelling (D-036) |
| `memory_append` | `path`, `content`, `scope` | `user` | Path used as given; creates if missing |
| `memory_delete` | `uris` | — | Destructive: runs only after the user approves (D-029). Files only, never directories, never anything in `.tobee/` (D-037). |
| `memory_grep` | `pattern`, `loose`, `regexp`, `word`, `case`, `count`, `context` (0-10), `dir`, `history`, `limit` (20), `scope` | `both` | Real `grep` run inside the scope (D-043). Name matches first, then `<uri>:<line>  <text>`; `count=true` is the coarse rung (`<uri>  N matches`) and `context=N` gutters the lines either side. Literal unless `regexp`; `loose` lets separators stand for each other. Saved conversations need `history=true` and come last (D-038, D-042) |
| `memory_list` | `dir`, `name`, `scope` | `both` | `<scope>:<path>`. `name` filters by filename with case and separators ignored, so `name="Shopping List"` finds `shopping_list.md` (D-043) |

- `scope="user"` (or `memory://user/…`) on a turn with no user attached (a resource notification) returns an error telling the model to use `shared`.
- Paths are confined to their scope root before `sandboxfs` sees them: `..` that leaves the scope is rejected (D-007). `sandboxfs` alone only confines to the whole memory tree.
- List, grep, write, and append results are `memory://` URIs, so any result can be read directly.
- `both` covers `shared` plus the current user's tree only. Other users' trees are never searched or listed.

### Safety

- **Path sandbox** (`sandboxfs.resolve`) rejects empty, absolute, volume-qualified, and `..` paths, then re-checks the result with `filepath.Rel`. All memory and workspace operations use it. It is also what keeps `data/sessions/`, `data/tasks/` and `data/scheduler/` out of reach: the memory FS is rooted at `data/memory`, so nothing above it is addressable (D-037).
- **Reserved area** (D-037). `.tobee/` in any scope is written only by code — `ArchiveTranscript` and `AppendLessons` go through the FS directly, not through a tool. The tool handlers refuse it on the scope-relative path after cleaning, so `notes/../.tobee/lessons.md` is refused too, and `memory_delete` refuses any path with a `.tobee` segment in any scope.
- **Size caps** are enforced on `Write` and on the combined size after `Append`.
- **No approval gate.** The model writes what it judges useful.
- **Tool results are data, not instructions.** This is prompt guidance only (`04-safety.md`). No code-level framing is applied to tool results.
- **Curating `INDEX.md`** is expected to be a human task. Nothing enforces this. `lessons.md` is the same: plain text, editable, and deletable if a lesson is wrong (D-034).

## Backend API (D-066)

`server/internal/api`, started from `main.go` on the agent's ctx. It is how the web app asks the agent for stateful operations; it never touches the Discord gateway, so it answers while the bot is idle.

| Route | Response |
|---|---|
| `GET /healthz` | `200 {"status":"ok"}` |
| `GET /v1/discord/install` | `200 {"application_id":"<id>","install_url":"https://discord.com/oauth2/authorize?client_id=<id>&scope=bot&permissions=274877975616"}`, or `404 {"error":"discord_not_configured"}` when `DISCORD_APPLICATION_ID` is unset or not a snowflake |
| any other path | `404 {"error":"not_found"}` |
| a known path, other method | `405 {"error":"method_not_allowed"}` with `Allow` |

- Every response is `Content-Type: application/json`. Server timeouts are read header 5s, read 10s, write 10s, idle 60s. Cancelling the agent's ctx shuts it down with a 5s deadline, then closes what is left. Boot logs `api: listening` with `addr`.
- The install permissions (`274877975616`: View Channels, Send Messages, Add Reactions, Read Message History, Send Messages in Threads) live in `api`; it is the only place the link is built.
- TODO: authenticate web→backend requests (for example a shared-secret header) before serving anything user-scoped. Until then the API serves only non-user data and is reachable only on the internal Docker network, never on a host port or through Traefik.

### Deployment and networking

The agent and the web app are separate compose projects (`tobee`, `tobee-web`) and separate Jenkins jobs. They share one Docker bridge network, **`tobee`**, created with `--internal`: it gives no egress and publishes no host ports, so the API is reachable only from containers on it.

```mermaid
flowchart LR
    internet(["Internet"])
    subgraph host["Prod host"]
        traefik["Traefik"]
        subgraph webp["compose project tobee-web"]
            web["tobee-web :8080"]
        end
        subgraph agentp["compose project tobee"]
            agent["tobee (alias tobee-api) :8081"]
            ollama["ollama (ollama backend)"]
        end
        llm["llm-server (llamacpp backend)"]
    end
    ext[["Discord · IMAP/SMTP"]]
    internet -->|tobee.whitney.rip| traefik
    traefik -->|network traefik| web
    web -->|"network tobee (internal)<br/>http://tobee-api:8081"| agent
    agent -->|network default| ollama
    agent -->|network ai| llm
    agent -->|default or ai| ext
```

- **Prod.** `tobee` is `external: true` in `server/docker-compose.ollama.yml`, `server/docker-compose.llamacpp.yml` and `web/docker-compose.yml`. Both Jenkinsfiles create it if it is missing just before `compose up` (`docker network inspect … || docker network create --driver bridge --internal tobee`). Being external, no `compose down` removes it, and a rerun reuses it.
- **Dev.** `server/docker-compose.yml` declares it as a project network with `internal: true`, and both services join it next to `default`, which keeps the host port and LM Studio reachable.
- **Membership.** `tobee` joins with the alias **`tobee-api`** and keeps its outbound network: `default` (ollama) or `ai` (llamacpp). Its LLM, Discord and IMAP/SMTP traffic goes over that network, since the `tobee` network has no egress. `tobee-web` joins next to `traefik`; `traefik.docker.network=traefik` keeps Traefik from routing over the `tobee` network.
- **Rules.** Address the API by the `tobee-api` alias, never by IP. The API port is never under `ports:` and never has Traefik labels. Neither job needs the other deployed: the web job's check of `http://tobee-api:8081/healthz` only warns.

## Other Subsystems

- **Lessons:** a drawn lesson already in the file is dropped rather than re-dated, compared on its text with the bullet and date stripped and case folded, so a recurring failure can't evict distinct lessons under the byte cap (D-047).
- **Memory search:** a name match returns the file's first `namePreviewLines` (12) lines, gutter-numbered so a line number can become a `#L..` read, then `… N more lines` when there are more. A content hit still reports `<uri>:<line>  <text>` and is not previewed (D-046).
- **Scheduled jobs:**
  - Every reminder tool needs the turn's person to be a user ID; an unlinked account is refused (D-051). Jobs are read and written only through `store.For(userID)`, and an id owned by someone else behaves like an unknown one: update refuses it, cancel is a no-op.
  - `reminders_create` requires the turn scope to have a connector and a channel. Takes `at` (RFC3339, an offset-less timestamp read in the user's zone, or `in <duration>`) or `cron` (5-field or `@every` / `@hourly` / …, no seconds). Its result names the fire time in the user's wall-clock terms (`fires 4:49pm PDT today`) followed by the exact instant in their offset, because that line is what the user reads under the reply (D-029, D-055).
  - A cron runs as `CRON_TZ=<jobs.timezone> <cron>`, where the zone is the user's at creation or at the last cron change, so "9am" stays 9am for them. Legacy imported jobs keep the instance zone they were set in.
  - `reminders_update` changes a pending job in place by id, keeping it the same reminder. Only the fields passed change; `at` and `cron` clear one another. The patch is validated on a copy before the live timer is touched, so a rejected edit leaves the existing reminder running (D-045).
  - `reminders_create` refuses a prompt that is plainly a duplicate of one of the same user's pending jobs — equal once case, punctuation and spacing are ignored, or one wholly contained in the other, above a 10-character floor — and names the clashing id (D-036, D-045).
  - A fired job emits a `timer` event with the original connector, channel and thread, the account and its name (so it pings), and `Actor.Person` set to the owning user ID. The content is `[reminder due: <name>] <prompt>`. It runs as an ordinary turn: the directive tells it to do what the note asks before answering, to search memory for the note's words when it needs the background the job record never held, and to say the reminder the way a person would rather than describe the schedule (D-035, D-041). The event ID is `<job>@<unix>`.
  - Pending jobs for the turn's user are pinned as `<reminders>`, derived from the job store on every read and capped at `pendingMax` (10). Nothing is written to memory and nothing is removed on firing (D-041).
  - One-shots are deleted after firing. At boot, one-shots whose time has passed are deleted without running (misfire policy: skip).
  - A job that comes due while the source is stopped is skipped and left in the store for the misfire policy.
  - `status_report`'s `schedules` section and summary show only the asking user's reminders; a turn with no user sees none.
  - Legacy `data/scheduler/jobs/*.json` files (connector under the JSON key `integration`) are attributed by `(connector, account)` through `user_integrations`. Boot imports them all in one transaction or none, refusing if any can't be attributed; `tobee migrate -dry-run` lists the orphans and `-orphans=skip` leaves them behind. Every file, imported or not, moves to `data/legacy/<timestamp>/scheduler/jobs/` (D-059).
- **Status:**
  - `status_report` renders `tobee status — window <since> → <now>`, then a `## <reporter>` section for each reporter with Doing / Done / Waiting lines, or `(idle)`.
  - `status_summary` joins each reporter's non-empty sentence, or returns `I've been idle — nothing to report.` Each sentence is first-person and about activity; a reporter with nothing to say returns `""` rather than describing what is connected (D-035).
  - The `ingest`, `mcp`, `email`, and `tasks` reporters show lifetime counters; `window` only narrows `discord` and `schedules`.
- **Workspace areas:**
  - Defined as `WORKSPACE_AREA_<NAME>` (root), `_DESC`, `_READONLY` (`1` / `true` / `yes` / `y` / `on`). The name is lowercased.
  - `workspace_grep` defaults to `area="all"` and takes the same options as `memory_grep`. `workspace_write` rejects read-only areas and date-stamps filenames.
  - Env entries without a root are reported as a warning at boot.

## Multi-User Platform (accepted, not built)

Decisions D-051 to D-059 move tobee from a personal bot to a multi-user live service. They are **accepted but not yet built**. Everything above this section still describes the running code, and the entries they will replace stay *in force* in [DECISIONS.md](DECISIONS.md) until each one lands. New code should move toward this section, not away from it.

### The user ID is the root key (D-051, D-052)

- A **user** is a row with an opaque, stable ID: `u-<uuid>`. That ID keys everything a person owns: settings, integrations, memory tree, sessions, reminders, tasks, parked questions, lessons, and logs.
- Connector identities (Discord snowflake, email address) are **properties of the user**, held in `user_integrations`. They are never keys. The ingest layer resolves an inbound `(connector, account)` to a user ID once, and nothing downstream sees a connector account as an identity again.
- Structured state lives in one SQLite database, `data/tobee.db`, using `modernc.org/sqlite` (pure Go, so the Alpine image needs no cgo). Memory stays plain text under `data/memory/users/<user_id>/`. Files are still the recall model (D-043); the database holds what code owns.
- **Every query is scoped by construction.** Code reaches per-user tables only through a handle obtained for one user (`store.For(userID)`), and that handle's methods add `WHERE user_id = ?` themselves. No exported function takes a table name and an optional user. Cross-user reads exist only on an operator-only handle (`store.Admin()`), which status reports and migrations use and tools never receive.

| Table | Key | Holds |
|---|---|---|
| `users` | `id` | Identity and settings (below). Split into `users` + `user_settings` on the same `id` if it grows too wide (D-056). |
| `user_integrations` | `id`; unique `(connector, account_id)` | One row per linked connector account: `user_id`, `connector`, `account_id`, `config` (JSON, per connector), `enabled`, `verified_at`. |
| `user_features` | `(user_id, feature)` | One row per user per registered feature (`users.Features`): `enabled`, `updated_at`. Seeded from the registry defaults at creation (built, PWS-116). |
| `user_discord_channels` | `id`; unique `(user_id, channel_id)` | Server channels the user lets tobee answer them in: `channel_id`, `label`. Two users may list the same channel (built, PWS-116). |
| `jobs` | `id` | Reminders (built, PWS-112): `user_id`, schedule (`cron` or `at` in unix seconds, `timezone`), `prompt`, the origin address, and the `account` to ping. Replaced `data/scheduler/jobs/*.json`. |
| `sessions` | `user_id` | The live session (D-028). Replaces `data/sessions/*.json`. |
| `tasks` | `id` | Pending, in-flight and parked tasks, with `user_id`, `state`, `attempts`, and resume keys. Replaces `data/tasks/`. |
| `schema_migrations` | `version` | Applied migrations (D-059). |

### User settings (D-055, D-056)

There are no per-user env vars. Instance env keeps only what belongs to the app: the Discord bot token and application ID, the agent-owned mailbox, LLM settings, and defaults.

| Column | Type | Default | Replaces |
|---|---|---|---|
| `id` | text | generated `u-<uuid>` | `IDENTITY_<NAME>` |
| `login` | text, unique | required at creation | — (the sign-in email, D-064) |
| `first_name`, `last_name` | text | first name required at creation | connector display name |
| `status` | text: `active` / `disabled` | `active` | `DISCORD_ALLOWED_USERS`, `EMAIL_ALLOWED` |
| `timezone` | IANA zone | instance `TZ` | `TZ` (D-031) |
| `locale` | BCP 47 tag picked from `users.Locales` (about 40 CLDR language-region tags); a stored value missing from the list stays valid until changed | `en-US` | — |
| `home_connector` | text | first integration linked | where reminders and notices go when the origin is gone |
| `quiet_hours` | text `HH:MM-HH:MM`, nullable | null | — (reminders inside it are held until it ends) |
| `session_idle_timeout` | duration | `SESSION_IDLE_TIMEOUT` | `SESSION_IDLE_TIMEOUT` |
| `reflect` | bool | `AGENT_REFLECT` | `AGENT_REFLECT` |
| `ping_on_reminder` | bool | true | D-036's fixed behaviour |
| `memory_quota_bytes` | int | 10 MiB | — (64 KiB stays the per-file cap) |
| `turns_per_hour` | int | 60 | — (rate limit, D-053) |
| `workspace_areas` | JSON list of area names | `[]` | every user seeing every area (D-011) |
| `mcp_servers` | JSON list of external server names | `[]` | every user getting every server (D-020) |
| `feature_flags` | JSON object | `{}` | legacy and unread; features live in `user_features` |
| `created_at`, `updated_at` | timestamp | now | — |

`user_integrations.config` by connector:

| Connector | Fields |
|---|---|
| `discord` | `user_id` (snowflake: what pings them, D-036), `webhooks` (`name → url`: where `discord_send_message` may post on the user's behalf), `channels` (channel IDs the user allows tobee to answer them in; empty means DMs and any addressed message) |
| `email` | `address` (the sender tobee accepts as this user), `recipients` (addresses `email_send` may write to for this user) |

### Provisioning (D-056)

`CreateUser(email, first_name, last_name)` runs in one transaction, whether from sign-up or the backend: it inserts the `users` row with defaults, one `user_features` row per registered feature with its default, and creates `data/memory/users/<id>/` with `.tobee/` and an empty `INDEX.md`. If the folder can't be created, the row is rolled back. Linking an integration is a separate call that adds a `user_integrations` row; a `(connector, account_id)` already linked to someone else is refused. People create themselves through the web app's sign-up; the backend uses the `tobee user …` subcommand. There are no roles: no user can act on another (D-063).

### What is built (PWS-109)

- `internal/store`: SQLite at `data/tobee.db` (`DB_PATH`), migrations in `schema_migrations`. Tables built so far: `users` (`id`, `login` holding the sign-in email, `first_name`, `last_name`, `status`, `timezone`, `locale`, `password_hash`, `settings_version`, timestamps; a legacy `role` column is unused, D-063, `display_name` is written but not read, D-064, and `feature_flags` is unread since migration 5), `user_integrations` (`connector`, `account_id`, `verified_at`, no `config` yet), `link_codes` (hashed one-time codes, D-065), `user_features` (per-user feature switches; `store.User.Features`), `user_discord_channels` (per-user server channels; `store.User.DiscordChannels`), `web_sessions`. Every feature or channel write bumps `settings_version`, so `users.Directory` reloads them. `Admin.DiscordWanted` reports whether any active user has `discord` on and a linked Discord account or a pending link code. The other settings columns above are added when something reads them.
- `internal/users`: `Service` holds the rules (sign-up, a user's own name, zone and locale, password, verified self-linking with a one-time code, unlink and delete; status and unverified links are backend-only), and `Directory` resolves accounts at ingest and caches settings by version (D-061). `server/internal/userimport` turns `IDENTITY_<NAME>` entries into users once, moving `users/<name>/` and the saved session to the user ID.
- `tobee user list|create|email|passwd|link|disable|enable|delete`, each naming the user by email, is the backend's way to change any user's data (D-063).
- `web/`: the `tobee-web` service (D-062): `/signup` (first and last name, email, password), `/login` (email and password), settings split into server-rendered pages joined by a sub-nav (no JS): `/settings/user` (User Settings: own name, zone and locale, password change with the current password, delete account), `/settings` (Settings: empty for now), `/settings/integrations` (Integrations: a Discord section with the install link from the backend's `GET /v1/discord/install` (or "Ask the operator to add tobee to your server" when it returns `discord_not_configured`, errors, or takes over 2s), the three setup steps, a notice when the Discord feature is off, and the user's server channels with add and remove; then linked accounts with link by code and unlink), `/settings/features` (Features: one row per `users.Features` entry with its on/off state and a toggle; unavailable ones show "Coming soon" and no button), and `/healthz`. `/` and sign-in/sign-up land on `/settings/user`; each action redirects to the page it belongs to, carrying its `?ok=` notice (`POST /settings/features/{key}` → `feature_on`/`feature_off`, `POST /settings/integrations/discord/channels` → `channel_added`, `…/channels/{cid}/delete` → `channel_removed`). Validation errors from `users.Service` re-render the page with the message and keep the input; an unknown feature key or another user's channel is a 404. The install link asks for the least the bot uses (permissions `274877975616`: View Channels, Send Messages, Add Reactions, Read Message History, Send Messages in Threads; `bot` scope only, since there are no slash commands); only the backend builds it. `web/internal/backend` is the web app's API client (`TOBEE_API_URL`, default `http://tobee-api:8081`): a 2s timeout per request, a 60s cache of successes and `ErrNotConfigured` (other errors aren't cached and log `backend: request failed`), and one shared in-flight request for concurrent page loads. Every page's single `<h1>` is its title and `<title>` is "<Page title> · tobee". No page names a user in a heading.

### Settings sync (D-061)

```
web app ──UpdateSettings(expect=v)──► users row (settings_version v+1)
                                            ▲
agent turn ──Version()── same? use cache ───┘  moved? Get() and re-cache
```

The check runs once per turn in `Runtime.admit`, before the system prompt is built: a disabled user is dropped there, and the user's zone stamps `<context>`. An unlinked account never gets here: admission drops it at ingest (D-053).

### Permission layer (D-053)

`internal/authz` is the only place that decides whether something may happen. It is called at three points, and nothing skips it:

1. **Admission** (built, PWS-118). `ingest.Engine` calls `authz.Checker.Admit` after identity resolution, dedup and the env allowlist, before enqueue. Steps, stopping at the first failure:
   1. The person must be a user ID the `users.Directory` knows, else `unknown_account`.
   2. The user must be `active`, else `disabled_user`.
   3. If the event's connector is a registered feature (`users.Features`), it must be enabled for the user, else `feature_disabled`. Scheduler events carry the connector they deliver to, so a Discord reminder is dropped while Discord is off.
   4. A Discord event with `Rooms` (a server message) must share one with the user's channels, else `channel_not_allowed`. DMs pass.

   Each drop counts against the source and logs one `authz: denied` line with `stage=admission`, `reason`, `source`, `connector`, `user`, `actor`. An event with no actor at all (an MCP resource notification) skips the check, as it skips the allowlist. Link codes are confirmed by the connector before emit, so they never reach it. Rate limits are not built, and the env allowlists remain until they're removed.
2. **Every tool call**, before it runs: `Authorize(user, tool, args)` checks the server grant (`mcp_servers`, D-020), the area grant (`workspace_areas`), resource ownership (a reminder ID, a memory URI, a parked task, a webhook name must belong to this user), and `shared/` writes (none from users; backend only, D-063). Destructive calls still go through the D-029 confirmation after this check, and only the asking user's answer resumes them.
3. **Resume.** A parked task resumes only on a message from its own user. A reply key also carries the user ID.

A denial is a **problem reason**, `permission`, recorded on the turn like any other (`AddProblem`, D-033). The tool result the model sees is `error: not permitted: <why>`, so it can pick another way. The line under the reply says so in the first person ("I'm not allowed to post to that channel for you"), and `authz: denied` is logged with `user`, `tool`, `reason`. Feature flags are read through the same layer (`authz.Enabled(user, flag)`), so there is one place to look.

### Turn record and presentation (D-057)

Every turn, whatever its connector, produces the same record. Connectors only differ in how they render it:

```
Input ─► Authorize ─► Work (loop: plan · tool calls, each authorized) ─► Outcome ─► Response
                         └── Status updates (received · thinking · step n/m · waiting on you · done/failed)
```

- `Turn` (already the strategy's output) becomes the one record: `Input` (event + user), `Plan` (the `plan` tool's checklist), `Steps` (each tool call with its authz decision, result and side effect), `Problems` (with reasons, `permission` among them), `Status`, and `Reply` or `Await`.
- This is a record, not phases: the work stays one loop (D-025). The diagram is what a reader of the record sees, not a sequence the code forces.
- A connector implements `delivery.Presenter`: `Start(turn)`, `Update(turn)` as status changes, and `Finish(turn)`. Discord uses reactions plus an edited plan message. A text or email connector that can't edit sends nothing until `Finish`, then sends one message. SMS could send one "working on it" line if the turn outlives a threshold. Each connector maps the same states, so a new output integration is one `Presenter`.

### Concurrency (D-054)

- The runtime is a worker pool (`AGENT_WORKERS`, default 4). Each worker takes a task, builds its context, runs the loop, and delivers.
- **One turn per user at a time.** Tasks are dispatched to a free worker only if no other task for the same user is in flight, so a user's session, memory and lessons are never written by two turns at once. That keeps D-003's reason, at the scope where it applies. Across users, dispatch is round-robin, so one busy user can't starve the rest.
- The LLM is the real bottleneck. `LLM_CONCURRENCY` (default 1) gates `llm.Model.Decide`. On a single-GPU host, extra workers buy fairness and overlap of tool time, not throughput.
- What users share is guarded where it is written: the database by transactions, `shared/` memory by a per-path lock in the memory server, and the job timer table by `JobManager`'s mutex.
- The turn budget becomes per worker, and the time a turn waits for the LLM semaphore doesn't count against it.

### Discord and other connectors (D-058)

The bot token, application ID and gateway connection are app-level and stay in env. Everything that says *who* or *where to post for whom* moves to `user_integrations.config`. `discord_send_message` sends only to one of the user's named webhooks or allowed channels, chosen by name, never to a raw channel ID. `email_send` sends only to the user's own `recipients`. `DISCORD_CHANNEL_ID` is gone: each user's channel list scopes guild chatter at admission (PWS-118). `DISCORD_ALLOWED_USERS` and `EMAIL_ALLOWED` go away, because a linked, active user is the allowlist.

### Rollout without inconsistent data (D-059)

- Migrations are numbered, run at boot inside one transaction each, and are recorded in `schema_migrations`. Boot refuses to serve if one fails, so there is never a half-migrated store.
- Migration 1 imports the current file state: one user per `IDENTITY_<NAME>`, plus one per unlinked `users/<connector>/<account>/` folder; `user_integrations` from those accounts; jobs, sessions, and pending/parked tasks with their `user_id` resolved; and memory folders renamed to `users/<user_id>/`. It is idempotent: it keys on `(connector, account_id)` and skips rows already present.
- **Dry run first.** `tobee migrate --dry-run` prints the plan and every record it can't attribute (a job whose user matches no account, two folders for one person). A non-empty orphan list fails the real run, unless `--orphans=skip` names what to leave behind. Files are moved, never deleted, into `data/legacy/<timestamp>/`, so a bad run can be reversed by hand.
- The reminder and resume-key bugs found in the PWS-108 review (unscoped `reminders_list`/`_update`/`_cancel`, a reply key without an actor, cross-user rows in `status_report`, reminders keyed by connector account) are fixed in the file-backed code first, as one small change. They are not held back for the database.

## Key Decisions

The list of decisions in force is [DECISIONS.md](DECISIONS.md).

## Rejected Alternatives

| Alternative | Why rejected | Ref |
|---|---|---|
| Free-form JSON embedded in text instead of tool calls | Brittle parsing and a retry-loop tax. Schema-constrained JSON is different: the server guarantees the shape. | D-012, D-023 |
| Native `tools` + `tool_choice=required` | Ollama's OpenAI endpoint ignores `tool_choice`, so nothing prevented prose or text-written calls | D-023 |
| Two calls per step (choose tool, then fill arguments) | Doubles latency; one `anyOf` schema does both | D-023 |
| Separate triage/classifier call before planning | `tool_choice=required` didn't hold on the local model; adds a round trip | D-014, D-025 |
| Fixed plan → announce → execute → synthesize phases | A trivial message became a plan, a checklist, and a synthesis; the executor even answered the origin with a send tool, duplicating the reply | D-025 |
| Pure ReAct loop with always-on synthesis | Synthesis continued the conversation instead of presenting results; no plan to announce | D-025 is ReAct without a synthesis pass: the model replies when ready. |
| Planner with `plan.revise` replanning | Removed when the plan/execute shape was restored; failures are reported instead | D-025 |
| Per-step tool scoping | The planner granted empty tool lists, so steps did nothing | D-013 |
| Text-wrap fallback / salvage parser for tool calls written as text | Masks an undiagnosed cause; reintroduces "the model chooses the format" | D-012, `3e818f9` |
| Suppressing a repeated call without closing the tool | The context after a suppressed repeat is nearly identical, so a low-temperature model repeats the same choice until the budget runs out | D-033 |
| Appending the loop's notes to the tool result | They became part of the session and then of the archived transcript, so a later search for a topic returned the harness talking to itself | D-042 |
| Searching the conversation archive by default | It is a record of what was said, not where facts live; it outnumbers real files and buried the one that held the answer | D-042 |
| Telling the model to "say what wasn't done" when out of steps | It said the opposite, confidently. What went wrong is code's to report | D-033, D-029 |
| Session ring buffer, rolling summarizer, idle rotation, janitor | Polluted transcripts, hallucinated summaries, users mixed in shared channels | D-028 (per-person, code-recorded sessions) |
| Per-channel sessions | Users in a shared channel would see each other's context; a person switching channels would lose theirs | D-027, D-028 |
| Vector database for memory | Tens to hundreds of facts per user; the problems were grounding and structure, not recall; an embedding store is opaque and a second source of truth | D-028 |
| Asking the model to confirm destructive actions | It can skip or misstate the question; the confirmation and the call are code's job | D-029 |
| Pre-loading `INDEX.md` / profile / preferences into the prompt | Unbounded prompt growth: the set grows with every fact learned, and most of it is irrelevant to any one turn | D-034 |
| Banning pinned memory outright | Left tool-access as the only tier, so anything that must always apply depended on the model choosing to look it up | D-034 |
| Lessons in `shared/`, so every person benefits | A lesson distilled from one person's session can carry their content; per-person keeps that contained | D-034 |
| A `reminders/` memory folder, written at creation and cleared on firing | A second index of what the job store already owns, with removal bookkeeping that silently breaks; and it files the knowledge away from the topic it belongs to | D-041 |
| Delivering a fired reminder from code, or making the model copy the user's words into a field | Both move the payload rather than giving the turn its context; the loop plus retrieval is the general fix, and it works for every deferred action, not just reminders | D-041 |
| Per-server read tools alongside `resources_read` | Two read paths for the same files | D-024 |
| Absolute memory URIs (`memory://users/<connector>/<id>/…`) | Exposes user IDs and invites cross-user reads; `user` resolves per turn instead | D-024 |
| Asking the model to relay status verbatim | The model reworded it and invented facts | D-014 |
| Discord embeds for structured output | The reply path is plain strings through every connector | D-014 |
| Reply to origin as a tool | Makes delivery optional; the model can forget to answer | D-017 |
| Blocking `user_ask` that waits inside the turn | People answer in minutes or hours; the turn budget is 2m and the worker is serial | D-018 |
| Persisting the full transcript for a parked task | Reintroduces session state and its pollution | D-018 |
| Dotted tool names (`memory.read`) | Invalid on OpenAI-style hosted APIs | D-015 |
| Trusting server-supplied tool annotations and instructions by default | The MCP spec says clients must not rely on annotations from untrusted servers | D-020 |
| Passing tobee's environment to stdio servers | Leaks `DISCORD_TOKEN`, mail credentials, and API keys to third-party code | D-020 |
| Per-event tool filtering by trust level | Admission control already limits who can start a task; revisit when an untrusted source is admitted | D-020 |
| Keying a person's data by connector account or by a configured name | Each subsystem picked its own key, and every mismatch became a cross-user or lost-data bug | D-051 |
| Per-user configuration in env vars | Adding a person is a redeploy; can't be self-served from a web app | D-056 |
| One global lock (serial worker) for multi-user | One user's turn blocks everyone; the consistency it bought is only needed per user | D-054 |
| Ownership checks inside each tool handler | They were missed (reminders) and can't be audited in one place | D-053 |
| `workspace.delete` / `move` / `exec` | Destructive or high-risk with no human in the loop | D-011 |
| More than one retry per phase, backoff | Only covers for a broken model | D-012 |
| A search API written in Go over `filepath.WalkDir` | Reimplemented `grep` badly: modes, context windows, block clamping and a file-size skip, all of which grep already does correctly, and each fix added surface rather than removing it | D-043 |
| Shelling out to a shell (`sh -c "grep …"`) | Quoting becomes the security boundary; an argv has no quoting to get wrong | D-043 |
| Pre-resolving every symlink under a scope before searching | A full extra walk per search to close a hole `-r` already closes for anything found while walking | D-043 |

## Open Questions

- **SQLite or a server database.** SQLite fits one process (D-052). If the settings web app runs as a separate process, move to Postgres behind the same per-user handle before that app writes.
- **Rate-limit and quota defaults** (D-053, the settings table) are guesses, chosen before any usage was measured.
- **Grammar cost of large catalogs.** An `anyOf` over many external tools may be slow to compile on Ollama. Watch `agent: llm call` latency as servers are added.
- **Small-model planning.** With `plan` optional, watch whether `qwen2.5:7b` plans genuinely multi-step work or skips it.
- **Catalog size.** 14 built-in tools with Discord only, 19 with every built-in, plus `reply` and `plan` on every call. Watch for tool-choice errors as external servers are added; per-source toolsets may be needed.
- **Streaming replies** vs. single-shot delivery.
- **`INDEX.md` curation:** keep it human-maintained or let the agent own it.
