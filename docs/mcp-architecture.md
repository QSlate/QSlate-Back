# QSlate MCP server — architecture proposal

Status: **proposal**, nothing below is implemented. This document describes how
AI agents (Claude, ChatGPT, Cursor, Claude Code, custom agents) can write
strategies and run backtests on QSlate through the
[Model Context Protocol](https://modelcontextprotocol.io), without weakening the
existing security model, without letting agents exhaust compute capacity, and
without turning QSlate into an overfitting machine.

Goals, in priority order:

1. **Security first.** An agent never gets more authority than the user delegated,
   never sees another tenant's data, and never receives a credential it could
   replay elsewhere. Nothing an agent does can be irreversible.
2. **Hard, layered limits.** Every cost (compute, queue slots, storage, response
   size) is bounded per call, per principal, per plan and globally, with a kill
   switch. Exceeding a limit fails closed with a precise, machine-readable error.
3. **Overfitting guards enforced server-side.** Statistical discipline is a
   property of the platform, not a suggestion in a prompt: holdout data is sealed,
   trials are counted, and reports deflate metrics by the amount of search.
4. **Small context footprint.** Few tools, short descriptions, compact structured
   results, links instead of bulk data.
5. **Reuse existing boundaries.** The MCP server is an adapter over the public API.
   Lab, Strategy and Market Data stay the owners of their domains.

Non-goals for v1: live/paper trading, broker credentials, publishing to the
Marketplace, deleting anything, uploading custom datasets through MCP.

---

## 1. Overview

```mermaid
flowchart LR
    subgraph Clients
        A1[Claude.ai / ChatGPT connectors]
        A2[Claude Code / Cursor / custom agents]
    end

    A1 -- OAuth 2.1 + PKCE --> GW
    A2 -- Personal access token --> GW

    subgraph Edge
        GW[Gateway :8080<br/>scope-aware routes<br/>distributed rate limits]
    end

    GW -->|/mcp| MCP[MCP service<br/>stateless adapter]
    MCP -->|token exchange| Auth
    MCP -->|delegated agent JWT<br/>internal listener| GW

    GW --> Auth[Auth<br/>OAuth AS · agent sessions · PATs]
    GW --> Strategy
    GW --> Lab[Lab<br/>studies · holdout · robustness · cache]
    GW --> Data[Market Data]
    Lab -->|reserve / commit / refund| Usage[Usage<br/>quota ledger]
    MCP -->|read remaining budget| Usage
    Lab --> Worker[Lab worker<br/>agent lane]
    Worker --> Job[runsc job<br/>no network]
```

Key decisions:

| Decision | Choice | Why |
| --- | --- | --- |
| Transport | MCP **Streamable HTTP**, remote server only | Works with hosted connectors and local IDE agents; no binary to distribute; one place to patch |
| Placement | New independent Go module `services/mcp/` generated with `make new-service NAME=mcp` | Same conventions as every other service (own module, Dockerfile, config, `GOWORK=off`) |
| SDK | Official Go SDK `github.com/modelcontextprotocol/go-sdk` | Maintained by the protocol authors; typed tools with JSON Schema |
| Downstream calls | MCP calls the **public API through the gateway** (internal listener) with a delegated agent token | Exactly one authorization path; scopes enforced once at the gateway; services keep checking live sessions and ownership as today |
| State | MCP service is **stateless** and has **no database** | Nothing to leak, horizontally scalable; studies live in Lab, quotas in Usage, sessions in Auth |
| Server-side LLM | **None.** No MCP sampling, no model calls | Zero LLM bill for QSlate; the user's own client pays for tokens |

---

## 2. Authentication and delegation

### 2.1 Two ways to connect

| Client type | Mechanism | Token reaching the MCP service |
| --- | --- | --- |
| Hosted connectors (Claude.ai, ChatGPT) and any OAuth-capable client | OAuth 2.1 Authorization Code + PKCE S256, as required by the MCP authorization specification | JWT access token, `aud = qslate-mcp`, 15 min, refresh rotation |
| Headless / IDE / CI agents | **Personal access token** (PAT) created in Settings, prefix `qsk_mcp_` | Opaque PAT, exchanged immediately (see 2.3) |

### 2.2 Auth refactor: OAuth authorization server + agent sessions

Auth already issues Ed25519 JWTs bound to a live `sid` and already stores hashed,
scoped, expiring API keys. It needs to grow into an authorization server for
third-party clients:

- **Discovery.** `/.well-known/oauth-authorization-server` (RFC 8414) on Auth,
  `/.well-known/oauth-protected-resource` (RFC 9728) served by the MCP service
  pointing at Auth. A `401` from `/mcp` returns `WWW-Authenticate` with the
  resource-metadata URL so clients can discover everything.
- **Client registration.** Prefer **Client ID Metadata Documents** (the client ID
  is an HTTPS URL to a JSON document the client controls). Keep Dynamic Client
  Registration available but rate limited and pruned when unused for 30 days.
  Redirect URIs: exact match, HTTPS or loopback only.
- **Resource indicators (RFC 8707).** Tokens are issued for `resource =
  https://<api-host>/mcp` and carry `aud = qslate-mcp`. A browser session JWT
  (`aud = qslate-web`) is **rejected** by `/mcp`, and an MCP token is rejected by
  every non-agent route. No audience confusion is possible.
- **Consent screen** (frontend route `/oauth/consent`): shows the client name,
  its metadata domain, the redirect host, and each requested scope in plain
  language, plus the plan limits that will apply. No pre-ticked scopes.
- **Agent sessions.** Each grant creates an Auth session of kind `agent`
  (`sid` + `client_id` + `scopes` + `created_from`). Because every service already
  validates the live `sid` on each request, revoking a connection in
  **Settings → Connected agents** cuts the agent off everywhere within one
  request. Agent sessions have their own absolute lifetime (default 30 days) and
  are listed and revocable individually.
- **Refactor of API keys.** Keys gain a `kind` (`runner` | `mcp`). The current
  rule "a Runner key cannot authenticate account-management routes" generalizes
  to "a key can only reach routes whose declared scope it holds".

### 2.3 No token passthrough

The MCP service **never forwards the client's credential**. On each request:

1. It validates the incoming token (signature, `aud = qslate-mcp`, expiry), or
   for a PAT calls Auth's internal `POST /internal/token-exchange`
   (RFC 8693 semantics) once and caches the result until shortly before expiry.
2. It obtains from Auth a **delegated agent JWT**: 5-minute lifetime,
   `aud = qslate-api`, `sid` = the agent session, `scope` = the granted scopes,
   `act = {client_id}` for audit.
3. It calls the gateway's internal listener with that JWT only.

The MCP service holds no signing key, no database credentials and no long-lived
secret other than its workload identity towards Auth.

### 2.4 Scopes

Scopes are deliberately narrow and v1 contains no destructive scope.

| Scope | Allows | Gateway routes |
| --- | --- | --- |
| `data:read` | List datasets and their coverage | `GET /data/symbols`, `GET /data/custom`, `GET /data/custom/{id}` |
| `strategies:read` | Read own strategies, versions, parameter schema | `GET /strategies*` |
| `strategies:write` | Create strategies and new immutable versions, lint | `POST /strategies`, `PUT /strategies/{id}`, `POST /strategies/lint` |
| `backtests:read` | Status, reports, comparison | `GET /backtests*`, `POST /backtests/compare`, `GET /research/*` |
| `backtests:run` | Submit runs and optimizations inside a study, holdout evaluation | `POST /research/*`, `POST /backtests/run`, `POST /backtests/optimize` |
| `marketplace:read` (phase 3) | Search public catalogue | `GET /marketplace/*` |

Never grantable to an agent: account and profile changes, API keys, OAuth
connections, deletion of anything, dataset upload/mapping, Marketplace
publication, installs, reviews, cancellation of runs the agent did not start.

### 2.5 Gateway refactor

- `routes.json` gains `"scopes": ["backtests:run"]` and `"audiences": [...]` per
  route. **Default deny:** a token with a `scope` claim can only reach routes that
  declare one of its scopes. Browser JWTs (no `scope` claim) keep today's behavior.
- New routes: `POST|GET|DELETE /mcp` → MCP service, the two `.well-known`
  documents, and the Auth OAuth endpoints.
- The in-memory limiter is replaced by a **distributed** limiter (Valkey/Redis,
  token buckets with Lua for atomicity), as already noted as missing in
  [architecture.md](architecture.md). The in-memory limiter stays as fallback
  with stricter values if Valkey is down (fail closed for `/mcp`).
- `/mcp` validates `Origin` when present (DNS-rebinding protection), requires
  TLS in production, and sends no CORS headers.

---

## 3. Tool surface

Ten tools, each with a short description, strict input schema
(`additionalProperties: false`, explicit bounds), an `outputSchema`, and
annotations. Every result is returned as `structuredContent` plus a short
text summary.

| Tool | Scope | Annotations | Purpose |
| --- | --- | --- | --- |
| `list_datasets` | `data:read` | read-only | Public and owned datasets, resolution, coverage, **discovery/holdout boundary** |
| `get_strategy` | `strategies:read` | read-only | Source and parameter schema of one version |
| `list_strategies` | `strategies:read` | read-only | Paginated, 20 max per page |
| `save_strategy` | `strategies:write` | non-destructive | Create or add an immutable version; returns lint diagnostics inline |
| `start_study` | `backtests:run` | non-destructive | Open a research study (strategy lineage × dataset × objective); returns budget |
| `run_backtest` | `backtests:run` | non-destructive, idempotent | Run on the **discovery** split; waits up to 50 s, else returns a run ID |
| `run_optimization` | `backtests:run` | non-destructive, idempotent | Bounded grid / seeded random search inside the study |
| `get_report` | `backtests:read` | read-only | Compact report of a run, optimization or study; `detail` levels |
| `evaluate_holdout` | `backtests:run` | non-destructive, **costly** | One-shot final evaluation on sealed data with the full robustness suite |
| `open_in_lab` | `backtests:read` | read-only | Deep link to the run or study in the Lab UI |

Resources (read on demand, not sent every turn):

- `qslate://docs/strategy-api` — the `Strategy` / `on_bar(ctx)` contract, the
  `Context` API and a minimal example.
- `qslate://docs/limits` — the caller's plan, live remaining budget and the rules
  of section 5.
- `qslate://docs/methodology` — how studies, holdout and deflated metrics work.

Prompts: `research_workflow` — a short template guiding the agent through
hypothesis → study → discovery runs → single holdout evaluation.

Idempotency: tools that submit work accept an optional `request_id`; otherwise
the MCP service derives the Lab `Idempotency-Key` from
`hash(agent_sid, tool, canonical_arguments)`. A retried tool call never
enqueues twice.

Long runs: `run_backtest` blocks up to 50 s while emitting MCP progress
notifications (from Lab's existing progress events), then returns
`{status: "running", run_id}`. The agent calls `get_report` later. MCP Tasks
can replace this pattern once client support is broad.

---

## 4. Overfitting guards

An agent can run hundreds of variations per hour. Without guards it will always
find something that looks great in-sample. The platform therefore enforces the
following, in Lab, independently of what the agent is told.

### 4.1 Studies

Every agent run belongs to a **study**: owner × strategy lineage × dataset ×
objective metric. Lab stores per study: trial count (all runs and optimization
trials, including failed ones), the distribution of trial Sharpe ratios, the
splits, and holdout evaluations. The Lab UI shows studies too, so humans
benefit from the same discipline.

### 4.2 Sealed holdout

- When a study starts, Lab freezes a split of the dataset's coverage:
  **discovery** (default first 70 %), **embargo** gap (default 2 % of bars, at
  least the strategy's warm-up `window`), **holdout** (remaining bars).
- `run_backtest` and `run_optimization` reject any period that intersects the
  embargo or holdout with `holdout_sealed`.
- `evaluate_holdout` runs a **frozen strategy version + frozen parameters** on the
  holdout. It is limited per **owner × dataset × holdout window**, not per study,
  so opening a new study does not give a fresh look at the same data:
  default 3 evaluations, then the holdout is marked **burned** and every later
  report says so. Changing code or parameters after a holdout look is recorded as
  "post-holdout modification" and flagged.
- Discovery itself supports **walk-forward** (`validation: "walk_forward"`,
  3–5 anchored folds), billed per fold.

### 4.3 Deflated and robust metrics

Computed by Lab in Go from stored equity curves and trades (no user code runs):

| Check | Where | Output |
| --- | --- | --- |
| **Deflated Sharpe ratio** (Bailey & López de Prado) using study trial count, Sharpe variance across trials, skew and kurtosis | every report | `dsr_probability` next to raw Sharpe |
| **Minimum evidence**: ≥ 30 trades, ≥ 500 bars, trades / free parameters ≥ 10 | every report | `insufficient_evidence` flag |
| **Concentration**: share of PnL from top 3 trades, longest flat period | every report | warning |
| **Benchmark**: buy-and-hold over the same period, excess return | every report | `vs_benchmark` |
| **Parameter stability**: ± 10 % / neighbor grid around chosen parameters (≤ 8 runs) | holdout evaluation | dispersion of the objective; `fragile` if the optimum is a spike |
| **Cost stress**: 2× commission and slippage | holdout evaluation | degraded metrics |
| **Trade bootstrap**: 1 000 resamples of trade order | holdout evaluation | drawdown and return confidence intervals |
| **Probability of backtest overfitting** (CSCV, 16 partitions) | optimization reports, phase 3 | `pbo` |
| **Degradation**: discovery vs holdout objective | holdout evaluation | ratio and verdict |

### 4.4 Verdict and wording

Every report carries a machine-readable `verdict`:
`insufficient_evidence | likely_overfit | fragile | robust_candidate`, plus
`warnings[]` and the study's trial count. Reports never say "profitable"; the
summary text states which split the numbers come from and how many trials were
searched. A discovery-only result is always labelled *in-sample*.

### 4.5 Study budget

A study accepts at most N trials (plan-dependent, default 200). Past that, runs
are refused with `study_budget_exhausted`: the agent must form a new hypothesis
(new study), which is itself counted against daily limits. This caps blind
search independently of compute credits.

---

## 5. Limits and cost control

Limits are layered so that one misconfigured layer cannot exhaust capacity.
Every refusal returns a JSON-RPC tool error with `code`, `limit`, `remaining`
and `retry_after_seconds`, so agents back off instead of looping.

### L0 — Global protection (operators)

- `mcp.enabled` kill switch in MCP config; `agent_execution.enabled` in Lab.
- **Separate agent lane**: Lab queue entries get `origin = agent | web`. Workers
  reserve a configurable share of slots for `web`, so agents can never starve
  human users. Agent concurrency has a global cap.
- **Global daily compute budget** (CPU-seconds) for the agent lane; when reached,
  admission returns `503 capacity_exhausted` with `Retry-After`. Alert at 70 %.
- Global queue depth cap for the agent lane.

### L1 — Plan quotas (Usage service, monthly and daily)

New `services/usage` (the `usage` domain is already planned in
[contracts.md](contracts.md)) owns a **ledger** of compute units.

- **Unit cost**: 1 unit = one backtest ≤ 20 000 rows within the 120 s timeout.
  Walk-forward = folds × 1; optimization = trials; holdout evaluation ≈ 1 + 8
  stability + 1 stress = 10 units.
- **Reserve → commit / refund**: Lab reserves units in the same admission flow as
  the outstanding-run check, before enqueueing. Platform failures refund;
  user-code failures and timeouts are charged (otherwise crashing code is free
  compute). Reservations are idempotent on the Lab `Idempotency-Key`.
- Indicative plans (to be tuned with real costs):

| | Free | Pro | Team |
| --- | --- | --- | --- |
| Units / day | 50 | 1 000 | 5 000 |
| Units / month | 500 | 20 000 | 100 000 |
| Concurrent agent runs | 2 | 5 | 20 |
| Optimization trials / call | 10 | 25 | 100 |
| Holdout looks / dataset window | 3 | 3 | 3 |
| Agent connections | 2 | 10 | 50 |

MCP access requires a verified email.

### L2 — Rate limits (gateway, distributed)

Per agent session **and** per user (an attacker opening many agent sessions
still hits the user bucket):

| Bucket | Default |
| --- | --- |
| Tool calls | 60 / min |
| Run / optimization submissions | 10 / min |
| `save_strategy` | 20 / min |
| OAuth token / DCR endpoints | 10 / min per IP |

### L3 — Per-call hard bounds (existing Lab/Strategy limits, kept)

Source ≤ 100 KB, dataset ≤ 20 000 rows / 4 MiB, period ≤ 366 days, job
timeout 120 s, 512 MB, 1 CPU, 64 PIDs, no network, logs ≤ 32 KiB,
optimization ≤ 25 trials and ≤ 8 dimensions, ≤ 50 outstanding runs.

### L4 — Waste reduction

- **Result cache**: Lab keys completed results by
  `(engine_image, strategy_sha256, dataset_sha256, period, effective_parameters, costs)`.
  An identical request returns the cached result for **zero units** but still
  counts as a study trial (it is still a look at the data).
- **Loop breaker**: 10 consecutive failed runs in a session → 5-minute cooldown
  with an explicit error recommending `lint` / reading the strategy guide.
- `save_strategy` lints before saving; source that does not compile never
  reaches the queue.

### L5 — Response size (the agent's tokens)

The user pays for their model's context, so large responses cost them money and
degrade agent quality.

- Default `get_report` (`detail: "summary"`) targets **≤ 1 500 tokens**: key
  metrics rounded to 3 significant digits, verdict, warnings, trial count.
- `detail: "trades"` returns aggregate trade statistics plus best/worst 5 trades;
  `detail: "equity"` returns ≤ 100 downsampled points (LTTB). Never full arrays.
- Logs: last 20 lines, 2 KB maximum, already redacted by Lab.
- Hard ceiling of 16 KB serialized per tool result; above that the MCP service
  truncates and returns a `resource_link` / `open_in_lab` URL instead.
- Tool descriptions are kept under ~60 words each; the full methodology lives in
  resources that are read only when needed.

---

## 6. Security

### 6.1 Threat model

| Threat | Mitigation |
| --- | --- |
| Stolen MCP token used elsewhere | Short lifetimes, audience binding, PKCE, refresh rotation with family revocation (existing), per-connection revocation |
| Token passthrough / confused deputy | MCP never forwards client tokens; downstream uses a 5-min delegated JWT with explicit scopes and `act` claim |
| Agent escalates to account takeover | No account, key, OAuth or deletion scope exists; gateway default-deny on scoped tokens |
| Cross-tenant access | Unchanged: owning services check ownership and live `sid`; others' resources return 404 |
| Malicious code submitted by an agent | Same pipeline as humans: lint without execution, runsc, no network, no credentials, bounded resources. Planned `security` domain AST policy applies to both |
| **Prompt injection through returned data** (strategy source, logs, dataset names, Marketplace text) | Untrusted strings are returned only in clearly typed fields (`untrusted_text`), control characters stripped, length capped; no free text from other users in v1 (Marketplace tools phase 3, descriptions sanitized) |
| Data exfiltration from the sandbox | Jobs have no network; outputs go only to the owner; logs redacted |
| Compute abuse (mining, denial of wallet) | Layers L0–L4; charged failures; verified email; global budget |
| DNS rebinding / browser-originated calls to `/mcp` | Origin validation, no CORS, bearer token required |
| Session hijacking via `Mcp-Session-Id` | Session ID is never an authentication factor; it is random, bound to the principal and checked against the bearer token on every request |
| Malicious OAuth client | Consent shows the client's metadata domain and redirect host; exact redirect matching; unused clients pruned; per-user list of connected agents |

### 6.2 Everything is reversible

Strategies are immutable versions, runs are append-only, studies and holdout
burns are append-only. v1 has no delete tool. The worst an agent can do is
spend the user's quota, which is bounded by plan and visible in the UI.

### 6.3 Audit

The MCP service emits one structured audit event per tool call: user ID,
agent session, client ID, tool, hash of canonical arguments, result code,
units charged, latency. Retained 90 days, visible to the user in
**Settings → Connected agents → Activity**. No strategy source or tokens in logs.

---

## 7. Changes per component

| Component | Change | Size |
| --- | --- | --- |
| **Auth** | OAuth AS endpoints and metadata, CIMD/DCR, consent API, agent sessions, `mcp` key kind, internal token exchange, `scope`/`act` claims | Large |
| **Gateway** | Scope- and audience-aware routes (default deny), Valkey limiter, `/mcp` and `.well-known` routes, Origin checks | Medium |
| **Lab** | Studies and splits, holdout ledger, trial counting, robustness post-processing (DSR, stability, stress, bootstrap), result cache, `origin` lane and slot reservation, compact report endpoint `GET /research/...` | Large |
| **Usage** (new) | Ledger with reserve/commit/refund, plans, daily/monthly windows, read API | Medium |
| **MCP** (new) | Go SDK server, 10 tools, resources, prompt, schemas, response budgeting, audit events | Medium |
| **Strategy / Market Data** | None required; Market Data exposes coverage bounds already needed for splits | Small |
| **Frontend** | OAuth consent page, Settings → Connected agents (list, revoke, activity), MCP token creation, Lab study view (trial count, holdout status, verdict), deep-link targets | Medium |
| **Infra** | Valkey, `mcp` deployment, alerts on agent budget and queue depth | Small |

---

## 8. Delivery plan

**Phase 0 — prerequisites.** Production runsc execution validated and enabled;
distributed rate limiting; Lab `origin` lane.

**Phase 1 — private beta (PAT only).** Scoped `mcp` keys and token exchange,
gateway scopes, Usage ledger, MCP service with `list_datasets`,
`list_strategies`, `get_strategy`, `save_strategy`, `start_study`,
`run_backtest`, `get_report`, `open_in_lab`; studies with sealed holdout,
trial counting, DSR, minimum-evidence checks, result cache.

**Phase 2 — public launch.** OAuth 2.1 for hosted connectors, consent page,
Connected agents settings, `run_optimization`, `evaluate_holdout` with the full
robustness suite, walk-forward.

**Phase 3 — ecosystem.** PBO for optimizations, Marketplace read tools,
paid plans wired to billing, MCP Tasks for long jobs.

---

## 9. Verification

- **Contract tests** per tool: schemas, bounds, error codes, response-size
  ceilings.
- **Security tests**: browser JWT on `/mcp` → 401; MCP token on non-agent
  routes → 403; missing scope → 403; cross-tenant IDs → 404; revoked agent
  session → 401 on next call; DCR and token endpoint rate limits.
- **Overfitting tests**: holdout-intersecting periods rejected; new study on the
  same dataset does not reset holdout looks; cached results still count as
  trials; DSR decreases as trials increase on fixed returns.
- **Limit tests**: concurrent reservations never overdraw the ledger; refunds on
  platform failure only; agent lane never consumes reserved web slots; kill
  switch and global budget return 503 with `Retry-After`.
- **Agent evaluation**: scripted sessions with a real MCP client checking that a
  typical research loop stays under budget and that reports are understood
  (e.g. the agent does not present in-sample metrics as expected performance).
