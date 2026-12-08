# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

**docker-dynamic-limits** is a system for managing dynamic resource limits on Docker containers. It provides per-container control over:

- CPU total usage (with container freezing when limits are reached)
- External paid services spending budget (LLMs, etc.)
- Disk space usage
- RAM usage
- Network total usage (bytes)
- Disk I/O total bytes
- Disk I/O total operations

## Key Requirements

- For each container and each limit type: check current usage, set/increase/decrease limits
- **Host limits** (formerly "global limits"): shared budgets across ALL containers on the machine — the SUM of all container usage is checked against the host limit. When exceeded, enforcement is applied to ALL containers. The `isOtherPauseActive` check includes scope enforcement state. For spending limits, scope enforcement sets `scopeSpendingBlocked` on the proxy, causing tracked API calls to be rejected with HTTP 429. Internally uses `model.Scope` with `ScopeHost` (empty string) for host scope. The API still supports `/global-limits` as an alias for `/host-limits`.
- **Segments**: Named groups of containers with their own scope-level limits. A container belongs to at most one segment. Segment limits are additive on top of host limits — a container in segment "prod" is checked against both segment AND host limits. Enforcement loop checks host scope + each segment scope per tick. Segments have their own config (inheriting from host, API-only via `/segments/{id}/config`). API: `/segments` CRUD, `/segments/{id}/limits`, `/segments/{id}/usage`, `/segments/{id}/containers/{cid}/*`. CLI: `ddl segment` for CRUD/assign, `ddl limits *-segment` for limits, `ddl usage-segment` for usage, `ddl freeze-segment`/`unfreeze-segment` for bulk freeze. All `-all` commands (`limits set-all`, `usage-all`, `freeze-all`, `ls`) are scope-aware — they target whatever scope is active.
- **Scoped listeners**: Persistent API listeners locked to a scope via `POST /scoped-listeners`. A scoped listener only serves containers/limits/config for its scope. CLI: `ddl scope listen/listeners/unlisten`.
- **CLI scope**: `ddl scope set <segment>` persists to `~/.config/ddl/scope`. Also `--segment` flag and `DDL_SEGMENT` env. Resolution order: flag > env > persisted > host.
- **Scope usage accumulator**: When a container is removed, its cumulative usage (all types except `ram` and `disk`) is accumulated into `scope_usage_accum` table for both host scope AND the container's segment scope (if any). This prevents removing a container from reducing totals for irreversible resources. The accumulator is added to the live sum in both the API and enforcement (`checkScopeEnforcement`). Legacy `global_usage_accum` table is kept in sync for backward compat.
- Container cloning capability
- Containers must be able to query their own limits and usage from inside the container

## Runtime Configuration

The daemon supports runtime configuration via `ddl config get` / `ddl config set`. Config keys:

| Key | Type | Set | Notes |
|---|---|---|---|
| `anthropic-enabled` | bool | yes | Enable/disable Anthropic proxy |
| `openai-enabled` | bool | yes | Enable/disable OpenAI proxy |
| `ollama-enabled` | bool | yes | Enable/disable Ollama proxy |
| `anthropic-key` | string | yes | Masked in `config get` |
| `openai-key` | string | yes | Masked in `config get` |
| `openrouter-enabled` | bool | yes | Enable/disable OpenRouter proxy |
| `openrouter-key` | string | yes | Masked; setting it enables OpenRouter unless `openrouter-enabled` was explicitly set false |
| `ollama-url` | string | yes | Ollama server URL |
| `ollama-models` | list | yes | Comma-separated in CLI |
| `ollama-queue-size` | int | yes | Alias of `inference-queue-size` |
| `ollama-timeout` | duration | yes | e.g. `2m`, `120s` |
| `ollama-default-bid` | int | yes | Alias of `inference-default-bid` |
| `lmstudio-enabled` | bool | yes | Enable/disable LM Studio proxy |
| `lmstudio-url` | string | yes | LM Studio server URL (lazy init: no restart needed) |
| `lmstudio-models` | list | yes | Comma-separated in CLI |
| `lmstudio-queue-size` | int | yes | Alias of `inference-queue-size` |
| `lmstudio-timeout` | duration | yes | |
| `lmstudio-default-bid` | int | yes | Alias of `inference-default-bid` |
| `inference-default-bid` | int | yes | Default bid shared by Ollama and LM Studio, milli-cents/wall-sec |
| `inference-queue-size` | int | yes | Max pending requests in the queue shared by Ollama and LM Studio |
| `error-webhooks` | list | yes | Comma-separated webhook URLs |
| `keep-limits-consistent` | bool | yes | Validate per-container vs global limits |

API: `GET /config` returns all config (keys masked), `PUT /config` accepts partial JSON updates. The dashboard shows config read-only in a collapsible panel.

**Config persistence**: `PUT /config` changes are persisted to a JSON file (`config.json` in the same directory as the SQLite database). On daemon startup, persisted config is loaded and overlaid on environment variable defaults. Only explicitly set keys are persisted.

**Disabled providers**: When a provider (Anthropic, OpenAI, OpenRouter, Ollama, LM Studio) is disabled via config, requests from containers to that provider are blocked with HTTP 403 `{"error":"provider disabled in ddl proxy"}`. The check happens early in `proxyHandler` via `isDisabledProvider()` before any forwarding.

**Keep-limits-consistent**: When `keep_limits_consistent` is enabled, the API validates that per-container and global limits stay consistent. Rule: for each limit type, `sum(all per-container limits) ≤ global limit`. On per-container `increase`: if sum would exceed global → HTTP 400 with `max_increase`. On per-container `set`: if would exceed → auto-cap to max allowed, HTTP 209 with `applied: "partial"`. On global `decrease` or `set` lower: if new global < sum of per-container limits → HTTP 400 with `min_value`. Cannot be enabled when current limits are already inconsistent. All limit PUT responses include enhanced fields: `old_value`, `operation`, `applied`.

## Shared Spending Proxy

All containers use one shared HTTP proxy on port 7180 (`DDL_SHARED_PROXY_PORT`). The proxy identifies the calling container by source IP via `SpendingTracker.SetIPResolver` → `api.Server.ResolveContainerByIP` (the same IP map used by the `/usage` and `/limits` self-query endpoints). The map (`refreshIPs`, serialised by `refreshMu`) is rebuilt every 5 s, on register and removal, on Docker container die/destroy and network disconnect events (`docker.ContainerExitWatcher`, optional interface of the real client), and on an unknown IP (throttled to 1/s), so an IP reused after `docker rm` is never billed to the removed container. Unknown source IP → HTTP 407. `RegisterContainer` returns the shared address as `proxy_addr` (default `ddl-daemon:7180`, override with `DDL_SHARED_PROXY_ADDR`); every container gets the same value. `ddl daemon start` publishes `7180:7180` but does not forward the two `DDL_SHARED_PROXY_*` variables.

Containers must reach the daemon container directly on a Docker network so their own IP is seen: `ddl-daemon` resolves only on a user-defined network (connect the daemon with a restart hook, e.g. `docker network connect my-net ddl-daemon`); on the default bridge use the daemon's container IP.

Testing: `e2e/cli_proxy_test.sh` exercises the shared proxy end to end. Because identification is by source IP, it builds the ddld image, runs it and a client container on a temporary Docker network, and sends proxy requests from inside the client (`docker exec ... curl`). The mock LLM API runs on the host and ddld reaches it via `host.docker.internal` (`--add-host host.docker.internal:host-gateway`). Requests from the host itself always get 407.

Legacy fallback: if no shared address is set, `RegisterContainer` opens a per-container listener on a random port. `ddld` always sets the shared address, so the fallback only applies when the proxy package is used on its own (e.g. in tests).

## Local Inference Providers (Ollama, LM Studio)

Both local providers use the bid queue in `internal/ollama` (`ollama.Queue` on a shared `ollama.Scheduler`), parameterised by an `ollama.Provider` descriptor (`ProviderOllama`, `ProviderLMStudio`): name (`ollama`/`lmstudio`, used for logs, activity host, `enabledHosts` key and the persisted bid usage key `<name>-bid`), accepted paths, forwarded headers, status for unknown paths (Ollama 400, LM Studio 404) and event types (`ollama_*`, `lmstudio_*`). `Config.OllamaURL` is the server base URL for either provider; a zero `Config.Provider` means Ollama.

- **Paths**: Ollama `/api/chat`, `/api/generate`; LM Studio `/v1/messages` (Anthropic-compatible), `/v1/chat/completions`, `/v1/completions` (OpenAI-compatible). LM Studio has no Ollama API. LM Studio forwards `Accept`, `Anthropic-Version`, `Anthropic-Beta`; no API key injection, no token pricing.
- **Billing**: `wall_seconds × bid` for both. Token usage (Anthropic, OpenAI or Ollama response format, `parseTokenUsage`) is informational: in dequeue events (`input_tokens`, `output_tokens`) and activity.
- **Routing**: `SpendingTracker.inferenceFor(host)` checks LM Studio first, then Ollama, via `Queue.Matches` (hostname equal; ports must match when both the URL and the request have one), so both can share `host.docker.internal` on different ports. `isDisabledProvider` judges a matched inference host only by its own `enabledHosts[name]` flag.
- **Shared queue (one GPU)**: both providers' `Queue`s are front ends (paths, URL, models, HTTP client, events) on one `ollama.Scheduler`, which owns the pending entries, the active entry, the processor goroutine and sleep detection. Only one request of either provider runs at a time, ordered by bid (FIFO ties); `Scheduler.enqueue` enforces one pending/active request per container across both (409) and the size limit (503). Each `entry` points to its `Queue` (`entry.q`), which processes it and supplies its events. Status (`Scheduler.Status`, also returned by `Queue.QueueStatus`) lists all entries with `provider`. `Queue.CancelEntry` cancels only that provider's entry, `Scheduler.CancelEntry` any. `ddld` creates the scheduler (`DDL_INFERENCE_MAX_QUEUE`, else max of `DDL_OLLAMA_MAX_QUEUE`/`DDL_LMSTUDIO_MAX_QUEUE`, else 50) and passes it via `Config.Scheduler` and `api.Server.SetScheduler`; lazily created queues use `Server.scheduler()`. A nil `Config.Scheduler` gives a queue a private one (tests). API: `/inference/queue` (GET status; DELETE by IP on TCP), `/containers/{id}/inference/queue`; config `inference_queue_size` with `ollama_queue_size`/`lmstudio_queue_size` as aliases.
- **Shared bid**: both queues sit on one `ollama.BidBook` (one standing bid per container + one default bid). `Queue.SetBid` → `BidBook.Set` re-sorts pending entries in every attached queue, persists usage `inference-bid` (mirrored to legacy `ollama-bid`/`lmstudio-bid`) and emits each attached queue's bid-change event. `ddld` creates the book (`DDL_INFERENCE_DEFAULT_BID`, else max of the legacy env vars), restores it, and passes it to the queues and `api.Server.SetBidBook`; lazily created queues use `Server.bids`. API: `/inference/bid` (TCP by IP), `/containers/{id}/inference/bid`; `/ollama/bid` and `/lmstudio/bid` are the same value. Config: `inference_default_bid`, with `ollama_default_bid`/`lmstudio_default_bid` as aliases.
- **queue_timeout / disconnect**: `queue_timeout` only limits the wait for a turn (`entry.started`, set by `popNext` under `Queue.mu`); a started request runs until done or the request timeout. A client disconnect drops a pending entry (never sent, not billed) or aborts the active upstream call via its context (not billed).
- **Wiring**: `cmd/ddld/main.go` `startInferenceQueue(provider, "OLLAMA"|"LMSTUDIO", ...)` reads `DDL_<PREFIX>_URL/_MODELS/_TIMEOUT` and `DDL_ENABLE_<PREFIX>` (queue size is the scheduler's). In the API, `inferenceProviders` drives config keys (`<name>_url`, `_models`, `_queue_size`, `_timeout`, `_default_bid` (alias of the shared default), `_enabled`), lazy init on first `<name>_url` (`initInference`), routes `/{name}/queue|models|bid` (TCP: bid and `DELETE /{name}/queue` by source IP) and `/containers/{id}/{name}/bid|queue`. Freeze and container removal cancel/remove the container's entries on the scheduler (pending and active).

## OpenRouter

Third paid provider (`proxy.OpenRouterHost` = `openrouter.ai`, tracked like `api.anthropic.com`): containers send plain HTTP to `http://openrouter.ai/api/v1/messages` (or `/chat/completions`), the proxy relays to HTTPS and injects `Authorization: Bearer <key>` (OpenRouter also accepts `x-api-key`). Key: `openrouter-key` / `DDL_OPENROUTER_API_KEY`; enable: `openrouter-enabled` / `DDL_ENABLE_OPENROUTER`.

Billing does not use the price table: `trackSpendingWithActivity` charges `usage.cost` (USD credits) × 1e8 micro-cents. A response with tokens but null/missing cost is charged `openRouterFallbackPricing` ($15/$75 per Mtok). Pre-call budget and scope checks are the same as for Anthropic, so it counts toward per-container and host/segment spending limits.

**Price table** (`internal/proxy/pricing.go`, USD per million tokens, Anthropic list prices): `ModelPricing` has input/output, cache write 5m/1h and read (0 = 1.25×/2×/0.1× input), fast-mode input/output (cache scales by the same factor) and an optional `LongPrompt` tier above `LongPromptThreshold` prompt tokens (input + cache write + cache read; Haiku 5.5 at 100K). `usageInfo` (usage.go) collects input, output, cache write (split 1h via `cache_creation`), cache read, web searches, `speed` and `inference_geo` (streamed counts: max per field); `costMicroCents` adds 1.1× for `inference_geo: "us"` and $0.01 per web search. `matchModel` maps an id to the longest key followed only by a snapshot date, so unknown versions get `defaultUnknownPricing` ($10/$30).

**Streaming (all tracked APIs)**: `text/event-stream` responses are forwarded as they arrive (`copyStream`, flush per read) and billed at the end from the usage in the stream (`parseUsage`: Anthropic `message_start`/`message_delta`, OpenAI final chunk, OpenRouter cost). Before this, streamed Anthropic/OpenAI responses were buffered and not billed. The proxy also drops the client's `Accept-Encoding` on tracked calls so a gzip response cannot hide usage.

## Proxy Activity

Per-container proxy activity is recorded in an in-memory ring buffer (last 20 entries per container) in `SpendingTracker`. Activity is recorded for:
- Cloud API calls (Anthropic/OpenAI/OpenRouter) — including request/response bodies (truncated to 4KB), model, tokens, cost, duration
- Ollama and LM Studio requests — via `ActivityRecorder` callback from `ollama.Queue.processEntry()` (activity `host` is `ollama` or `lmstudio`)
- Blocked requests (403 disabled provider, 429 budget exceeded) — with error message

API: `GET /containers/{id}/activity` returns `[]ProxyActivity`. Activity is also included in `GET /containers/{id}` response. The dashboard shows a "Recent Proxy Activity" table in the container detail panel with expandable rows for request/response bodies.

## Daemon Restart Hooks

CLI users can register shell commands that run on the host after every `ddl daemon start`. Managed via `ddl hooks add/list/remove`. Stored locally in `~/.config/ddl/hooks.json`. Executed sequentially via `sh -c` after daemon readiness check in `daemonStartCmd()`. Failed hooks warn but don't abort.

## Container Freeze

User-initiated freeze/unfreeze for pausing container lifetime. "Freeze" is distinct from Docker's `pause` and enforcement's pause.

**Frozen = all 4 byte-second accumulators suspended**: `ram-usage-bsec`, `disk-usage-bsec`, `ram-request-bsec`, `disk-request-bsec`. Only user-freeze suspends these — enforcement-pause does NOT.

**Freeze vs enforcement-pause interaction:**

| Scenario | Behavior |
|---|---|
| Freeze running container | Docker pause + set frozen flag + suspend byte-sec |
| Freeze enforcement-paused container | Just set frozen flag (already Docker-paused) |
| Enforcement pauses frozen container | Just set enforced flag (already Docker-paused) |
| Enforcement releases on frozen container | Clear enforced flag, DON'T Docker-unpause |
| Unfreeze during enforcement-pause | Clear frozen flag, resume byte-sec, container stays Docker-paused |
| Unfreeze with no enforcement active | Docker unpause + clear frozen flag + resume byte-sec |

**Pause reasons are independent:** a container is Docker-paused while it is frozen OR has active pause-type enforcement (CPU/disk limit, host or segment scope CPU/disk). It is unpaused only when no reason remains: `release()` checks `isOtherPauseActive()` (which includes frozen) for both CPU and disk, and `Unfreeze()` uses the same check. Every check-then-pause/unpause sequence (Freeze, Unfreeze, CPU/disk `enforce`/`release`) holds a per-container `pauseLock`, so concurrent freeze/unfreeze/limit changes cannot leave a frozen container running or an enforced one unpaused. `release()` logs its reason (limit no longer exceeded, reconcile, scope release).

**Persistence:** the frozen flag is stored in SQLite and reloaded by `StartContainer`, so a daemon restart keeps frozen containers frozen. Re-registering an already managed container (`POST /register`) keeps its frozen flag, segment and `registered_at` (upsert, not `INSERT OR REPLACE`).

**Re-freeze:** `Freeze()` on a container already marked frozen is not a no-op: if it is running but not Docker-paused (e.g. after `docker stop` + `docker start`), it is paused again. The enforcement loop itself does not re-check frozen containers (fast path, no Docker calls).

**Per-container vs bulk:** `POST /containers/{id}/freeze` is exactly what `/freeze-all` and `/segments/{id}/freeze-all` do for each container (Docker pause + suspend byte-sec + cancel pending Ollama and LM Studio requests).

**Implementation:** `frozen` column in SQLite, `frozen` map in `enforcement.Manager`, `isOtherPauseActive()` returns true when frozen. CLI: `ddl freeze/unfreeze/freeze-all/unfreeze-all`. API: `POST /containers/{id}/freeze`, `POST /containers/{id}/unfreeze`, `POST /freeze-all`, `POST /unfreeze-all`. Events: `container_frozen`, `container_unfrozen`. Ollama: `CancelAllPending()` on freeze cancels pending+active requests but keeps bid.

## Container Kill on Byte-Second Limits

When a byte-second limit (`ram-usage-bsec`, `disk-usage-bsec`, `ram-request-bsec`, `disk-request-bsec`) is exceeded, the container is **killed** via `docker stop` (SIGTERM + 10s timeout + SIGKILL). This is more aggressive than other limit types which pause or throttle. A `container_killed` event is emitted with `limit_type`, `usage_at_kill`, and `limit_at_kill` fields, visible via `ddl events`. Logs are persisted to `/data/ddld.log` on the data volume.

## Upstream Error Webhooks

When an upstream LLM API (Anthropic, OpenAI) returns an error response (HTTP 4xx/5xx), the daemon can call configurable webhook URLs. This notifies the operator of issues like expired API keys or exhausted credit balances.

**Error detection**: In `proxyHandler()`, after receiving the upstream response, errors are parsed for known provider formats (Anthropic `{"type":"error","error":{...}}`, OpenAI `{"error":{...}}`).

**Deduplication**: Same `host:error_type` fires at most once per 5 minutes to prevent flooding. Tracked in-memory in `SpendingTracker.errorDedup`.

**Webhook payload**: POST JSON with `type`, `timestamp`, `container_id`, `container_name`, `host`, `status_code`, `error_type`, `error_message`, `request_id`. 5s timeout per call, runs in goroutine.

**Config**: `ddl config set error-webhooks "url1,url2"`. API: `PUT /config {"error_webhooks": ["url1","url2"]}`. Persisted to `config.json`.

**Event**: `proxy_upstream_error` event published via bus, visible in `ddl events`.

## System Sleep Handling

When the host Mac sleeps (lid close), Docker Desktop's Linux VM suspends. The daemon detects this via wall-clock time gaps between enforcement ticks and takes corrective action:

**Affected limits** (tick-based accumulation):
- `ram-usage-bsec`, `disk-usage-bsec`, `ram-request-bsec`, `disk-request-bsec` — byte-second accumulation is skipped during detected sleep
- Ollama and LM Studio wall-clock billing — sleep duration is subtracted from billed wall time

**Not affected** (hardware counters / token-based):
- `cpu`, `ram`, `disk`, `net`, `disk-io-bytes`, `disk-io-ops`, `spending` (OpenAI/Anthropic)

**Implementation details:**
- Sleep is detected when wall-clock gap between ticks exceeds 5× the tick interval
- `time.Now().Round(0)` is used to strip Go's monotonic clock reading (monotonic clock does not advance during VM suspend, so `time.Sub` would miss the gap)
- `ticker.Reset()` is called after sleep detection because Go tickers get stuck after VM suspend/resume
- A `system_sleep` event is emitted (deduplicated across containers) and visible via `ddl events`
