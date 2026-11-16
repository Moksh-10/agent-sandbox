# Architecture

Three things are kept apart so each can fail or be replaced without the others noticing. The idea comes from Anthropic's [Scaling Managed Agents](https://www.anthropic.com/research/managed-agents).

| Piece | Process | Owns | Does not know |
|-------|---------|------|---------------|
| **Session** | `session-service` :8081 | the append-only event log and session metadata | models, tools, sandboxes |
| **Harness** (brain) | `harness` :8082 | the loop: call the model, route tool calls; also the credentialed tools | where the sandbox runs, how sandbox tools work |
| **Hands** | `dispatch` :8080 + `sandbox-worker` | tool execution in an isolated workspace | the model, the conversation, any API key |

```
 session :8081           harness :8082                          dispatch :8080
┌──────────────┐        ┌───────────────────────┐              ┌──────────────────┐
│ event log    │◄──emit─│ wake(session)         │──execute────►│ queue + registry │
│ getEvents    │─replay►│ model <-> tools       │              └────────┬─────────┘
└──────────────┘        │                       │                       │ long-poll (outbound)
                        │  gateway (has keys) ──┼──► Exa, Context7      ▼
                        └──────────┬────────────┘              sandbox-worker  (the only thing
                                   │ chat                      that runs in the sandbox box)
                            ┌──────▼──────┐
                            │ Ollama      │
                            └─────────────┘
```

## One step of the real agent loop

1. `wake(sessionId)`: the harness loads the session and **replays its event log** into model context (`harness/history.go`).
2. It decides which tools to offer (see below), shrinks old tool output if the history is near the context budget, and calls the model (`llm.Provider`, today `llm.Ollama`).
3. The reply is appended to the log (`assistant.message`) before anything else happens.
4. No tool calls: the reply is the final answer, the session completes.
5. Tool calls: each is checked (offered? valid arguments? not a repeat?), then routed by kind. Gateway tools run in the harness; sandbox tools go to dispatch. The sandbox is allocated **on the first sandbox call**, so a session that only searches the web never provisions one.
6. Results are appended (`tool.result`), fed back to the model, and the loop continues.

Because every step lands in the log first, the harness holds no state worth keeping. If it dies mid-run, `wake` on any harness rebuilds the same context; tool calls the model asked for but never got answers to are re-run first.

## Tools and where they run

`tools/spec.go` is the single description of every tool: name, kind, parameters, the text the model reads, and validation. The harness turns it into the model's tool list; the worker and the gateway implement it.

| Kind | Tools | Runs in | Why there |
|------|-------|---------|-----------|
| sandbox | `list_dir`, `read_file`, `write_file`, `edit_file`, `grep`, `shell`, `computer`, `fork_sandbox` | the worker, inside the workspace | this is where model-written commands execute |
| gateway | `web_search` (Exa), `resolve_library_id` + `query_docs` (Context7) | the harness | they need API keys, which must never be reachable from the sandbox |
| control | `await_tools`, `list_async_jobs`, `start_async_task`, `check_async_task`, `list_async_tasks`, `cancel_async_task` | the harness loop | orchestrate async work; never leave the process |

### Async tool calling

Tools marked async-capable (`shell`, `web_search`, `query_docs`) accept `async=true`. The harness returns a `status: running` acknowledgement immediately, keeps the loop moving, and either:

- injects the real result as a synthetic user message before the next model step, or
- returns it from `await_tools`.

Outstanding jobs are drained before the session completes. (In-memory jobs do not survive a harness crash; the session log still has the placeholder.)

### Async agents / background subagents

HTTP wake was already non-blocking (`202` + background goroutine). On top of that, `start_async_task(goal)` runs a nested, shorter agent loop with a private history so the orchestrator stays free. `check_async_task` / `list_async_tasks` / `cancel_async_task` manage those workers; `task.started` / `task.completed` land in the session log.

### Computer use

Aligned with how Anthropic, OpenAI/Codex, and Cursor describe the loop:

| Piece | Industry pattern | Here |
|-------|------------------|------|
| Actions | screenshot, left_click, type, key, scroll, wait, drag, zoom | same names on one `computer` tool |
| Observation | return a **screenshot image** after actions | PNG at `.agent/desktop.png` + text description (Ollama is often text-only today) |
| Coordinates | pixel space of the screenshot you returned | 1280×720, origin top-left; zoom crops still use full-display coords |
| Batching | several actions in one turn, **run in order**, halt on first failure | harness runs `computer` calls sequentially and skips the rest of the batch on error |
| Isolation | dedicated VM / container, no secrets on the desktop | sandbox worker only; keys stay on the harness |
| Cursor / OpenAI extras | browser DOM tools *or* desktop driver / `exec_js` | virtual desktop backend now; real X11/Playwright can replace `worker/computer.go` later without changing the tool contract |

Prompting tip (from Anthropic): after a short group of actions, read the screenshot description and only then continue.

### Boxd deep dives (learning stand-ins)

Mapped from [boxd's deep dive series](https://boxd.sh/blog/) onto this process split — not a real VMM/kernel:

| Post | Mechanism here |
|------|----------------|
| [A secret the machine never has](https://boxd.sh/blog/a-secret-the-machine-never-has/) | Harness optional `EGRESS_ADDR` proxy (`egress/`) + `secrets.Substitutor`. Worker shell gets `sbds_…` dummies from `.agent/dummy-secrets.env` and never the real `EXA_API_KEY`. Verdicts: deny / splice / substitute. Upstream is re-resolved; private IPs refused. HTTPS substitute needs TLS MITM in production; this proxy splices CONNECT or returns 501 for substitute hosts. |
| [fork(), but for somebody else's process](https://boxd.sh/blog/fork-for-somebody-elses-process/) | `fork_sandbox` CoW-copies the workspace (`sandbox.CloneTree`: clonefile on macOS, reflink on Linux when the FS allows, else byte copy). Child worker id starts its own poll loop. |
| [Every clone wakes up confused](https://boxd.sh/blog/every-clone-wakes-up-confused/) | Before the child accepts work: `sandbox.NewMailbox` + `Repair` — magic check, **reseed entropy first**, then new hostname/id. Events/lineage land on dispatch (`POST /internal/sandboxes/forked`). |
| [My kernel snitches](https://boxd.sh/blog/my-kernel-snitches/) | After `shell` / fork, the worker observes LISTEN ports from outside (`/proc/net/tcp` or `lsof`) and posts 8-byte-shaped triggers as JSON signals. Dispatch `PortBook` answers `GET /internal/sandboxes/{id}/ports`. We do not trust a model claim about its port. |

A gateway tool is offered only when its key is configured; the system prompt only mentions offered tools. `AGENT_READONLY` drops every tool marked as mutating, and `AGENT_TOOLS` is an allowlist. A call to a tool that was not offered is rejected even if the model invents it.

The worker enforces its boundaries no matter what the model sends:

- paths must resolve inside `SANDBOX_WORKSPACE` (`..` and symlink escapes are rejected)
- output is capped, binary output is replaced by a note; long files are paged with `start_line` / `max_lines`
- `edit_file` needs exactly one match, otherwise it changes nothing
- `shell` has a timeout and kills the whole process group; `grep` never goes through a shell
- commands run with the worker's own secrets removed from their environment (tokens, keys, service settings)

## Outbound calls (gateway and model)

Everything that calls a third party goes through the same safeguards (`gateway/upstream.go`, `retry/`):

- jittered exponential backoff; the server's `Retry-After` is honored, but not waited out past 20 seconds
- a circuit breaker per service that opens on network errors and 5xx, not on bad requests
- a cap on concurrent calls per service, a timeout per attempt, a response size limit
- redirects are never followed, so credentials cannot be sent to a host we did not choose
- failures reach the model as `CODE: message` (`AUTH`, `QUOTA`, `RATE_LIMITED`, `INDEXING`, `UNAVAILABLE`, ...) with no key, URL or query text in them; the operator detail goes to the log

## Failure handling

Failures the model can act on become tool results instead of aborting the run:

| Situation | What happens |
|-----------|--------------|
| Unknown tool, tool not offered, bad or missing argument | Error result naming the problem, the full contract and what was sent; never executed |
| Sandbox stops responding | `sandbox.lost` event, the call returns an error, the next call provisions a fresh sandbox. Dispatch refuses calls for an unregistered worker immediately instead of stalling |
| Same call three times in a row | Blocked with an explanation |
| Too many tool calls in one reply | Extra calls skipped with an explanation |
| History near the context window | Oldest tool output is replaced by a short stub (the log keeps the full text); if recent results alone are too big they are cut to head and tail. Messages are never removed, so call/result pairing stays valid |
| Step budget used up | One last model call with tools disabled, asking for a summary |
| Model unreachable / not installed | Session marked `failed` with a message saying what to run; re-waking resumes it |
| Harness shutdown | New wakes refused, running sessions get a grace period, stragglers are interrupted and stay resumable |

## Operating it

- `GET /health` on every service: open, says only that the process is up (for probes).
- `GET /ready` on the harness: checks the session service, dispatch, and the Ollama model, and lists the tools it will offer. Not ready while draining.
- `GET /metrics` (auth required): Prometheus text for request counts/latency, session outcomes, tool calls, model tokens, rate-limit and shed counters.
- Every request carries an `X-Request-ID` that is echoed in responses and error bodies, forwarded to downstream services, and logged, so one wake can be followed across all of them.
- Errors share one shape: `{"error": {"code", "message", "request_id"}}`. A 500 never exposes its cause to the caller.
- All settings are read once at startup and validated; a typo fails the process immediately.
- Logging is JSON by default (`LOG_LEVEL`, `LOG_FORMAT=text` for local reading). Request and session ids come from the context; attribute names that look like secrets are redacted.
- Inbound protection is shared: per-client rate limit, in-flight cap (load shedding), request body size limit, and HTTP server timeouts. Long-polls and `/health` are exempt from shedding/limits where that would break them.
- Session create accepts `Idempotency-Key`; event append accepts a `key` field. Both survive restart when `SESSION_DATA_DIR` is set. The harness client always sends an event key and retries transient HTTP failures.
- Waking a session that is already running returns `already_running` instead of starting a second loop. Past `AGENT_MAX_CONCURRENT_SESSIONS`, wake answers `429` with `Retry-After`.
- Langfuse Cloud (optional): when `LANGFUSE_PUBLIC_KEY` and `LANGFUSE_SECRET_KEY` are set on the harness, each wake exports an OTLP trace to `{LANGFUSE_BASE_URL}/api/public/otel` — root `agent` observation, nested `generation` (model rounds with token usage) and `tool` (sandbox/gateway). Failures never block the loop; shutdown flushes pending spans. Keys unset → no-op.

## Modes

`AGENT_MODE` (or `?mode=` on the wake request) picks the loop:

- `mock`: `harness/mock.go` replays `mock_plan.go`, 28 calls in parallel batches, using fake search tools. No model, no keys.
- `ollama`: `harness/agent.go`, the real loop above.

Both use the same session, dispatch, and worker, which is the point of the split.

## Getting a worker onto a box

The worker only makes outbound calls (`GET /internal/workers/{id}/poll`, `POST …/results`), so it works behind NAT, e.g. on Instabox. `scripts/instabox-launch.sh` builds it, copies it to the box and starts it. Nothing else runs there, and it holds no API keys.

## Reading order

`types/event.go` → `session/store.go` → `tools/spec.go` → `harness/agent.go` → `harness/async.go` → `harness/tasks.go` → `harness/history.go` → `harness/compact.go` → `llm/ollama.go` → `gateway/upstream.go` → `gateway/exa.go` → `secrets/substitute.go` → `egress/proxy.go` → `sandbox/cow.go` → `sandbox/identity.go` → `sandbox/snitch.go` → `dispatch/dispatcher.go` → `dispatch/ports.go` → `worker/poll.go` → `worker/fork.go` → `worker/tools.go` → `worker/computer.go`

## References

Full list with links lives in the [README](../README.md#references). The main ones for this doc:

- [Scaling Managed Agents](https://www.anthropic.com/research/managed-agents) — session / harness / sandbox
- [Building effective agents](https://www.anthropic.com/research/building-effective-agents) — keep the loop simple
- [Harness engineering](https://openai.com/index/harness-engineering/) — invest in the harness
- [Agents Are Going Async](https://www.langchain.com/blog/agents-are-going-async) — background subagents
- [Async tool calling](https://developers.openai.com/api/docs/guides/async-tool-calling) — OpenAI
- [Computer use](https://developers.openai.com/api/docs/guides/tools-computer-use) — OpenAI
- [Computer use tool](https://platform.claude.com/docs/en/agents-and-tools/tool-use/computer-use-tool) — Anthropic
- [Cursor agents can now control their own computers](https://cursor.com/blog/agent-computer-use) — Cursor
- [OpenTelemetry → Langfuse](https://langfuse.com/docs/opentelemetry/get-started) — tracing
- [boxd blog](https://boxd.sh/blog/) — sandbox deep dives
- [A secret the machine never has](https://boxd.sh/blog/a-secret-the-machine-never-has/) — egress substitution
- [fork(), but for somebody else's process](https://boxd.sh/blog/fork-for-somebody-elses-process/) — CoW fork
- [Every clone wakes up confused](https://boxd.sh/blog/every-clone-wakes-up-confused/) — post-fork identity
- [My kernel snitches](https://boxd.sh/blog/my-kernel-snitches/) — listen discovery
