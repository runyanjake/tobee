# Goals

## Core Capabilities

- **Take input from many sources.** Discord messages, email to an agent-owned inbox, its own scheduled jobs, and change notifications from trusted MCP servers all arrive as events in one durable task queue (D-016). Sources can be added or removed without touching the agent.
- **Chat through Discord.** Answers every DM, and in a guild when mentioned (user or a role it holds), replied to, named as a whole word ("tobee, …"), or in a thread it is already in (D-032). `DISCORD_CHANNEL_ID` narrows which guild channel it listens to (its threads included). It answers only accounts linked to an active user (D-053).
- **Handle email.** Polls an IMAP inbox for mail from addresses linked to an active user and replies in-thread over SMTP.
- **Act with tools in one loop.** Calls one tool at a time until it can reply. Greetings and small talk are one call. Multi-step work gets a live checklist where the channel supports edits (D-025).
- **Use any MCP server.** Built-in tools are MCP servers; external servers connect over stdio or HTTP with env config only. The model sees one catalog (D-015). External servers are untrusted by default (D-020).
- **Ask when unsure.** `user_ask` sends a clarifying question and pauses the task until the user answers (D-018).
- **Remember across messages.** Reads and writes plain-text memory files, split into a per-person tree and a shared tree (`memory_*`). It always sees which files it has already saved, and code refuses a second file for something already covered (D-036). Its own record — transcripts and lessons — is readable but not writable by any tool (D-037).
- **Carry the conversation.** Each person has one live session across connectors, injected as history until it goes idle, then archived to memory as a transcript (D-027, D-028).
- **Learn from failing.** A turn records what it tried and what went wrong, says so under the reply, and carries it into later turns; when a conversation with failures ends, it distils lessons into a capped `lessons.md` that is pinned into every later prompt (D-033, D-034).
- **Schedule its own follow-ups.** Creates one-shot (`at`) or recurring (`cron`) jobs. They survive restarts and fire back into the channel that created them (`reminders_*`), pinging the person who asked (D-036). What is waiting is always in context, and a fire runs the full loop so the turn can look up whatever the note left out (D-041).
- **Report its own state.** `status_summary` says in its own voice what it has handled, called, failed at and is waiting on; `status_report` is the operator's full detail. Both are delivered word for word (D-014, D-035).
- **Work with host files (optional).** Lists, reads, searches, and writes (unless read-only) inside operator-configured workspace areas (`workspace_*`).
- **Keep one wall clock.** `TZ` sets the zone the instance thinks in, so "remind me at 4:40pm" and every time it reports back mean the same thing (D-031).
- **Swap the model by config.** Any OpenAI-compatible backend with tool calling, local or hosted (D-021). The reasoning strategy is pluggable (D-019).

## Supported Use Cases

- Q&A and chit-chat answered on the first model call, by calling `reply` (D-025).
- Remembering user preferences, facts, and corrections, then recalling them later.
- Reminders, periodic check-ins, and deferred tasks ("check on this in an hour").
- Emailing tobee a task and getting the answer back in the same thread.
- Reacting to changes an MCP server reports (a new file, an alert) and posting the result to a channel.
- Multi-turn tasks that need one clarification before they can proceed.
- "What are you up to?" / "what's scheduled?" questions.
- Reading, searching, and drafting notes in configured host directories.

## Target Audience

- **Operator:** the repo owner, who self-hosts one instance and edits prompts, env, and `data/` directly.
- **End users:** Users with a linked Discord account who address the bot, or a linked email address. The memory layout supports many users per instance (D-007). Scale is personal: one serial worker, no multi-tenant isolation beyond per-user memory trees.
- **Direction (2026-12-20, PWS-108):** a multi-user live service. Users are created and configured (integrations, settings, feature flags) through a future web app, and every action passes a permission layer (D-051–D-059, accepted, not built).

## Operational Environment

- **Prod:** one Ubuntu host with an Nvidia GPU, deployed by Jenkins via `server/docker-compose.ollama.yml`:
  - containers: `ollama`, a one-shot `ollama-pull`, and `tobee`
  - tobee runs inside its own Alpine image (`build: .`), so the host's userland is not what the process sees — the grep that backs search is the image's, not Ubuntu's (D-043)
  - memory and jobs persist at the host path `/pwspool/software/tobee` (mounted at `/app/data`)
  - models persist in the `ollama-models` volume
  - alternatively `server/docker-compose.llamacpp.yml` runs `tobee` alone against the host's shared `llm-server` (D-049)
- **Dev:** Docker Compose (`docker-compose.yml`) or `go run ./cmd/tobee`, pointed at LM Studio on the developer's machine.
- **External dependencies:**
  - Discord gateway and REST API (the bot needs the privileged Message Content intent)
  - an OpenAI-compatible LLM that supports structured output (local Ollama in prod today)
  - GNU `grep` in the runtime image, which backs every search (D-043). The only binary tobee shells out to; boot runs a real search and refuses to start if it misbehaves
  - optional: an IMAP/SMTP mailbox; external MCP servers
- **No inbound ports.** tobee exposes no HTTP server or healthcheck. CI checks health by container status and the `tobee is running` log line.

## Non-Goals / Out of Scope

Deferred until there is a concrete need (see [DECISIONS.md](DECISIONS.md)):

- Vector or semantic search over memory. `grep` over the files plus `INDEX.md` is the recall model (D-043); patterns are literal by default, with opt-in regex and loose matching.
- Memory-consolidation passes over the fact tiers. Reflection is now in scope, but only over a closed session's recorded failures, into the capped `lessons.md` (D-034).
- Exposing tobee itself as an MCP server. tobee is an MCP host only.
- Streaming or progressive replies. Progress is shown through plan-message edits and reactions.
- A provider abstraction beyond the OpenAI-compatible API. Hosted backends work through it (D-021); native non-OpenAI APIs need a proxy.
- Discord embeds or other structured reply channels (D-014).

Explicitly rejected:

- A model-written rolling summary as conversation history; sessions record what happened instead (D-028). The one thing the model writes about the past is a capped lesson from a failure (D-034).
- A separate triage or classifier LLM call before acting (D-025).
- Fixed plan / execute / synthesize phases (D-025).
- Parsing tool calls the model wrote as text (D-012, `3e818f9`).
- `workspace.delete`, `workspace.move`, `workspace.exec`. Adding any of these needs a new decision (D-011).
- Prefix commands like `!memory.list` as a second control plane (D-004).
- Parallel (DAG) plan steps, and persisting a plan or transcript across restarts (D-003, D-018, D-025). A parked task keeps only the request and the question.

## Current Operational Priorities

0. **Multi-user platform** (D-051–D-059). Fix the cross-user reminder and resume-key bugs first, then the user store and migration, the permission layer, and the worker pool. Each is its own ticket.

From the open questions in the former decision log and the latest commits (2026-10-06):

1. **Confirm structured output in prod** (D-023). The cause of the text-written tool calls was found on 2026-09-28: Ollama's OpenAI endpoint ignores `tool_choice`. Every call now uses a JSON-schema `response_format`, which Ollama enforces by grammar. Verify on the prod Ollama and `qwen2.5:7b` that `agent: PROTOCOL VIOLATION` no longer appears and that tool choice is sensible.
2. **Watch the agent loop on the prod model** (D-025): does `qwen2.5:7b` reply directly to chit-chat, look things up before answering, and call `plan` only for real multi-step work?
3. **Validate the MCP platform in prod** (2026-09-28). Confirm `qwen2.5:7b` handles the renamed tools and `user_ask`. Test the email connector against a real mailbox. Watch tool-choice accuracy as external servers are added.

TODO: Confirm these priorities and add any roadmap items not recorded in the repo.
