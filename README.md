[![Tests](https://github.com/keneo/docker-dynamic-limits/actions/workflows/test.yml/badge.svg)](https://github.com/keneo/docker-dynamic-limits/actions/workflows/test.yml)
[![E2E](https://github.com/keneo/docker-dynamic-limits/actions/workflows/e2e.yml/badge.svg)](https://github.com/keneo/docker-dynamic-limits/actions/workflows/e2e.yml)

# docker-dynamic-limits

Dynamic resource limit management for Docker containers. Set, monitor, and enforce cumulative limits on CPU time, RAM, disk, network, I/O, and API spending per container — with automatic enforcement and in-container self-querying.

## Features

| Limit type | Unit | Enforcement |
|---|---|---|
| **CPU** | Cumulative seconds | Container pause |
| **RAM** | Bytes | cgroup `memory.max` + Docker API |
| **Disk** | Bytes (writable layer) | Container pause |
| **Network** | Cumulative bytes | Network disconnect |
| **Disk I/O bytes** | Cumulative bytes | cgroup `io.max` throttle |
| **Disk I/O ops** | Cumulative operations | cgroup `io.max` throttle |
| **Spending** | USD milli-cents | HTTP proxy budget block |
| **RAM usage B·s** | Byte-seconds (actual RAM × time) | Container kill |
| **Disk usage B·s** | Byte-seconds (actual disk × time) | Container kill |
| **RAM request B·s** | Byte-seconds (ddl RAM limit × time) | Container kill |
| **Disk request B·s** | Byte-seconds (ddl disk limit × time) | Container kill |

- **Per-container limits** — set, increase, or decrease any limit at any time
- **Host limits** — shared budgets across all containers (sum of usage vs host limit)
- **Segments** — group containers with shared segment-level limits and config (see [SEGMENTS.md](SEGMENTS.md))
- **Automatic enforcement** — daemon polls every second and applies/releases enforcement actions at container, segment, and host levels
- **Spending tracking** — transparent HTTP proxy intercepts OpenAI, Anthropic and OpenRouter API calls and charges each request what the provider bills: OpenRouter's reported cost, or Anthropic list prices applied to every usage category (input, output, cache writes and reads, fast mode, US-only inference, web searches)
- **Container cloning** — clone a running container with all its limits copied over
- **In-container self-query** — containers can check their own limits and usage via REST API or `ddl-guest` binary
- **Web dashboard** — real-time browser UI for monitoring and managing containers and segments

## Architecture

```
                         ┌──────────────────────────────────────────┐
                         │  ddld (daemon)                           │
┌──────────┐  unix sock  │                                          │
│  ddl CLI ├─────────────┤  Full API (unix socket /run/ddl/ddl.sock)│
└──────────┘             │    register, limits, clone, delete, ...  │
                         │                                          │
┌──────────┐  TCP :7123  │  Read-only API (TCP)                     │
│containers├─────────────┤    GET /containers, /usage, /limits      │
└──────────┘  (by src IP)│    Container identified by source IP     │
                         │                                          │
┌──────────┐  TCP :7124  │  ┌──────────┐  ┌──────────────────┐     │
│ dashboard├─────────────┤  │  SQLite   │  │ Enforcement Mgr  │     │
└──────────┘             │  │  Store    │  └──┬───────────┬───┘     │
                         │  └──────────┘  ┌───┴────┐ ┌────┴──┐     │
                         │                │ Docker │ │ cgroup │     │
                         │                │ Client │ │ Reader │     │
                         │                └────────┘ └───────┘     │
┌──────────┐  TCP :7180  │  ┌──────────────────┐                    │
│containers├─────────────┤  │ Spending Proxy    │                    │
└──────────┘  (by src IP)│  │ (shared)          │                    │
                         │  └──────────────────┘                    │
                         └──────────────────────────────────────────┘
```

On macOS (Docker Desktop), the unix socket is not accessible from the host. The CLI automatically falls back to `docker exec` to reach the daemon's socket from inside the container.

## Installation

### Using `go install`

```bash
go install github.com/keneo/docker-dynamic-limits/cmd/ddl@latest
go install github.com/keneo/docker-dynamic-limits/cmd/ddld@latest
go install github.com/keneo/docker-dynamic-limits/cmd/ddl-guest@latest
```

### Using Make

```bash
git clone https://github.com/keneo/docker-dynamic-limits.git
cd docker-dynamic-limits
make install          # builds and installs to /usr/local/bin
```

To install to a different location:

```bash
make install PREFIX=~/.local/bin
```

### Build without installing

```bash
make build            # produces ./ddl, ./ddld, ./ddl-guest in the repo root
```

## Quick start

### Run the daemon (containerized)

The recommended way to run ddld is as a Docker container:

```bash
ddl daemon start          # build image (first time) and start container
ddl daemon start --build  # force rebuild of the image
ddl daemon restart        # restart with current image
ddl daemon restart --build  # rebuild while running, then swap (minimal downtime)
ddl daemon status         # check if running
ddl daemon stop           # stop and remove container
ddl logs                  # show daemon logs
ddl logs -f               # follow daemon logs
ddl logs -n 50            # show last 50 lines
```

This starts ddld in a container named `ddl-daemon` with:
- TCP API on port 7123 (read-only, for containers)
- Shared spending proxy on port 7180 (for containers, identified by source IP)
- Ports 7200–7220 reserved for scoped listeners
- Unix socket at `/run/ddl/ddl.sock` (full API, for host management)
- SQLite database on a persistent Docker volume

### Run the daemon (directly)

```bash
# Default: TCP on :7123, socket at /run/ddl/ddl.sock
sudo ddld

# Custom options
ddld -addr :8080 -db ./ddl.db -sock /tmp/ddl.sock

# No socket (full API on TCP, useful for development)
ddld -addr :8080 -db ./ddl.db -sock ""
```

The shared spending proxy listens on `:7180` by default. Two environment variables control it when running `ddld` directly:

| Variable | Description | Default |
|---|---|---|
| `DDL_SHARED_PROXY_PORT` | Port the shared proxy listens on | `7180` |
| `DDL_SHARED_PROXY_ADDR` | Address reported to containers as `proxy_addr` | `ddl-daemon:<port>` |

`ddl daemon start` does not forward these variables and always publishes port 7180.

### Register a container

```bash
ddl register <container_id>
```

### Set limits

```bash
ddl limits set <container> cpu 1h          # 1 hour of CPU time
ddl limits set <container> ram 512m        # 512 MiB RAM
ddl limits set <container> disk 10g        # 10 GiB disk
ddl limits set <container> net 1g          # 1 GiB network transfer
ddl limits set <container> disk-io-bytes 5g
ddl limits set <container> disk-io-ops 1000000
ddl limits set <container> spending 10.00  # $10.00 USD

ddl limits set <container> ram-usage-bsec 100g    # 100 GB·s of RAM usage over time
ddl limits set <container> disk-usage-bsec 500g   # 500 GB·s of disk usage over time
ddl limits set <container> ram-request-bsec 1t    # 1 TB·s of RAM reservation over time
ddl limits set <container> disk-request-bsec 1t   # 1 TB·s of disk reservation over time
```

### Adjust limits

```bash
ddl limits increase <container> cpu 30m
ddl limits decrease <container> ram 128m
```

### Host limits

Host limits apply a shared budget across **all** containers on the machine. When the sum of all container usage exceeds a host limit, enforcement is applied to every container. For spending limits, host enforcement also blocks all tracked API calls through the proxy with HTTP 429 — this is the spending kill-switch. (The old `*-global` commands still work as hidden aliases.)

**Usage accumulation**: When a container is removed, its cumulative usage (spending, cpu, net, disk-io-bytes, disk-io-ops, and all byte-second types) is preserved in the global total. Only `ram` and `disk` (current-state metrics) are subtracted when a container is removed. This prevents removing a container from reducing global totals for irreversible resources like money spent or CPU time consumed.

**Keep-limits-consistent mode**: When enabled (`ddl config set keep-limits-consistent true`), the API validates that per-container limits stay within host limits. On per-container `increase` that would exceed the host limit → HTTP 400. On per-container `set` that would exceed → auto-capped to fit, HTTP 209. On host `decrease`/`set` below sum of per-container limits → HTTP 400. Cannot be enabled when current limits are already inconsistent.

```bash
ddl limits set-host cpu 24h           # 24 hours of CPU across all containers
ddl limits set-host spending 100.00   # $100 total spending budget
ddl limits increase-global cpu 12h
ddl limits decrease-global spending 10.00
ddl limits get-host                     # show all host limits
ddl usage-host                          # aggregated usage vs host limits
```

### Monitor

```bash
ddl usage <container>    # usage vs limits with percentages
ddl usage-all            # usage for all containers at once
ddl usage-host           # host usage totals vs host limits
ddl limits get <container>
ddl limits get-host      # host limits overview
ddl ls                   # list all managed containers
```

### Clone a container

```bash
ddl clone <container> [new-name]
```

### Remove from management

```bash
ddl remove <container>
```

### JSON output

All commands support `--json` for machine-readable output:

```bash
ddl ls --json                    # array of container status objects
ddl usage <container> --json     # {usage, limits, status} with percentages
ddl usage-all --json             # full container array with usage/limits
ddl limits get <container> --json
ddl register <container> --json
ddl clone <container> --json
ddl remove <container> --json
ddl limits set <c> cpu 1h --json
```

### Real-time events

Stream live events from the daemon via WebSocket:

```bash
ddl events                                      # stream all events
ddl events --container my-container              # filter by container
ddl events --types limit_change                  # filter by event type
ddl events --types limit_change,enforcement_change
ddl events --raw                                 # NDJSON output (one JSON object per line)
ddl events --raw | jq .                          # pipe to jq for pretty-printing
```

Event types:

| Type | Description | Source |
|---|---|---|
| `usage_update` | Per-container usage snapshot | Enforcement loop (~1s per container) |
| `limit_change` | A limit was set, increased, or decreased | `PUT /containers/{id}/limits` |
| `enforcement_change` | Enforcement was applied or released | Enforcement manager |
| `container_register` | A new container was registered | `POST /register` or clone |
| `container_remove` | A container was removed | `DELETE /containers/{id}` |
| `ollama_enqueue` | Ollama inference request queued | Proxy → Ollama queue |
| `ollama_dequeue` | Ollama inference request completed | Queue processor |
| `ollama_cancel` | Ollama request cancelled/timed out | Queue timeout/cancel |
| `ollama_bid_change` | Container's inference bid changed (Ollama configured) | `PUT /ollama/bid`, `/lmstudio/bid` or `/inference/bid` |
| `lmstudio_enqueue` | LM Studio inference request queued | Proxy → LM Studio queue |
| `lmstudio_dequeue` | LM Studio inference request completed (incl. token usage) | Queue processor |
| `lmstudio_cancel` | LM Studio request cancelled/timed out | Queue timeout/cancel |
| `lmstudio_bid_change` | Container's inference bid changed (LM Studio configured) | `PUT /ollama/bid`, `/lmstudio/bid` or `/inference/bid` |
| `container_killed` | Container killed due to byte-second limit | Enforcement manager |
| `container_frozen` | Container frozen (user-initiated) | `POST /containers/{id}/freeze` |
| `container_unfrozen` | Container unfrozen | `POST /containers/{id}/unfreeze` |
| `proxy_upstream_error` | Upstream LLM API returned an error | Proxy handler |
| `global_enforcement_change` | Global enforcement applied or released | Global enforcement loop |

The WebSocket endpoint is `GET /events` with optional query parameters:
- `container_id` — comma-separated container IDs to filter
- `types` — comma-separated event types to filter

**Note:** WebSocket is not available via the docker exec transport (macOS fallback). Use `--sock` or `DDL_SOCK` to connect via unix socket, or `--api` for TCP.

## Web dashboard

A browser-based UI for real-time monitoring and management:

```bash
ddl dashboard             # start on :7124
ddl dashboard --open      # start and open browser
ddl dashboard stop        # stop the dashboard
```

The dashboard shows all containers with their limits, usage, and enforcement status. You can register, clone, remove containers and set limits directly from the UI. An offline banner appears when the daemon is unreachable.

## Container freeze

Freeze all containers to pause time-based billing while debugging or going offline. A frozen container is Docker-paused **and** its byte-second accumulators stop — the creature doesn't lose lifetime.

```bash
ddl freeze creature-ollie        # freeze one container
ddl freeze-all                   # freeze all managed containers
ddl unfreeze creature-ollie      # unfreeze one container
ddl unfreeze-all                 # unfreeze all managed containers
```

Suspended accumulators: `ram-usage-bsec`, `disk-usage-bsec`, `ram-request-bsec`, `disk-request-bsec`.

**Freeze vs enforcement-pause:** Freeze is a user action; enforcement-pause is automatic when a limit is exceeded. They interact as follows:

| Scenario | Behavior |
|---|---|
| Freeze a running container | Docker pause + set frozen flag + suspend byte-sec |
| Freeze an enforcement-paused container | Just set frozen flag (already Docker-paused) |
| Enforcement pauses a frozen container | Just set enforced flag (already Docker-paused) |
| Enforcement releases on frozen container | Clear enforced flag, container stays Docker-paused |
| Unfreeze during enforcement-pause | Clear frozen flag, resume byte-sec, container stays Docker-paused |
| Unfreeze with no enforcement active | Docker unpause + clear frozen flag + resume byte-sec |

Freeze and enforcement are independent reasons to keep a container paused: raising a CPU or disk limit never wakes a frozen container, and unfreezing never wakes a container that is still over a CPU/disk limit (its own, its segment's or the host's). The frozen state survives daemon restarts and re-registration of the container.

Freezing a container that is already frozen re-pauses it if it is running (for example after `docker stop` + `docker start`).

`POST /containers/{id}/freeze` does for one container exactly what `freeze-all` does for each container, so tools sharing one daemon can freeze only their own containers (or use `POST /segments/{id}/freeze-all`).

API endpoints: `POST /containers/{id}/freeze`, `POST /containers/{id}/unfreeze`, `POST /freeze-all`, `POST /unfreeze-all`.

## Daemon restart hooks

Register shell commands that run automatically on the host after every `ddl daemon start`:

```bash
ddl hooks add "docker network connect my-net ddl-daemon"
ddl hooks list          # show all hooks with index
ddl hooks remove 1      # remove hook by index
```

Hooks are stored in `~/.config/ddl/hooks.json` and execute sequentially via `sh -c` after the daemon is ready. A failed hook prints a warning but does not abort startup.

## Upstream error webhooks

Configure webhook URLs to receive notifications when a remote LLM provider returns an error (e.g., Anthropic "credit balance too low", OpenAI rate limit). The daemon POSTs a JSON payload to each configured URL:

```bash
ddl config set error-webhooks "https://hooks.slack.com/...,https://my-server.com/webhook"
ddl config get   # shows configured webhooks
```

**Payload:**
```json
{
  "type": "proxy_upstream_error",
  "timestamp": "2026-03-20T12:00:00Z",
  "container_id": "abc123",
  "container_name": "creature-ollie",
  "host": "api.anthropic.com",
  "status_code": 402,
  "error_type": "invalid_request_error",
  "error_message": "Your credit balance is too low...",
  "request_id": "req_011CZE8..."
}
```

**Deduplication:** The same error (same host + error type) fires at most once per 5 minutes, preventing webhook floods when every request to a provider fails with the same error.

Errors are also visible as `proxy_upstream_error` events via `ddl events` and in the dashboard activity log.

## In-container self-query

Containers are automatically identified by their source IP address. No tokens or headers needed. The IP map is rebuilt every 5 seconds, on register and removal, as soon as Docker reports a container stopped, removed or disconnected from a network, and (at most once a second) when a request comes from an unknown IP. So a container removed with `docker rm` without `ddl remove` is never billed for a new container that gets its IP.

### Using ddl-guest (recommended)

The `ddl-guest` binary is included in the daemon container image and can be copied into managed containers:

```bash
# Copy ddl-guest into a running container
docker cp ddl-daemon:/ddl-guest /tmp/ddl-guest
docker cp /tmp/ddl-guest <container>:/usr/local/bin/ddl-guest

# Inside the container
ddl-guest          # formatted table output
ddl-guest -json    # raw JSON
```

`ddl-guest` auto-discovers the daemon by trying `host.docker.internal:7123` and `172.17.0.1:7123`, or use `DDL_API_URL` to override.

### Using curl

```bash
# From inside a container (identified by source IP)
curl http://host.docker.internal:7123/usage
curl http://host.docker.internal:7123/limits
```

## REST API

The daemon exposes two interfaces:

**Full API** (unix socket — for host management):

| Method | Endpoint | Description |
|---|---|---|
| `GET` | `/containers` | List all managed containers with status |
| `POST` | `/register` | Register a container `{"container_id": "..."}` |
| `GET` | `/containers/{id}` | Get container status (limits, usage, enforcement) |
| `DELETE` | `/containers/{id}` | Stop managing a container |
| `GET` | `/containers/{id}/limits` | Get all limits |
| `PUT` | `/containers/{id}/limits` | Set/increase/decrease a limit |
| `GET` | `/containers/{id}/usage` | Get current usage |
| `GET` | `/containers/{id}/activity` | Get recent proxy activity (last 20 requests) |
| `POST` | `/containers/{id}/clone` | Clone container with limits |
| `POST` | `/containers/{id}/freeze` | Freeze container (pause + suspend byte-sec) |
| `POST` | `/containers/{id}/unfreeze` | Unfreeze container |
| `POST` | `/freeze-all` | Freeze all managed containers |
| `POST` | `/unfreeze-all` | Unfreeze all managed containers |
| `GET` | `/usage` | In-container usage self-query |
| `GET` | `/limits` | In-container limits self-query |
| `GET` | `/events` | WebSocket event stream (query: `container_id`, `types`) |
| `GET` | `/global-limits` | Get all global limits |
| `PUT` | `/global-limits` | Set/increase/decrease a global limit |
| `GET` | `/config` | Get runtime configuration (keys masked) |
| `PUT` | `/config` | Update runtime configuration (persisted to disk) |

**Enhanced limit responses**: All `PUT` limit endpoints return `old_value`, `operation`, and `applied` fields. When `keep-limits-consistent` is enabled and a `set` operation is auto-capped, the response uses HTTP 209 with `applied: "partial"`, `requested_value`, and `reason`.

**Read-only API** (TCP — for containers):

| Method | Endpoint | Description |
|---|---|---|
| `GET` | `/containers` | List all managed containers |
| `GET` | `/usage` | Self-query usage + limits (by source IP) |
| `GET` | `/limits` | Self-query limits (by source IP) |
| `GET` | `/events` | WebSocket event stream (query: `container_id`, `types`) |

## Using LLMs with spending limits

The daemon includes a shared HTTP proxy (port 7180) that tracks and enforces spending budgets on LLM API calls. All containers use the same proxy; the daemon identifies the calling container by its source IP (the same mechanism as the `/usage` and `/limits` self-query endpoints). Containers make plain HTTP requests through the proxy; the proxy upgrades them to HTTPS, injects the real API key, tracks token usage from responses, and blocks requests once the budget is exhausted.

### How it works

```
Container                    ddld Spending Proxy               LLM API
   │                              │                              │
   │  curl http://api.anthropic   │                              │
   │  .com/v1/messages            │                              │
   │  (no API key, plain HTTP)    │                              │
   │─────────────────────────────>│                              │
   │                              │  POST https://api.anthropic  │
   │                              │  .com/v1/messages            │
   │                              │  x-api-key: sk-ant-...       │
   │                              │─────────────────────────────>│
   │                              │                              │
   │                              │  200 OK {usage: ...}         │
   │                              │<─────────────────────────────│
   │                              │                              │
   │  200 OK {usage: ...}         │  (track tokens + cost)       │
   │<─────────────────────────────│                              │
```

The proxy:
1. Receives HTTP requests from the container and identifies it by source IP
2. Upgrades the connection to HTTPS for the real API
3. Strips any auth headers the container sent and injects the daemon-configured API key
4. Forwards the request and reads the response to extract token usage (also from streamed `text/event-stream` responses, which are passed through as they arrive and billed when the stream ends)
5. Calculates costs using built-in model pricing (OpenRouter: the cost it reports) and accumulates spending
6. Returns HTTP 429 `{"error":"spending budget exceeded"}` once the budget is hit

This means containers never see the real API key and cannot bypass the spending limit.

### Supported APIs

| Provider | Host | Auth header | Models with built-in pricing |
|---|---|---|---|
| Anthropic | `api.anthropic.com` | `x-api-key` | current and recent Fable, Mythos, Opus, Sonnet and Haiku models (see below) |
| OpenAI | `api.openai.com` | `Authorization: Bearer` | gpt-4, gpt-4-turbo, gpt-4o, gpt-4o-mini, gpt-3.5-turbo |
| OpenRouter | `openrouter.ai` | `Authorization: Bearer` | none needed: billed by the cost OpenRouter reports |

**Anthropic** requests are charged at Anthropic's list prices (USD per million tokens, [pricing page](https://platform.claude.com/docs/en/about-claude/pricing)) from the response's `usage` block, streamed or not:

| Usage | Charged |
|---|---|
| `input_tokens`, `output_tokens` | model's input / output price |
| `cache_creation_input_tokens` (split by `cache_creation.ephemeral_5m_input_tokens` / `ephemeral_1h_input_tokens`; no split = 5-minute) | 5-minute / 1-hour cache write price (default 1.25× / 2× input) |
| `cache_read_input_tokens` | cache read price (default 0.1× input; 0.05× Opus 5.5 / Sonnet 5.5, 0.025× Fable 5.1 / 5.2) |
| `speed: "fast"` | fast-mode prices (Opus 5.5 $8 / $40, Opus 5 $10 / $50, Fable / Mythos 5.2 $16 / $80); cache prices scale the same way |
| `inference_geo: "us"` | 1.1× on all tokens |
| `server_tool_use.web_search_requests` | $10 per 1,000 searches |

Built-in models: Fable / Mythos 5.2, 5.1, 5; Opus 5.5, 5, 4.8, 4.7, 4.6, 4.5, 4.1, 4; Sonnet 5.5, 5, 4.6, 4.5, 4; Haiku 5.5, 4.5; Claude 3 Opus / Sonnet / Haiku. Claude Haiku 5.5 costs $0.10 / $0.50 when the prompt (input + cache write + cache read tokens) is at most 100,000 tokens, and $0.50 / $2.50 (cache $0.625 / $1 / $0.05) for the whole request above that. Model ids with a snapshot date (`claude-haiku-4-5-20251001`) use the base model's price; an unknown model (including a newer version of a known one) is charged a conservative $10 / $30 per million tokens. Not charged: code execution container time (billed by Anthropic per hour beyond a free allowance) and Batch API discounts (batches do not go through the proxy). OpenAI requests use input / output prices only (cached input is not discounted). Custom prices can be loaded via `LoadPrices()` (JSON: model → `{"input", "output", "cache_write_5m", "cache_write_1h", "cache_read", "fast_input", "fast_output", "long_prompt_threshold", "long_prompt"}`).

Each charge is logged with its token breakdown and the price used, and proxy activity shows `cache_write_tokens` / `cache_read_tokens`.

**OpenRouter** is billed from the `usage.cost` field of each response (USD credits; `cost × 100000` milli-cents), so any OpenRouter model id works (e.g. `anthropic/claude-haiku-4.5`, `qwen/qwen3-32b`). Containers send plain HTTP to `http://openrouter.ai/api/v1/messages` (Anthropic Messages format) or `http://openrouter.ai/api/v1/chat/completions` (OpenAI format) through the proxy. When streaming, the cost is read from the stream (`message_delta` / the final usage chunk). If a response carries tokens but no cost (`null` or missing), it is charged a conservative estimate of $15 / $75 per million input / output tokens. A streamed request the client abandons before the final usage event is charged the estimate for the tokens seen so far.

The proxy asks upstream APIs for uncompressed responses (it drops the client's `Accept-Encoding` and lets Go negotiate and decode gzip), so compressed responses are billed too.

### Setup

Pass API keys as environment variables when starting the daemon:

```bash
# Anthropic only
DDL_ANTHROPIC_API_KEY=sk-ant-... ddl daemon start --build

# OpenAI only
DDL_OPENAI_API_KEY=sk-... ddl daemon start --build

# Both
DDL_ANTHROPIC_API_KEY=sk-ant-... DDL_OPENAI_API_KEY=sk-... ddl daemon start --build

# OpenRouter
DDL_OPENROUTER_API_KEY=sk-or-... ddl daemon start --build
```

The keys are forwarded into the daemon container automatically. Keys can also be set at runtime, without a restart: `ddl config set anthropic-key ...`, `openai-key`, `openrouter-key` (setting the OpenRouter key also enables OpenRouter unless `openrouter-enabled` was explicitly set to `false`). Runtime keys are persisted in `config.json` on the data volume.

### Using from a container

After registering a container, the API returns a `proxy_addr` field with the shared proxy address (`ddl-daemon:7180` by default). Every container gets the same address; there is no per-container port.

```bash
# Register and get proxy address
ddl register <container> --json
# Response includes: "proxy_addr": "ddl-daemon:7180"

# Set a spending budget
ddl limits set <container> spending 1.00    # $1.00

# From inside the container, use the proxy (no API key needed):
export http_proxy=http://ddl-daemon:7180
curl -X POST http://api.anthropic.com/v1/messages \
  -H "Content-Type: application/json" \
  -d '{"model":"claude-haiku-4-5-20251001","max_tokens":100,"messages":[{"role":"user","content":"Hello"}]}'
```

The container sends plain HTTP with no API key. The proxy handles HTTPS and authentication transparently.

**Reaching the proxy.** Because the proxy identifies containers by source IP, the container must connect to the daemon container directly over a Docker network, so the daemon sees the container's own IP:

- The name `ddl-daemon` resolves only on a user-defined Docker network. Connect the daemon to the containers' network, e.g. with a restart hook: `ddl hooks add "docker network connect my-net ddl-daemon"`.
- On the default bridge network, use the daemon container's IP instead: `docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' ddl-daemon`.

If the proxy cannot match the source IP to a registered container, it replies HTTP 407 (Proxy Authentication Required). A request from an unknown IP triggers a fresh scan of the registered containers first, so a container registered moments ago is found at once.

**Fallback.** If no shared proxy address is configured, `SpendingTracker` falls back to the old behavior: a separate listener on a random port per container, returned as `proxy_addr`. `ddld` always configures the shared proxy, so this applies only when the proxy package is used without it.

### Demo

A self-contained demo script shows the full flow — start daemon with API key, create a container, make API calls through the proxy, and watch spending accumulate until the budget is hit with a 429:

```bash
# First run (builds Docker image + CLI):
BUILD=1 ANTHROPIC_API_KEY=sk-ant-... bash examples/llm-budget-demo.sh

# Subsequent runs (reuses Docker image, only rebuilds CLI):
ANTHROPIC_API_KEY=sk-ant-... bash examples/llm-budget-demo.sh
```

Example output:
```
Request #1: "What is the tallest mountain on Earth? Answer in one sentence."
  => Mount Everest is the tallest mountain on Earth.
     [model=claude-haiku-4-5-20251001  tokens: 16 in / 10 out]
     Spending: $0.0001 / $0.0005  (13 / 50 milli-cents)
...
Request #4: HTTP 429 — Budget exceeded!
{"error":"spending budget exceeded"}
```

### Disabled providers

When a provider is disabled (via `ddl config set <provider>-enabled false`), requests to that provider are blocked with HTTP 403:

```json
{"error":"provider disabled in ddl proxy"}
```

### Non-API traffic

Requests to non-tracked hosts (anything other than `api.openai.com`, `api.anthropic.com` and `openrouter.ai`) pass through the proxy unmodified and are never blocked by the spending budget. Only LLM API calls count toward spending.

### Provider enable/disable

Each proxy target (OpenAI, Anthropic, OpenRouter, Ollama, LM Studio) can be enabled or disabled at startup via env vars and at runtime via the API:

**Startup env vars:**
```
DDL_ENABLE_OPENAI=true        # Default: true if DDL_OPENAI_API_KEY set
DDL_ENABLE_ANTHROPIC=true     # Default: true if DDL_ANTHROPIC_API_KEY set
DDL_ENABLE_OPENROUTER=true    # Default: true if DDL_OPENROUTER_API_KEY set
DDL_ENABLE_OLLAMA=true        # Default: true if DDL_OLLAMA_URL set
DDL_ENABLE_LMSTUDIO=true      # Default: true if DDL_LMSTUDIO_URL set
```

**Runtime API** (full API, unix socket):
```bash
# List provider states
curl --unix-socket /var/run/ddl/ddl.sock http://localhost/providers

# Toggle providers
curl --unix-socket /var/run/ddl/ddl.sock -X PUT http://localhost/providers \
  -d '{"openai": true, "anthropic": false, "ollama": true}'
```

## Ollama inference proxy

Share a single Ollama GPU server across multiple containers with fair access via a bid-based priority queue. The GPU is a serialized resource — the queue ensures one inference at a time with priority based on container bids.

### How it works

```
Container                     Shared Proxy (:7180)             Queue Processor          Ollama
    |                              |                                |                     |
    | curl -x http://ddl-daemon:7180                                |                     |
    |   http://ollama:11434/api/chat                                |                     |
    |----------------------------->|                                |                     |
    |                              |-- enqueue (bid=150) --------->|                     |
    |   (HTTP blocks, waiting)     |                                |-- wait for turn --> |
    |                              |                                |-- POST /api/chat ->|
    |                              |                                |<-- response --------|
    |                              |<-- charge wall-clock time ----|                     |
    |<--- JSON response -----------|                                |                     |
```

Containers use the same shared HTTP proxy as OpenAI/Anthropic (port 7180, container identified by source IP). The proxy identifies the provider by `Host` header — when the host matches the configured Ollama URL, requests are routed to the inference queue.

### Configuration

| Variable | Description | Default |
|---|---|---|
| `DDL_OLLAMA_URL` | Ollama server URL (e.g. `http://192.168.1.100:11434`) | — (disabled) |
| `DDL_OLLAMA_MODELS` | Comma-separated allowed model names | — (all allowed) |
| `DDL_INFERENCE_MAX_QUEUE` | Maximum pending requests in the queue shared with LM Studio | `50` |
| `DDL_OLLAMA_MAX_QUEUE` | Legacy queue size, used when `DDL_INFERENCE_MAX_QUEUE` is unset (the higher of it and `DDL_LMSTUDIO_MAX_QUEUE` wins) | — |
| `DDL_OLLAMA_TIMEOUT` | Request timeout for Ollama HTTP call | `120s` |
| `DDL_INFERENCE_DEFAULT_BID` | Default bid in milli-cents per wall-second, shared with LM Studio | `0` |
| `DDL_OLLAMA_DEFAULT_BID` | Legacy default bid, used when `DDL_INFERENCE_DEFAULT_BID` is unset (the higher of it and `DDL_LMSTUDIO_DEFAULT_BID` wins) | `0` |
| `DDL_ENABLE_OLLAMA` | Enable/disable Ollama proxy | `true` if URL set |

### Usage

```bash
# Start daemon with Ollama configured
DDL_OLLAMA_URL=http://gpu-server:11434 DDL_OLLAMA_MODELS=llama3.2:3b,qwen3:8b \
  ddl daemon start --build

# Register a container and set spending limit
ddl register <container>
ddl limits set <container> spending 10.00

# From inside the container: set a bid (via TCP API on :7123)
curl -X PUT http://host.docker.internal:7123/ollama/bid -d '{"bid":100}'

# Send an inference request through the proxy
curl -x http://ddl-daemon:7180 http://gpu-server:11434/api/chat \
  -d '{"model":"llama3.2:3b","messages":[{"role":"user","content":"Hello"}]}'

# Check queue status
curl http://host.docker.internal:7123/ollama/queue

# Check allowed models
curl http://host.docker.internal:7123/ollama/models

# Monitor events
ddl events --types ollama_enqueue,ollama_dequeue
```

### Billing

Ollama requests are billed based on **wall-clock time** (not GPU time):

```
cost = wall_seconds × bid (milli-cents per wall-second)
```

Wall-clock time includes model loading, VRAM allocation, prompt eval, and generation. Containers that trigger cold model loads pay for the loading time. Cost is charged to the container's spending budget via `AddSpending`.

### Queue semantics

- **Priority**: Higher bid is served first. Equal bids are FIFO.
- **One per container**: Each container can have at most one pending/active request at a time, across Ollama and LM Studio (HTTP 409 otherwise).
- **Shared with LM Studio**: Ollama and LM Studio requests wait in one queue and only one of them runs at a time (see [Shared inference queue and bid](#shared-inference-queue-and-bid)).
- **Queue timeout**: Requests can include `"queue_timeout": <seconds>` in the body. If the request doesn't start within that time, it returns HTTP 408. Once a request has started, `queue_timeout` no longer applies; the upstream call is limited by `DDL_OLLAMA_TIMEOUT` / `ollama-timeout` (HTTP 502 when exceeded, not billed).
- **Client disconnect**: if the client goes away (e.g. `curl --max-time`) while the request is waiting, it is removed from the queue and never sent upstream. If it is already running, the upstream call is aborted (LM Studio stops generating) and nothing is billed. Either way an `*_cancel` event with reason `cancelled` is emitted.
- **Streaming disabled**: All requests are forced to `"stream": false` for queue fairness.
- **Supported paths**: Only `POST /api/chat` and `POST /api/generate` are accepted.

### REST API additions

**Full API** (unix socket):

| Method | Endpoint | Description |
|---|---|---|
| `GET` | `/ollama/queue` | View the shared queue (active + pending entries of both providers) |
| `GET` | `/ollama/models` | List allowed models |
| `PUT` | `/containers/{id}/ollama/bid` | Set the container's shared inference bid `{"bid": 150}` |
| `GET` | `/containers/{id}/ollama/bid` | Get the container's shared inference bid |
| `DELETE` | `/containers/{id}/ollama/queue` | Cancel the container's pending Ollama request |
| `GET` | `/providers` | List provider enable states |
| `PUT` | `/providers` | Toggle providers `{"ollama": true}` |

**Read-only API** (TCP, container-facing):

| Method | Endpoint | Description |
|---|---|---|
| `GET` | `/ollama/queue` | View the shared queue |
| `GET` | `/ollama/models` | List allowed models |
| `PUT` | `/ollama/bid` | Set own shared inference bid (identified by source IP) |
| `GET` | `/ollama/bid` | Get own shared inference bid |
| `DELETE` | `/ollama/queue` | Cancel own pending Ollama request (identified by source IP) |

## LM Studio inference proxy

LM Studio (including models shared over LM Link) is a second local inference provider with wall-clock billing like Ollama. It shares Ollama's bid queue (one GPU) and has its own configuration, API and events; Ollama keeps working alongside it. LM Studio has no Ollama API, so containers use its Anthropic-compatible (`/v1/messages`) or OpenAI-compatible (`/v1/chat/completions`, `/v1/completions`) endpoints.

```bash
# From inside a container: Anthropic Messages API through the shared proxy
curl -x http://ddl-daemon:7180 http://host.docker.internal:1234/v1/messages \
  -H 'content-type: application/json' -H 'anthropic-version: 2023-06-01' \
  -d '{"model":"shell4b","max_tokens":1024,"messages":[{"role":"user","content":"Hello"}]}'
```

- **Routing**: requests whose host matches `DDL_LMSTUDIO_URL` go to the LM Studio queue. Matching includes the port when both the URL and the request have one, so Ollama and LM Studio can run on the same host (e.g. `:11434` and `:1234`).
- **Paths**: only `POST /v1/messages`, `/v1/chat/completions` and `/v1/completions`; other paths return 404, other methods 405.
- **Headers**: `Accept`, `Anthropic-Version` and `Anthropic-Beta` are forwarded; no API key is injected and credentials sent by the container are not forwarded. No token pricing: `cost = wall_seconds × bid`, as for Ollama.
- **Queue**: the queue shared with Ollama (bid priority, FIFO ties, one request per container across both providers, `queue_timeout` stripped, `stream` forced to `false`, 402 when the spending budget is used up, 400 for a model outside `DDL_LMSTUDIO_MODELS`). Freeze and container removal cancel pending requests.
- **Token usage** (Anthropic `usage.input_tokens/output_tokens`, OpenAI `usage.prompt_tokens/completion_tokens`) is reported in `lmstudio_dequeue` events and proxy activity, for information only.

| Variable | Config key | Description | Default |
|---|---|---|---|
| `DDL_LMSTUDIO_URL` | `lmstudio-url` | LM Studio server URL (e.g. `http://host.docker.internal:1234`) | — (disabled) |
| `DDL_LMSTUDIO_MODELS` | `lmstudio-models` | Comma-separated allowed model names | — (all allowed) |
| `DDL_LMSTUDIO_MAX_QUEUE` | `lmstudio-queue-size` | Alias of the shared queue size (see below) | `50` |
| `DDL_LMSTUDIO_TIMEOUT` | `lmstudio-timeout` | Request timeout for the LM Studio HTTP call | `120s` |
| `DDL_LMSTUDIO_DEFAULT_BID` | `lmstudio-default-bid` | Alias of the shared default bid (see below) | `0` |
| `DDL_ENABLE_LMSTUDIO` | `lmstudio-enabled` | Enable/disable the LM Studio proxy | `true` if URL set |

LM Studio can also be configured at runtime without a restart: `ddl config set lmstudio-url http://host.docker.internal:1234`.

API (the same shapes as the Ollama endpoints):

| Method | Endpoint | API | Description |
|---|---|---|---|
| `GET` | `/lmstudio/queue` | both | View the shared queue |
| `GET` | `/lmstudio/models` | both | List allowed models |
| `PUT`/`GET` | `/lmstudio/bid` | TCP | Set/get own shared inference bid (identified by source IP) |
| `DELETE` | `/lmstudio/queue` | TCP | Cancel own pending LM Studio request (identified by source IP) |
| `PUT`/`GET` | `/containers/{id}/lmstudio/bid` | unix socket | Set/get a container's shared inference bid |
| `DELETE` | `/containers/{id}/lmstudio/queue` | unix socket | Cancel a container's pending LM Studio request |

Events: `lmstudio_enqueue`, `lmstudio_dequeue`, `lmstudio_cancel`, `lmstudio_bid_change` (same payloads as the `ollama_*` events).

## Shared inference queue and bid

Ollama and LM Studio compute on the same GPU, so they share **one bid queue**:

- Only one request of either provider runs at a time. Pending requests are ordered by bid (FIFO for equal bids), whichever provider they are for.
- A container may have only one pending or active request across both providers; a second one gets HTTP 409.
- `GET /inference/queue`, `/ollama/queue` and `/lmstudio/queue` all return the whole queue; each entry has a `provider` field (`ollama` or `lmstudio`):

  ```json
  {"active": {"container_id": "…", "provider": "lmstudio", "model": "shell4b", "bid": 150, "enqueued_at": "…"},
   "pending": [{"container_id": "…", "provider": "ollama", "model": "qwen3:8b", "bid": 20, "enqueued_at": "…"}],
   "size": 1}
  ```
- `DELETE /inference/queue` (TCP, by source IP) and `DELETE /containers/{id}/inference/queue` (unix socket) cancel the container's pending request whichever provider it is for; the `/ollama/...` and `/lmstudio/...` forms cancel only a request made through that provider.
- Queue size: config key `inference-queue-size` (env `DDL_INFERENCE_MAX_QUEUE`, default 50). `ollama-queue-size` and `lmstudio-queue-size` are aliases. At startup without `DDL_INFERENCE_MAX_QUEUE`, the higher of `DDL_OLLAMA_MAX_QUEUE` and `DDL_LMSTUDIO_MAX_QUEUE` is used.
- Request timeouts (`ollama-timeout`, `lmstudio-timeout`), URLs, model lists and events stay per provider.

A container has **one standing bid** used for both providers, and there is one default bid for containers without a bid (default `0`, i.e. free inference).

- `/inference/bid` (TCP, by source IP) and `/containers/{id}/inference/bid` (unix socket) set and get it. `/ollama/bid`, `/lmstudio/bid` and their `/containers/{id}/...` forms read and write the same value; they return 404 while their provider is not configured, `/inference/bid` always works.
- Default bid: config key `inference-default-bid` (env `DDL_INFERENCE_DEFAULT_BID`). `ollama-default-bid` and `lmstudio-default-bid` are aliases that set the same value. At startup without `DDL_INFERENCE_DEFAULT_BID`, the higher of `DDL_OLLAMA_DEFAULT_BID` and `DDL_LMSTUDIO_DEFAULT_BID` is used.
- Setting a bid re-prioritises the container's pending request and emits `ollama_bid_change` and/or `lmstudio_bid_change` (one per configured provider).
- Persistence: the bid is stored as usage `inference-bid` (and mirrored to the legacy `ollama-bid` / `lmstudio-bid`). A container that only has legacy values gets the higher one.

**Reaching the TCP API from a container**: bid and queue endpoints identify the caller by source IP, like the shared proxy. Use the daemon's address on the container's own Docker network (e.g. `http://ddl-daemon:7123/inference/bid`). Going through a published host port (`host.docker.internal:7123`) hides the container's IP behind Docker's NAT and gets HTTP 403 `unknown container`.

## Value formats

| Type | Format examples |
|---|---|
| CPU time | `3600s`, `60m`, `1h` |
| Bytes (RAM, disk, network, I/O) | `1024`, `512k`, `256m`, `1g`, `1.5t` |
| Byte-seconds (usage/request B·s) | `100g`, `1.5t` (same byte suffixes, displayed as e.g. `1.5G·s`) |
| I/O operations | Plain integer |
| Spending | `10.00` (USD, stored as milli-cents) |

## Requirements

- macOS with Docker Desktop, or Linux with Docker Engine
- Go 1.21+ (for building from source)

## Testing

```bash
# Unit tests
go test ./...

# E2E: CLI + spending proxy (builds the ddld image and runs it with a client
# container on a temporary Docker network; works on Linux and macOS)
bash e2e/cli_proxy_test.sh

# E2E: Docker-in-Docker (full integration)
docker build -t ddl-e2e -f e2e/Dockerfile . && docker run --privileged ddl-e2e
```

## License

MIT
