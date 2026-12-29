# zb — Status Bar, Knowledge Base & Safety Guard for ZCode

[简体中文](README.zh-CN.md) | English

**zb is a local-first, single-binary enhancement suite for ZCode on Windows, macOS and Linux.**
It hooks into ZCode's hook and MCP interfaces and adds the operational layer ZCode does not ship with:
a live status bar with copyable failure details, an injected lessons & knowledge base, a file-write guard,
token-usage analytics, session export, task/progress tracking, and deterministic daily housekeeping.

Everything runs on your own machine — one static Go binary, no runtime, no telemetry, no token cost.

Works with **ZCode on Windows x64, macOS (Apple Silicon & Intel) and Linux x64**.

**Keywords**: ZCode status bar, ZCode plugin, ZCode extension, ZCode MCP server, ZCode hooks,
ZCode knowledge base, ZCode usage analytics, ZCode guard, cross-platform developer tool.

---

## Problems zb solves

| Painful moment in ZCode | What zb gives you |
| --- | --- |
| An error tooltip flashes and disappears before you can read it, and failures vanish from the chat | **Status-bar failure badge**: `⚠ N` sits under the composer. Click it for a failure-detail panel covering **model failures, tool-call failures and failed attempts before an automatic retry**. Errors are grouped (`×2`, `×3`, …), the full text is selectable, and every row has a **Copy** button (plus **Copy all**). See [screenshot](#screenshots). |
| The model repeats the same mistakes session after session | **Lessons & knowledge base**: the `SessionStart` hook injects the top lessons, recent additions and environment notes within a budget; MCP tools and FTS5 full-text search (CJK friendly) let the agent look up the rest on demand; new lessons land in a review queue (`lessons_submit` → candidate → human review in `/kb`). |
| You do not know where tokens go, which model is slow, or how much cache is hit | **Usage & speed dashboard**: the status bar shows live `tok/s`, context usage, cache hit rate and turns/requests; the `/usage` page adds per-day / per-model / per-project breakdowns, cache ratio, cost estimates and error trends. |
| The agent edits files outside the project, or writes secrets to the wrong place | **Guard (PreToolUse hook)**: built-in + user rules return `allow` / `ask` / `deny`; writes outside the project are denied by default, secrets written outside `secret/` are refused, and every hit is logged for audit. |
| Long tasks stop halfway: empty responses after a stream drop, unapproved choices, leaving subagents running | **Stop-hook guards**: continuation on empty responses, delivery guard, unresolved-subagent guard, approval-stop wording detection; plus `wait` / `log` / `batch` MCP tools for long-running work. |
| Shell quoting and escaping break on Windows/MSYS and silently corrupt code | **Structured execution**: `run_script` (python/go source passed as JSON, no shell), `run_exec` (argv passed verbatim), `net_fetch` (direct → proxy → mirror fallback with a transparent `tried` list). |
| Session and task progress is lost between turns, sessions or machines | **Ledger, checkpoints & trace**: per-project ledger with one-command `resume`, commitment-backed progress entries, requirement ↔ test-case tracking with a regression gate, and `task check` / `task verify` for plan files. |
| Daily knowledge cleanup and candidate triage are manual | **Deterministic ops engine**: scheduled `integrate` (candidate dedup, tmp cleanup) and `tune` (rule suggestions) run with zero model calls and zero API keys; an optional model review path only runs if you configure a key. |

---

## Screenshots

> Web UI screenshots use demo data (`?mock=1`); the status-bar failure panel is the real `statusbar.js`
> rendered with demo data; `statusbar-live` is a real capture from a ZCode session.
> No real session content or personal information is shown.

**Status bar failure details** — click `⚠ N` to open the panel: model, tool and retry failures, grouped, copyable:

![Status bar failure details](docs/screenshots/statusbar-failures.png)

**Live status bar inside ZCode** — `⚡ tok/s · context (K + %) · cache hit · turns/requests`:

![Live status bar](docs/screenshots/statusbar-live.png)

**Usage analytics (`/usage`)** — token usage, cache hit ratio, per-model breakdown, peak and cost windows:

![Usage analytics](docs/screenshots/usage.png)

**Knowledge base (`/kb`)** — candidates / lessons / knowledge / environment, with FTS search and human review:

![Knowledge base](docs/screenshots/kb.png)

**Status bar settings** — style presets, context limits and live preview (`/settings#statusbar`):

![Status bar settings](docs/screenshots/statusbar.png)

---

## Highlights

- **Built for ZCode, cross-platform**: one binary for Windows, macOS and Linux. Registers ZCode hooks,
  an MCP stdio server, an optional status-bar injection (asar patch) and a local Web UI.
- **Single binary, zero dependencies**: pure Go + pure-Go SQLite (`modernc.org/sqlite`), `CGO_ENABLED=0`.
  No Node, Python or runtime needed.
- **Local-first and private**: knowledge, lessons, usage stats and sessions stay in your local data root.
  No telemetry, no cloud sync, no hidden external calls.
- **Zero-token by design**: injection, search, usage analytics, guard and daily ops are deterministic code.
  Only optional features (applying suggestions, semantic candidate review) call a model — and only after
  you configure a `base_url` and key.
- **Crash-safe and auditable**: event-sourced `changelog.jsonl` with single-transaction writes;
  `zb rebuild` replays everything, `zb verify` reconciles counts and bytes, guard hits are logged.
- **Multi-machine sync**: the changelog is plain text and git-friendly; `sync-push` / `sync-pull`
  reconcile entries fail-closed.
- **Free and open source** (MIT).

---

## Install

### Download

1. Download the file for your platform from [Releases](https://github.com/fenyue/zb/releases/latest):

   | Platform | File |
   | --- | --- |
   | Windows x64 | `zb.exe` |
   | macOS Apple Silicon | `zb-darwin-arm64` |
   | macOS Intel | `zb-darwin-amd64` |
   | Linux x64 | `zb-linux-amd64` |

2. Put it anywhere on your `PATH` (on macOS/Linux run `chmod +x`).
3. Register hooks + MCP into ZCode (idempotent read-modify-write), then run a health check:

   ```bash
   ./zb install
   ./zb doctor
   ```

4. Restart ZCode to pick up the hooks and MCP server.
5. Optional — install the status bar under the ZCode composer:

   ```bash
   ./zb statusbar install   # Windows: UAC prompt; macOS: grant App Management in Terminal
   ./zb statusbar check     # injected / clean / needs_reinstall
   ./zb statusbar remove
   ```

`zb install` only touches its own hook/MCP entries in `~/.zcode/cli/config.json`; `zb uninstall`
removes only entries pointing at this binary. Full cross-platform instructions (dual-machine sync,
data migration, rollback) are in [docs/SETUP.md](docs/SETUP.md).

### Build from source

Requirements: Go 1.26+ (see `go.mod`).

```bash
git clone https://github.com/fenyue/zb.git && cd zb
bash scripts/build.sh          # Windows: scripts\build.cmd
./dist/zb install && ./dist/zb doctor
```

Build outputs land in `dist/` (gitignored staging). The binary can live anywhere; hook/MCP registrations
point to its absolute path, so after moving it just run `install` again.

### Data root

Data and binary are separate. Default data root:

- **Windows**: scans `D:`…`Z:` in order and uses the first drive that has `<drive>:\.zcode_data`,
  taking `<drive>:\.zcode_data\db`; if none exists, `~/.zcode_data/db`.
- **macOS / Linux**: `~/.zcode_data/db`.

The data root also contains `backup/` (rebuild archives), `ledger/` (per-project ledgers),
`exec-stats.jsonl` (execution stats) and more. It is created on first use.

---

## What's inside

### 1. Status bar (ZCode injection)

`zb statusbar install` injects a small loader into ZCode's rendered `app.asar` (same-length patch,
backup preserved). The script itself is pulled live from the local `zb serve`, so style and logic
updates need no asar touch.

- **Metrics**: `⚡ tok/s`, context usage `303.9K (67.5%)`, cache hit `97.3%`, `17轮 320次` (turns/requests).
  Click the bar for a details popover: generation speed, TTFT, session start, last turn, data time.
- **Failure details**: `⚠ N` badge counts failures in the current session and its direct sub-sessions:
  - model failures (`status='error'`) and failed attempts of a later-successful retry (`status='completed'` with an error message),
  - tool-call failures (`tool_usage.status='error'`),
  - user cancellations and idle-mode sentinels are excluded.
  Clicking opens a panel grouped by `(kind, agent, error type, message)` with `×N` counts; tool rows show
  「工具 <tool name>」. Every row has a **Copy** button and the panel has **Copy all**; text is selectable.
- **Config**: five style knobs (color, font, size, gap, letter spacing), context window and sidebar entry
  in `/settings#statusbar`; changes apply within ~10 s.
- **Resilient**: hidden while `zb serve` is unreachable; auto-recovers; hot-reloads script updates.

### 2. Lessons & knowledge base

- **Automatic injection**: `SessionStart` hook (`zb inject`) writes a bounded summary of top lessons,
  recent additions and environment notes. After context compaction it injects only a checkpoint pointer.
- **On-demand retrieval**: MCP `lessons_query`, `knowledge_query`, `env_query`, plus `grep` / `glob`
  (wrapping ripgrep). FTS5 trigram indexing is friendly to Chinese/Japanese substring queries.
- **Write path**: one transactional entry (`PutEntry`): index + content DB → append `changelog.jsonl`.
  New knowledge/lessons submitted over MCP go to a candidate queue; humans approve in `/kb` or CLI.
- **Crash recovery**: `zb rebuild` validates the changelog and replays everything into fresh DBs;
  `zb verify` checks counts, hashes and byte-for-byte round trips.

### 3. Guard (PreToolUse hook)

`zb guard` reads the tool-call JSON and returns `allow` / `ask` / `deny`:

- `deny`: writes outside the project, secrets written outside `secret/`, unknown `/dev/*` targets;
- `ask`: deletes outside the project, statically unverifiable writes (ZCode shows an approval dialog);
- `allow`: whitelisted paths and in-project operations.

Hits are appended to `<data root>/guard-hits.jsonl`. Manage rules and path whitelists with `zb rule`.

### 4. Usage analytics & Web UI

`zb serve` hosts the MCP stdio server, the HTTP API and the Web UI on `127.0.0.1:7900` (port file `~/.zcode/zb.port`).
`zb ui` opens the browser; `?mock=1` renders an offline preview with demo data.

Pages: `/kb` (knowledge & candidates), `/usage` (usage / cache / model / project / error trends),
`/sessions` (session list and export), `/projects` (per-project ledgers), `/review` (daily ops reports
and settings), `/statusbar` (status bar install state and preview), `/settings` (one place for scheduled
tasks, agent keys, search keys, status bar, guard, UI, subagents).

Token accounting rule: each row is one request and `input_tokens` already includes `cache_read`;
live context = `MAX(input)`, real new tokens = `SUM(input − cache_read)`.

### 5. Sessions, projects & traceability

- **Session export**: `zb export-session <ref> [-o out.md] [--pdf]` exports a whole ZCode session to
  Markdown or PDF; the same is available from `/sessions` and `GET /api/sessions/{id}/export?fmt=md`.
- **Project ledger**: one SQLite database per project under `<data root>/ledger/`, holding requirements,
  bugs and events. `zb ledger checkpoint` / `zb ledger resume` give a one-command continuation summary.
- **Progress**: `zb progress add/list/show/sync` records progress entries; `done` requires a real commit
  hash; `zb progress sync` renders a progress block into `AGENTS.md` (or any marked block).
- **Traceability**: `zb trace add-req / add-test / update-test / run / status / timeline / at / export`
  tracks requirements ↔ test cases ↔ commit snapshots with a regression gate.
- **Task files**: `zb task check <file>` validates plan files (`task/*.md`); `zb task verify <file>`
  re-runs the automated acceptance entries and reports each expected vs actual result.

### 6. Structured execution tools

| Tool | What it does |
| --- | --- |
| `run_script` | Runs a python/go single-file script passed as JSON (no shell escaping); go results are cached by content hash (~19 ms warm). |
| `run_exec` | Runs any executable with argv passed verbatim (spaces, quotes, backslashes and `/PID /T` switches survive). |
| `net_fetch` | HTTP(S) fetch with direct → local proxy → mirror fallback chain and transparent `tried` list; `save_to` writes binary-safe files. |
| `wait` | Waits on a condition: file exists / contains / changed, port, process, HTTP, or a command; replaces blind sleeps. |
| `log` | Tail/read log files with regex filter, count mode and offset continuation. |
| `batch` | Runs several independent commands concurrently (jobs default 4, max 8); one failure does not abort the rest. |

All execution tools enforce absolute `cwd`, timeouts that kill the whole process tree, output truncation,
and deterministic JSON results.

### 7. Daily ops & housekeeping

`zb serve` (leader instance on the default port) runs two optional scheduled tasks, **off by default**,
controlled from `/review`:

- `integrate` (07:30 by default): deterministic candidate dedup against existing lessons/candidates
  (rejects duplicates with a recorded reason; never auto-promotes), tmp cleanup, task archive.
- `tune` (21:30 by default): rule-engine suggestions based on statistics (only writes suggestion files,
  never edits your agents/skills/global files directly) and optional semantic candidate review.

Zero Node, zero model, zero API key by default. Optional "apply suggestion" uses a model endpoint only
if you configure one.

### 8. Other useful commands

| Command | Purpose |
| --- | --- |
| `zb memory compact` | Deterministic cleanup of `MEMORY.md` (dedup, retire, archive oversized entries) |
| `zb template list\|show\|init <name>` | Built-in scaffolds: plan / probe / knowledge / memory |
| `zb agent list\|clone\|sync` | Manage model-pinned copies of subagent definitions under `~/.zcode/agents` |
| `zb exp ...` | Experiment loop (mechanical metrics → keep/discard) |
| `zb audit stuck` | Read-only probe for sessions that stopped mid-task |
| `zb lint-assert` / `zb mutate` | Test-quality gates: constant-assertion lint and mutation sampling |
| `zb sensitive check` | Verify `.zb/sensitive-paths.txt` entries exist and are well formed |
| `zb obs-report` | Observation report: read-first execution rate, deny rate, plan-vs-code deviation |
| `zb bridge adopt\|detach\|status` | stdio bridge for http MCP servers (retry + cached initialize/tools) |
| `zb opensync check\|sync\|push` | Push an internal repo to a public one with secret-pattern scanning, tests and remote verification |
| `zb sync-push` / `sync-pull` / `sync-apply` | Sync the knowledge changelog across machines via git |
| `zb import-lessons` / `import-knowledge` / `verify` / `rebuild` / `migrate-data` | Import, verify, rebuild and migrate data roots |
| `zb install` / `uninstall` / `doctor` | Register / unregister hooks + MCP / health check |

---

## MCP tools (13)

`zb serve` exposes 13 tools (narrow the surface with `--tools=a,b`; empty or `all` = full):

- **Query**: `lessons_query`, `knowledge_query`, `env_query`
- **Search**: `grep`, `glob` (wrap ripgrep; set `ZB_RG` if `rg` is not on PATH)
- **Submit**: `lessons_submit` (lands in the candidate queue for review)
- **Execute**: `run_script`, `run_exec`, `net_fetch`
- **Control**: `wait`, `log`, `batch`
- **Meta**: `list_tags` (controlled tag vocabulary)

---

## CLI quick reference

### Knowledge base

| Command | Purpose |
| --- | --- |
| `zb add <shard> <date> <summary> <root-cause> <fix>` | Add a lesson (auto-numbered; `--pending` for review queue) |
| `zb query --kind lesson\|knowledge --q "words" [--full]` | Full-text search |
| `zb bump <handle>` | Increment a lesson hit counter |
| `zb edit --kind lesson\|knowledge ...` | Edit an entry through the single write path |
| `zb remove --kind lesson\|knowledge <id> [--yes]` | Delete (snapshot kept in changelog for recovery) |
| `zb knowledge add ...` / `knowledge approve <id>` | Add / approve knowledge entries |
| `zb candidate list\|promote\|reject` | Candidate review queue |
| `zb rebuild --data <D>` / `zb verify --data <D>` | Rebuild from changelog / five-point reconciliation |

### Hooks / injection

| Command | Purpose |
| --- | --- |
| `zb inject` | SessionStart hook: inject knowledge (single-line JSON stdout) |
| `zb guard` | PreToolUse hook: guard rules (`deny` = exit 2) |
| `zb hint` | PostToolUse hook: inject relevant lesson on tool errors |
| `zb posttool` / `zb steer` / `zb hook-stop` | Other hook entry points (see `zb help`) |
| `zb rule` | Manage guard rules and path whitelists |
| `zb statusbar install\|check\|remove` | Inject / verify / remove the ZCode status bar |

### Service / UI

| Command | Purpose |
| --- | --- |
| `zb serve [--data D] [--port N] [--tools=a,b]` | MCP stdio + HTTP UI/API + scheduler in one process |
| `zb ui [--data D]` | Open the Web UI (starts a temporary serve if needed) |
| `zb analyze [--since D] [--until D] [--backfill]` | Usage aggregation, error clustering, session checks |
| `zb export-session <ref> [-o out.md] [--pdf]` | Export a session to Markdown / PDF |
| `zb ledger checkpoint\|resume` | Write / read a project continuation point |
| `zb trace ...` / `zb progress ...` | Requirement–test tracking / progress ledger |
| `zb opensync check\|sync\|push` | Secret scan + sync + push for a public repository |

Run `zb help <command>` for full flags.

---

## Architecture

```
ZCode session ──SessionStart/PreToolUse/PostToolUse──> zb hook entry points (inject/guard/hint/...)
ZCode MCP     ──stdio───────────────────────────────> zb serve ─┬─ MCP tools (query / exec / wait / batch ...)
                                                                ├─ HTTP UI & API (127.0.0.1:7900)
                                                                └─ scheduler (daily analyze + ops)
Browser       ──http://127.0.0.1:7900───────────────> zb ui

Data: zkb-index.db (summary + FTS + counters)  zkb-content.db (bodies)  changelog.jsonl (event log)
Writes: CLI/UI → PutEntry transaction (index + content → append changelog)
```

---

## Configuration

- Data root and port: CLI `--data` / `--port`; port file `~/.zcode/zb.port`; write token `~/.zcode/zb.token`.
- Scheduled ops tasks: `/review` page or `<data root>/ops/config.json` (both tasks off by default).
- Optional model (only for "apply suggestion" and semantic candidate review): configure in `/review`;
  write-only, never echoed. Without a key those paths are skipped automatically.
- Optional search keys (Exa / Tavily): `/review` → Search Keys; only a fingerprint is shown afterwards.

---

## Privacy

- All knowledge, lessons, usage and session data stay in your local data root; no telemetry, no cloud sync.
- Optional model calls happen only after you explicitly configure `base_url` and a key.
- `net_fetch` and search keys are opt-in.
- Repository `testdata/` contains only synthetic samples, no real user content.

---

## Development

```bash
go build ./...
go test ./...                  # offline tests, no real user environment needed
bash scripts/test.sh           # incremental (changed packages + reverse deps)
bash scripts/test.sh -a        # full run
gofmt -l . && go vet ./...
```

Layout:

```
cmd/zb/              CLI entry (subcommand dispatch)
internal/            35+ internal packages (parser/store/query/mcp/httpapi/guard/ops/statusbar/...)
internal/templates/assets/  built-in templates (go:embed: plan/probe/knowledge/memory)
testdata/            synthetic fixtures (not real data)
scripts/             build / deploy / init / test scripts (.sh + .cmd)
docs/                setup guide and feature docs
```

See [CONTRIBUTING.md](CONTRIBUTING.md) for code conventions.

---

## License

[MIT](LICENSE)
