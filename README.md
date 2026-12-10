# Minimal cloud coding agent

Run one Go service on a Linux server with Docker. It accepts a prompt over HTTP, starts a background turn, and launches a fresh container for each workspace tool call. A Docker volume preserves the workspace and a local JSON checkpoint preserves the full transcript and turn status.

The agent has directory listing, file reads and edits, search, shell, and one synchronous read-only subagent tool. Claude requests use prompt caching and retry transient failures. Long conversations are summarized for model context while the full transcript remains available through the API.

## Run

On the machine running Docker, build the sandbox image and start the service. Set `ANTHROPIC_MODEL` to a Claude model available to your account, and export `ANTHROPIC_API_KEY` and `SB_AGENT_TOKEN` in the service environment.

```sh
docker build -f deploy/cloud-sandbox.Dockerfile -t sb-agent-cloud-sandbox:local .
go run ./cmd/cloud-agent -data ./cloud-agent-data
```

The server defaults to `127.0.0.1:8090`. Use an HTTPS reverse proxy or SSH tunnel for remote access. Keep the data directory and the Docker volumes on persistent disks, and keep one server process per data directory.

Create a session with a public GitHub repository, or omit `repository` for an empty workspace.

```sh
BASE=http://127.0.0.1:8090
ID=$(curl -fsS "$BASE/v1/sessions" \
  -H "Authorization: Bearer $SB_AGENT_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"repository":"https://github.com/octocat/Hello-World","prompt":"Read the README and explain what is in this project."}' | jq -r .id)

curl -fsS "$BASE/v1/sessions/$ID" -H "Authorization: Bearer $SB_AGENT_TOKEN" | jq
```

Poll that URL for `status` and `messages`. A completed turn ends with an assistant message. The response also reports Claude cache read and write token counts.

- Send another prompt with `POST /v1/sessions/$ID/messages` and a JSON body of `{"prompt":"…"}`.
- Resume a failed or interrupted turn with `POST /v1/sessions/$ID/resume` and the same bearer token. If a tool's outcome was uncertain at the last checkpoint, the agent inspects the workspace before trying it again.
- Download project files, including Git metadata and uncommitted edits, with the same bearer token and `GET /v1/sessions/$ID/workspace`. Save the response as `workspace.tar.gz`.

The sandbox image includes Go and Git. Repository checkout uses network access to GitHub. Tool containers run offline with only their session volume mounted and receive no API keys. Bake project dependencies into a custom image using the same sandbox user and tool binary, then pass it with `-image`. The service is designed for a single trusted operator on a dedicated Docker host. Session files and Docker volumes remain on that host until the operator removes them.

## Managed-agents reference

A learning project: a coding agent where the **brain** (model + loop) and the **hands** (sandboxed tools) run as separate services, with a durable **session log** between them.

The split follows Anthropic's [Scaling Managed Agents](https://www.anthropic.com/research/managed-agents): a stateless harness that can crash and be rebuilt from the session log, and disposable sandboxes that are provisioned only when a tool is actually needed. The loop itself stays deliberately plain, in the spirit of [Building effective agents](https://www.anthropic.com/research/building-effective-agents) and OpenAI's [Harness engineering](https://openai.com/index/harness-engineering/). See [References](#references) for every post and doc this repo draws on.

Two ways to run the agent:

| Mode | What drives it | Needs |
|------|----------------|-------|
| `mock` | A scripted plan of 28 tool calls (uses fake search tools) | nothing |
| `ollama` | A real model deciding what to do, step by step, with real tools | [Ollama](https://ollama.com) + a tool-capable model |

Details: [docs/architecture.md](docs/architecture.md)

## Run

Four processes (separate terminals, or `docker compose -f deploy/docker-compose.yml up --build`):

```bash
go run ./cmd/session-service   # :8081  durable event log
go run ./cmd/dispatch          # :8080  worker registry + tool queue
go run ./cmd/harness           # :8082  the agent loop
SANDBOX_WORKSPACE=/path/to/scratch/project go run ./cmd/sandbox-worker
```

Check everything is wired up, then drive it:

```bash
curl -H "Authorization: Bearer $SB_AGENT_TOKEN" localhost:8082/ready

go run ./cmd/play                                     # mock plan
go run ./cmd/play -mode ollama "find where errors are handled and summarize it"
```

### Using Ollama

```bash
ollama serve
ollama pull qwen3              # any model with tool support works
OLLAMA_MODEL=qwen3 go run ./cmd/harness
```

`/ready` tells you at once if Ollama is unreachable or the model isn't installed. `play -mode ollama` streams each step: what the model said, the tools it called, and what came back. The agent can read, edit and run commands **inside `SANDBOX_WORKSPACE` only**, so point the worker at a scratch copy of a project.

### Web search and library docs

Set the keys in the environment of the **harness** (not the worker):

```bash
EXA_API_KEY=...        # enables web_search
CONTEXT7_API_KEY=...   # enables resolve_library_id and query_docs
```

A tool is offered to the model only when its key is set, and the system prompt only mentions tools that exist. The keys never reach the sandbox, so nothing the model runs there can read them.

To check your keys against the real services:

```bash
EXA_API_KEY=... CONTEXT7_API_KEY=... go test ./gateway -run Live -v
```

### Limiting the agent

```bash
AGENT_READONLY=1                    # inspect and research only: no write_file, edit_file, shell or computer
AGENT_TOOLS=read_file,grep,list_dir # offer only these tools
```

### Async tools and background tasks

```text
web_search / query_docs / shell  +  async=true   → start and keep looping
await_tools / list_async_jobs                    → join or inspect those jobs
start_async_task(goal)                           → background subagent
check_async_task / list_async_tasks / cancel_…   → collect or stop it
```

Wake itself is already async: `POST …/wake` returns `202` and runs in the background; poll the session for events.

### Computer use

`computer` follows the Anthropic / OpenAI action set on a 1280×720 virtual desktop in the sandbox (`screenshot`, `left_click`, `type`, `key`, `scroll`, `wait`, `zoom`, …). Each action returns an updated screenshot (`.agent/desktop.png`) plus a text description. Multiple `computer` calls in one turn run **in order**. Swap `worker/computer.go` for xdotool/Playwright later; keep the same tool contract.

All settings live in `.env` (see `.env.example`) and are validated at startup.

### Langfuse (cloud)

Set both keys on the **harness** (project keys from Langfuse → Settings → API Keys):

```bash
LANGFUSE_PUBLIC_KEY=pk-lf-...
LANGFUSE_SECRET_KEY=sk-lf-...
# optional; EU default. US: https://us.cloud.langfuse.com
LANGFUSE_BASE_URL=https://cloud.langfuse.com
```

Each wake becomes one trace: an `agent` root, nested `generation` spans for model rounds, and `tool` spans for sandbox/gateway calls. Export is OTLP/HTTP (Go has no official SDK); unset keys → no-op.

### Ops knobs worth knowing

| Concern | How |
|---------|-----|
| Durable sessions | set `SESSION_DATA_DIR=/path/to/data` on the session service |
| Langfuse | `LANGFUSE_PUBLIC_KEY` + `LANGFUSE_SECRET_KEY` on harness |
| Logs | `LOG_LEVEL`, `LOG_FORMAT=text` |
| Rate limit / shed | `RATE_LIMIT_RPS`, `RATE_LIMIT_BURST`, `MAX_IN_FLIGHT`, `MAX_BODY_BYTES` |
| Concurrent wakes | `AGENT_MAX_CONCURRENT_SESSIONS` |
| Metrics | `curl -H "Authorization: Bearer $TOKEN" localhost:8082/metrics` |

### Tests

```bash
go test ./...                                   # no network, no Ollama, no keys needed
LIVE_OLLAMA=1 go test ./harness -run Live -v    # a real model on a small task
```

The loop is tested against a scripted model, and once against the real Ollama client talking to a fake HTTP server. The Exa and Context7 clients are tested against fake servers that follow their API schemas.

## Layout

```
session/    durable log + metadata (service, client, in-memory store)
harness/    the brain: mock loop, real agent loop, history replay, context budget, config
llm/        Provider interface + Ollama client
tools/      tool specs (what the model sees), validation, output truncation
gateway/    credentialed tools (Exa, Context7); runs on the harness side
worker/     the hands: runs sandbox tools inside the workspace, polls dispatch
dispatch/   worker registry, tool queue, sandbox allocation
hands/      HTTP client the harness uses to reach dispatch
retry/      jittered retries and a circuit breaker for outbound calls
langfuse/   optional Langfuse Cloud tracing via OTLP (harness)
platform/   shared HTTP plumbing: request ids, access logs, auth, error shape
factory/    toy sandbox provisioner (stand-in for Instabox/E2B/...)
types/      shared structs
cmd/        one main per service, plus play
```

## References

Posts and docs this project learns from (architecture, async agents, computer use, observability):

| Topic | Source |
|-------|--------|
| Session / harness / sandbox split | [Scaling Managed Agents](https://www.anthropic.com/research/managed-agents) — Anthropic |
| Simple agent loops vs heavy frameworks | [Building effective agents](https://www.anthropic.com/research/building-effective-agents) — Anthropic |
| Harness as the product; agents write the code | [Harness engineering](https://openai.com/index/harness-engineering/) — OpenAI |
| Async subagents / orchestrator stays responsive | [Agents Are Going Async](https://www.langchain.com/blog/agents-are-going-async) — LangChain |
| Async tool calling (`async: true`, continue without waiting) | [Async tool calling](https://developers.openai.com/api/docs/guides/async-tool-calling) — OpenAI |
| Computer use (actions, screenshots, batches) | [Computer use](https://developers.openai.com/api/docs/guides/tools-computer-use) — OpenAI |
| Computer use toolset (coords, zoom, sequential batches) | [Computer use tool](https://platform.claude.com/docs/en/agents-and-tools/tool-use/computer-use-tool) — Anthropic |
| Computer / browser prompting tips | [Best practices for computer and browser use](https://claude.com/resources/articles/best-practices-for-computer-and-browser-use-with-claude) — Anthropic |
| Agents with their own VMs + artifacts | [Cursor agents can now control their own computers](https://cursor.com/blog/agent-computer-use) — Cursor |
| In-IDE browser tools (navigate, click, screenshot) | [Browser](https://cursor.com/docs/agent/tools/browser) — Cursor |
| Self-hosted worker computer use | [Computer use and desktop sharing](https://cursor.com/docs/cloud-agent/self-hosted/computer-use) — Cursor |
| Tracing via OTLP (what `langfuse/` implements) | [OpenTelemetry for Langfuse](https://langfuse.com/docs/opentelemetry/get-started) — Langfuse |

More detail on how those map onto processes and tools: [docs/architecture.md](docs/architecture.md).

## Branches

- `main` - original monolithic control plane
- `outbound-poll-worker` - workers pull tool calls instead of being called
- `managed-agents` - session / harness / dispatch / worker split, the Ollama agent, and the gateway tools
