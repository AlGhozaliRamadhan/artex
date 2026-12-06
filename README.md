<div align="center">

<img src="web/public/logo.svg" width="84" alt="ARTEX logo" />

# ARTEX

**Autonomous penetration testing that keeps its receipts.**

Self-hosted, LLM-driven penetration testing and attack surface management. A planner turns a goal into intents, workers run real tools, and every finding stays tied to the assets and HTTP traffic that prove it.

![personal build](https://img.shields.io/badge/status-personal%20build-6b34db)
[![License](https://img.shields.io/github/license/AlGhozaliRamadhan/artex?color=6b34db)](LICENSE)
[![Go](https://img.shields.io/github/go-mod/go-version/AlGhozaliRamadhan/artex?color=6b34db)](go.mod)

[Quick start](#quick-start) · [This build](#this-build) · [How it works](#how-it-works) · [Features](#features) · [Install](#installation) · [Configuration](#configuration) · [Security](SECURITY.md)

</div>

---

## What ARTEX is

ARTEX is a self-hosted penetration testing platform built around LLM agents. A planner reads what is known about the target, dispatches work as intents, and workers claim and execute those intents with real tools such as nmap, nuclei, httpx, ffuf, sqlmap and the rest of the packaged toolchain. Results are written back into persistent graphs, and the write-back wakes the planner again. The loop keeps going until the goal is proven or the budget runs out.

It is built for authorized security work: lab environments, your own infrastructure, and bug bounty or disclosure programs within their published scope. Findings are evidence-backed, not chat opinions, and every autonomous action passes through scope rules, approval gates and token budgets.

- **Closed loop.** Goal decomposition, intent dispatch, worker execution and write-back are one cycle. The next round starts from what the previous round learned.
- **Two graphs.** A shared asset graph records what exists. A per-task exploration graph records what was tried, what it produced and why. Anchors connect them.
- **Evidence first.** A recording MITM proxy and a browser extension capture real requests and responses. Findings, evidence quotes and retests point at the exact exchange.
- **Guardrails.** Human approval rules, scope and target gates, task and intent budgets, target noise pacing and a prompt-injection boundary for tool output.
- **Single binary.** Go backend with the Next.js console embedded. PostgreSQL is the only external service.

## This build

> **Personal build.** This is the ARTEX checkout I run for my own security work. It is not the community release and has no support commitment. Upstream is [BaaRai/ARTEX](https://github.com/BaaRai/ARTEX), and the original project was started by [Autumn-27](https://github.com/Autumn-27). I keep local changes here that upstream does not ship, and I tune the system for a single metered LLM endpoint. If you found this repo by search and want the supported distribution, use upstream.

The list below is what differs in day-to-day behavior. The full history of fixes and additions is in [CHANGELOG.md](CHANGELOG.md).

| Area | Change in this build |
| --- | --- |
| Worker scheduling | A smart wait line (`work_line`) admits a limited number of workers per task. The rest wait without claiming an intent, then take the next free slot. Order is higher intent priority first, then arrival order. Default `1`, so one worker spends tokens at a time. Live-updatable from settings. New in this repo. |
| Provider session | For opencode zen behind 9router, the free-tier allowance is keyed to `x-opencode-session`. This build mints a valid session id from the clock, keeps it per conversation, and rotates it when the gateway refuses it. False free-tier 429s are replayed at 2s, 5s and 12s before they are trusted. A confirmed throttle parks as `llm_throttle` and reopens in a minute, not as an exhausted quota. |
| Context budget | Bounded context projection keeps the newest tool results verbatim and trims older ones to a head and tail, under a fixed per-request budget. The durable transcript is unchanged. |
| Worker launch size | The worker gets a windowed overview and a capped inline `task_brief`; the planner keeps the full snapshot. Full detail stays reachable through `task_brief` and the trace tools. |
| Tool output | Tool results are cut at an 8,000-character head by default, with overflow written to the session spill file and a pointer left for the model. |
| Tool names | Capitalized tool names that the gateway rejects are aliased on the wire (`Read` to `ReadFile`, `Edit` to `EditFile`), with `ARTEX_TOOL_ALIASES` for extensions. |
| Asset defaults | No built-in fuzzy blocklist. Blocking is opt-in per deployment or per task. |
| Deployment | Tuned for Podman on Windows with mirrored networking, driven by `scripts/podman.ps1`. Docker Compose, native binaries and source builds still work. |

The `main` branch here is what gets deployed. Release images and GHCR packages from upstream do not contain these changes.

## Quick start

The deployment this repo is tuned for is Podman on Windows. The script checks the podman machine, builds the image from this checkout, starts PostgreSQL and ARTEX, and waits until the UI answers.

```powershell
git clone https://github.com/AlGhozaliRamadhan/artex.git
cd artex
Copy-Item .env.example .env        # set POSTGRES_PASSWORD; add the LLM endpoint and key
.\scripts\podman.ps1 up -Build
.\scripts\podman.ps1 check
```

Open **http://127.0.0.1:8787**. The first visit goes to `/setup` and asks for the one-time token printed at startup:

```powershell
podman logs artex | Select-String "Setup token"
# or: .\scripts\podman\artex.ps1 token
```

The script needs WSL mirrored networking. If `%USERPROFILE%\.wslconfig` does not contain `networkingMode=mirrored` under `[wsl2]`, it prints the line to add and asks for `wsl --shutdown`. Day to day:

```powershell
.\scripts\podman.ps1 up        # start, build only if the image is missing
.\scripts\podman.ps1 logs -Follow
.\scripts\podman.ps1 down      # stop containers and power the VM down
.\scripts\podman\artex.ps1 start | stop | open | token | check | logs | shell | build
```

With Docker instead:

```bash
cp .env.example .env
docker compose up -d --build
# Docker Desktop on Windows or macOS:
docker compose -f docker-compose.yml -f docker-compose.desktop.yml up -d --build
```

## Screenshots

| Tasks | Findings |
| :---: | :---: |
| ![ARTEX tasks dashboard](screenshots/tasks.png) | ![Findings with evidence](screenshots/findings.png) |

| Agent session and tool calls | Exploration graph |
| :---: | :---: |
| ![Worker session and tool calls](screenshots/sessions.png) | ![Per-task exploration graph](screenshots/graph.png) |

| Traffic recording | Interception approvals |
| :---: | :---: |
| ![Recorded HTTP traffic](screenshots/traffic.png) | ![Human approval gate](screenshots/intercept.png) |

More: [assets](screenshots/assets.png), [coverage graph](screenshots/assets_test.png), [agents](screenshots/agents.png), [LLM profiles](screenshots/llm.png), [chat](screenshots/chat.png), [logs](screenshots/logs.png).

## How it works

### Two graphs, linked by anchors

The **asset graph** is shared across tasks and belongs to a company: `root_domain`, `subdomain`, `ip`, `service`, `app` and `endpoint` nodes with parent-child links and program-side deduplication. Agents submit raw observations; the program decides identity.

The **exploration graph** is per task: `goal`, `intent`, `fact`, `finding` and `hint` nodes connected by `spawns`, `derived_from`, `yields` and `proves` edges. It is the audit trail of reasoning and progress.

`exploration_anchors` ties exploration nodes to concrete assets. That link powers asset test coverage, the coverage graph and the question "which intents touched this endpoint".

```mermaid
flowchart LR
  subgraph EG["Exploration graph (per task)"]
    direction TB
    G["goal"] -->|spawns| I1["intent A"]
    I1 -->|yields| F1["fact"]
    F1 -->|derived_from| I2["intent B"]
    I2 -->|proves| FD["finding"]
  end
  subgraph AG["Asset graph (shared)"]
    direction TB
    RD["root_domain"] --> SD["subdomain"] --> SV["service"] --> EP["endpoint"]
  end
  I1 -. anchor .-> SD
  F1 -. anchor .-> SV
  I2 -. anchor .-> EP
  FD -. anchor .-> EP
```

### The engine loop

1. A graph change wakes the planner after a debounce.
2. The planner reads the situation (overview, coverage, scope, open intents) and dispatches zero or more intents. Most wake-ups dispatch zero because no uncovered direction remains.
3. A worker claims one intent through the frontier queue. Claiming is fenced with a token and a heartbeat, so a dead worker's intent can be recovered.
4. The worker executes with real tools through Bash, HTTP or the packaged scanners. The recording proxy traces the traffic.
5. The worker writes facts, assets and findings back into both graphs, and the cycle starts again. `prove_goal` closes the task.

The planner keeps a **per-task todolist across wake-ups**, so multi-step chains (find an injection, get credentials, move laterally) are recorded once and advanced only when their prerequisites exist as facts. Workers can search each other's traces for observations that never became facts, while each worker stays confined to the intent it claimed.

## Features

### Evidence and findings

- Recording MITM proxy on `:8788` with a generated CA. Bash and HTTP tool calls are traced, and a request/response pair can be bound to a finding as proof.
- Browser extension in `extension/` for authenticated targets. Log in once with captcha, email OTP or 2FA, capture the session, and the traffic lands in the same store. Bodies are truncated at 256 KiB, batches capped at 50.
- Findings carry a POE level, verification status and note. A finding is `verified` only when a bound proof and verbatim evidence quotes support it. Gzip and deflate bodies are decoded before the quote check.
- Traffic replay from the detail view, and a retester agent that re-runs a finding, records `Still reproducible`, `Fixed` or `Cannot confirm`, and can move it to `Fixed` without losing the original evidence.
- Reports, exports and task archives. Traffic snapshots stay encrypted at rest.

### Control and budgets

- Interception gate for tool calls, with `string`, `regex` and argv-prefix rules. An argv rule is a JSON array of 1 to 8 tokens and matches a single simple command; pipes, substitutions, wrappers and redirections do not match. Every approval records `human`, `rule`, `model` or `system`.
- Scope rows define the coverage denominator. Assets outside the declared scope are not explored. The target gate, off by default, can refuse destinations that were not approved.
- Task budgets through `ARTEX_TASK_BUDGET_TOKENS` and `ARTEX_TASK_BUDGET_TURNS`, intent budgets through `ARTEX_INTENT_BUDGET_TOKENS` and `ARTEX_INTENT_BUDGET_TURNS`. Near the reserve the task enters a forced wrap-up instead of starting another worker.
- Noise governor through `ARTEX_NOISE_PROFILE=quiet|balanced|aggressive`, with per-host rate, burst, in-flight cap, jitter, backoff on 429/503 and a short GET cache. Agents also receive low-and-slow flags for the installed scanners.
- Untrusted tool output is framed between nonce-tagged markers by default, so the model treats results as data.
- Bounded context and the 8,000-character tool head keep a long run from re-sending every scanner dump on every turn.

### Assets and coverage

- Coverage ledger and force-directed graph: in-scope assets are marked tested or untested, with the intents, facts and findings attached to each node.
- Company-scoped asset graph shared across tasks, with domain to subdomain to service to endpoint containment.
- ScopeSentry sync by project or task, merged into the asset graph through company scope.
- Task categories, templates, relations and archives for repeatable work.

### Platform

- LLM profiles with failover for Anthropic, OpenAI, OpenAI-compatible relays, Ollama and bearer-token Bedrock gateways. In this personal deployment I run one model through a 9router combo.
- Token accounting per task and session, cache reads and writes, and an LLM record for every call.
- MCP servers over Streamable HTTP or legacy SSE, skills, memory and a task workspace.
- Web search through Brave, Tavily or the opt-in Keenable backend, with the key encrypted at rest.
- Next.js UI embedded with `go:embed`, JWT auth, SSE activity stream, and PostgreSQL as the only external dependency.

## Installation

### Podman on Windows

`scripts/podman.ps1` drives the stack with plain `podman` commands, so no compose provider is needed. It builds `artex:local` from the checkout, creates the named volumes, starts `artex-postgres` and `artex` on host networking, and waits for health.

- Host networking inside the machine plus `networkingMode=mirrored` in `.wslconfig` lets the container reach a local LLM router at `127.0.0.1:20128` and follow the machine's real network path.
- ARTEX binds `0.0.0.0:8787` and `0.0.0.0:8788` inside the VM because Windows cannot see a `127.0.0.1` listener there. Windows still reaches them on loopback, and the firewall blocks unsolicited LAN inbound. `-LanLockdown` adds explicit block rules.
- Runtime state uses named volumes (`artex-data`, `artex-keys`, `artex-skills`, `artex-pgdata`) because host bind mounts from `/mnt/d` ignore chmod and fail the agent isolation self-test. Back them up with `podman volume export`.

`compose.podman.yml` describes the same stack for `podman compose` if you have a compose provider on `PATH`.

### Docker Compose

```bash
git clone https://github.com/AlGhozaliRamadhan/artex.git
cd artex
cp .env.example .env
docker compose up -d --build
```

The checkout build needs Docker buildx. Docker Desktop and get.docker.com include it; some distro packages and Homebrew's docker CLI do not.

On Docker Desktop for Windows or macOS, layer `docker-compose.desktop.yml` over the base file. Host bind mounts there ignore permission changes and the isolation self-test fails closed, so the overlay swaps `data`, `keys` and `skills` for named volumes inside the VM. Use the same two `-f` flags for every later compose command.

The upstream project publishes a multi-arch image to `ghcr.io/baarai/artex`; that image is upstream code and will not include this repo's changes. This build is compiled locally.

### Prebuilt binaries and source

Release zips from upstream contain `artex`, `start.sh` (`start.bat` on Windows), `skills/` and `config.example.json`. Start through the script, not the binary, so crashes restart with backoff.

To build this checkout:

```bash
cd web && npm ci && npm run build:static && cd ..
cp -r web/out server/webui/dist
CGO_ENABLED=0 go build -tags embedui -o artex ./cmd/artex
./start.sh
```

`./build.sh --release` builds and embeds the frontend, strips symbols and writes zips for Linux, macOS and Windows. UPX is opt-in and off by default. Draw a release archive's `SHA256SUMS`, CycloneDX SBOM and GitHub provenance from the upstream release that produced it.

### Expose it safely

The UI and API share port 8787, and the activity stream is same-origin, so a reverse proxy only needs 443 open. Two things matter:

- Disable proxy buffering and raise the read timeout, or SSE connects and then goes silent.
- Set `ARTEX_TRUSTED_PROXIES` to the proxy address. Login throttling is 10 attempts per minute per client IP, and HSTS is only sent when the request is known to be HTTPS.

```nginx
location / {
    client_max_body_size 513m;
    proxy_request_buffering off;
    proxy_pass http://127.0.0.1:8787;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_buffering off;
    proxy_cache off;
    proxy_read_timeout 3600s;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
}
```

## Configuration

### Database

Set a full URL in `ARTEX_PG_DSN`, or the parts in `ARTEX_PG_HOST`, `ARTEX_PG_PORT`, `ARTEX_PG_USER`, `ARTEX_PG_PASSWORD`, `ARTEX_PG_DBNAME` and `ARTEX_PG_SSLMODE`. The parts are preferred when the password contains URL-special characters, because ARTEX percent-encodes it. A `config.json` works for source installs. The database is startup configuration; there is no runtime switcher.

PostgreSQL 16 or newer. External instances are supported. Moving the database does not move `data/`: spilled traffic blobs, LLM transcripts, task files and local archives stay on local disk, so mount that path on a suitably sized volume or set `ARTEX_ARCHIVE_STORAGE=s3`.

### LLM

Set `ANTHROPIC_API_KEY` or `OPENAI_API_KEY`, or configure a profile in the UI. Optional environment variables: `ARTEX_LLM_PROVIDER` (`anthropic`, `openai`, `openai-responses`, `ollama`, `bedrock-gateway`), `ARTEX_LLM_MODEL`, `ARTEX_LLM_BASE_URL`, `ARTEX_LLM_PROXY`, `ARTEX_LLM_SESSION_HEADER` and `ARTEX_LLM_API_KEY`.

For an Anthropic-format endpoint, the base URL has no `/v1`; ARTEX appends `/v1/messages`. For OpenAI-format endpoints the base URL ends in `/v1`, and ARTEX appends `/chat/completions` or `/responses`. Any gateway that serves OpenAI-style chat completions works with the OpenAI format; load its model list with the refresh button in the profile dialog. For opencode zen behind 9router, set `ARTEX_LLM_SESSION_HEADER=x-opencode-session` so the free-tier session handling in this build takes effect.

### Settings and environment

| Setting | Default | Effect |
| --- | --- | --- |
| `workers` | `3` | Worker goroutines per task. Part of the system settings, not the environment. |
| `work_line` | `1` | Workers admitted at once per task. `1` is serial; higher values run more workers in parallel. Applies immediately. |
| `ARTEX_UNTRUSTED_BOUNDARY` | on | Nonce-tagged framing around tool output. Set to `0` to disable. |
| `ARTEX_BOUNDED_CONTEXT` | on | Per-request trim of older tool results. `0` disables it. |
| `ARTEX_BOUNDED_KEEP_RESULTS` | `3` | Newest results kept verbatim. |
| `ARTEX_BOUNDED_OLD_CHARS` | `600` | Head and tail kept per older result. |
| `ARTEX_BOUNDED_OLD_TOTAL_CHARS` | `12000` | Total budget for trimmed results. |
| `ARTEX_TOOL_OUTPUT_CHARS` | `8000` | Tool result head. `0` restores the SDK default. |
| `ARTEX_TASK_BUDGET_TOKENS`, `ARTEX_TASK_BUDGET_TURNS` | off | Whole-task cap. `0` or unset means unlimited. |
| `ARTEX_INTENT_BUDGET_TOKENS`, `ARTEX_INTENT_BUDGET_TURNS` | off | One worker run cap. |
| `ARTEX_NOISE_PROFILE` | off | `quiet`, `balanced` or `aggressive` target pacing. The System settings card overrides it at runtime. |
| `ARTEX_TARGET_USER_AGENT` | empty | User-Agent on target requests that carry none. |
| `ARTEX_TRUSTED_PROXIES` | empty | CIDRs allowed to supply `X-Forwarded-For`. |
| `ARTEX_ARCHIVE_STORAGE` | local | `s3` moves cold task archives to object storage. |
| `ARTEX_UPDATE_CHECK` | off | Daily GitHub release check for the update banner. |
| `ARTEX_SECRET_KEY` | empty | Encryption key instead of `keys/secret.key`, for deployments without a persistent disk. |

Run flags: `-addr` sets the UI listen address (default `127.0.0.1:8787`), `-proxy` sets the traffic recorder (default `127.0.0.1:8788`, empty disables it). The proxy records target traffic; it is not an LLM proxy.

Multi-LLM worker rotation is available for tasks with a profile chain. It assigns successive intents A, B, A, B and lets separate intents run on different providers. This personal deployment uses one model, so rotation is off.

## Operations

### Backups

`scripts/backup.sh` dumps PostgreSQL and optionally the data directory, with rotation.

```bash
scripts/backup.sh --with-data    # database plus data/, keep 14
scripts/backup.sh --keep 7       # database only
```

Stored secrets are encrypted in the database with `keys/secret.key`. A database dump without that key cannot restore LLM keys, proxies, task credentials, notification settings, search keys or tool execution specs. Back up `keys/` next to the dump, or set `ARTEX_SECRET_KEY` to a stable value.

### Upgrades

Data survives an upgrade: the PostgreSQL volume, `data/`, `keys/` and `skills/` are untouched. On every start ARTEX applies the embedded schema baseline and then any pending migration in order, each in its own transaction. Back up first, then replace the binary or rebuild the image and restart.

With Podman: `.\scripts\podman.ps1 up -Build`. With Docker: `git pull && docker compose build artex && docker compose up -d artex`. On the Docker Desktop overlay, the `skills` volume is seeded only when first created, so refresh it after an upgrade if you want new built-in skills.

### Empty tool call

If a transcript shows a tool call with `{}` as its command, the model sent an empty input for a required argument. `(empty)` or `(failed to load)` means the stored detail is missing. `[]` is the recorded result body, not a failed call. Include the ARTEX version, model and a sanitized excerpt when reporting one.

## Development

```bash
./dev.sh    # backend :8787, proxy :8788, Next.js dev server :5173
```

- Backend: `go run ./cmd/artex` (build without `-tags embedui` if you use the dev server).
- Frontend: `cd web && npm run dev`, with `/api` proxied to the backend.
- Tests: `go test ./...`
- CI-equivalent checks: `./scripts/verify.sh`, `--full` for race and static web build, `--security` for `govulncheck`.
- Mock UI without a backend: `cd web && NEXT_PUBLIC_MOCK=1 npm run dev`.

## Architecture

| Layer | Responsibility |
| --- | --- |
| Frontend | Next.js static export embedded with `go:embed`; tasks, assets, exploration and coverage graphs, traffic, chat |
| server | `net/http` routing, JWT auth, SSE; `Manager` owns tasks, engines and stores |
| engine | One planner loop and a worker pool per task; the smart wait line paces admission; claim, pause, timeout and drain |
| agent | goals, planner, worker, main agent; tools expose both graphs to the model |
| db | PostgreSQL through pgx; embedded schema and numbered migrations at startup |
| supporting | MITM recording proxy, approval gate, enrichment, MCP, skills, memory, reports |

Code-level detail, execution flow and trust boundaries: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md). Startup, configuration precedence and key rotation: [docs/OPS.md](docs/OPS.md). The wait line: [docs/work-line.md](docs/work-line.md).

## Security

Report vulnerabilities privately through GitHub Security Advisories. See [SECURITY.md](SECURITY.md).

- Secrets at rest use AES-256-GCM with `keys/secret.key` or `ARTEX_SECRET_KEY`. ARTEX refuses to start when encrypted data exists and no key is available.
- `/setup` needs the one-time startup token. The UI binds to loopback by default.
- Login is limited to 10 attempts per minute per client IP, with trusted-proxy support for correct attribution.
- Tool output is framed as data for every agent by default.
- Traffic blobs are written owner-only. Release archives from upstream carry SHA-256 sums, an SBOM and build provenance.

## Project background

ARTEX was created by [Autumn-27](https://github.com/Autumn-27) and continues as a community project at [BaaRai/ARTEX](https://github.com/BaaRai/ARTEX). This repository is my personal copy of that work under the same AGPL-3.0 license, with the local changes listed in [This build](#this-build). Prior art: [Cairn](https://github.com/oritera/Cairn), and the approval-details UI was inspired by [AegisHook](https://github.com/RuoJi6/AegisHook).

## License and authorized use

ARTEX is licensed under the **GNU Affero General Public License v3.0**. See [LICENSE](LICENSE). Derivative works must stay under AGPL-3.0, and if you modify the project and offer it to users over a network, those users must be able to get the complete source.

The license does not restrict how the software is used, but these additional terms apply:

- Use ARTEX only against systems you own or are explicitly authorized to test, within the published scope and rules of engagement of a bug bounty or disclosure program.
- Scanning, probing or attacking a system without authorization violates these terms and may violate the law.
- You are responsible for complying with the laws of your jurisdiction. All liability from use rests with you.
- The software is provided as is, without warranty. The authors and contributors are not liable for loss, damage or legal disputes caused by its use.
