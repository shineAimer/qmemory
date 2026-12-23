# QMemory

> **Own Your Knowledge. Markdown as the Source of Truth, SQLite FTS5 as the Derived Index.**

**English** | [简体中文](README.md)

**QMemory** is a minimalist, local-first, zero-vendor-lock-in long-term memory engine for AI coding workflows. Compiled into a **single Go binary**, it bundles an embedded SQLite FTS5 full-text search index, a CWD-jailed `stdio` MCP server, local-first secret redaction, automatic Stop-hook distillation, and a zero-dependency offline HTML knowledge dashboard.

Even if you switch AI models or stop using QMemory three years from now, every architectural decision, root-cause bugfix, and engineering rule remains plain Markdown files you can browse in Obsidian, grep in your terminal, or version in Git.

---

## Why QMemory?

| Dimension | Cloud Memory / Vector DB Stacks | QMemory |
|---|---|---|
| **Data Ownership** | Locked inside hosted APIs or opaque vectors | **100% plain local Markdown**; delete `index.sqlite` and rebuild in milliseconds |
| **Deployment** | Docker + embedding servers + vector DB | **Single Go binary**, zero background daemons |
| **Token Efficiency** | Full context dumps or noisy RAG chunks | **L1 / L2 / L3 progressive disclosure** — **99.3% L1 reduction** on 500 cards |
| **Security & Isolation** | Raw transcripts shipped to cloud | **Mandatory local redaction** before disk/LLM + hard CWD project isolation |
| **Hallucination Guard** | Small models invent fake rules | **Verbatim quote lexical verification** (500/500 synthetic hallucinations blocked) + tiered model escalation |

---

## Architecture (3-Tier Progressive Disclosure)

```mermaid
flowchart LR
  H["AI Coding Session Ends\n(Claude Code / Codex / Cursor / Antigravity)"] -->|"Stop Hook (<20ms async detach)"| R["Local Redaction\ningest.Redact"]
  R --> E["4-Question Distillation + Verbatim Quote Check\n(Fast primary model -> optional MergeModel escalation)"]
  E -->|"Retryable failure"| Q["SQLite failed_hooks\n(qmemory retry)"]
  E -->|"Atomic write"| MD["Plain Markdown Cards\n(cards/ + archive/ + INDEX.md)"]
  MD <-->|"Two-way sync"| DB["Embedded SQLite FTS5\n(index.sqlite)"]
  MD -->|"L1 Handshake Landmark (<500 tokens)"| MCP["CWD-Jailed stdio MCP"]
  DB -->|"L2 memory_search (BM25 per-card dedup)"| MCP
  MD -->|"L3 memory_read (Full Markdown + history)"| MCP
```

---

## Key Features

1. **Markdown as Source of Truth**
   - Cards are stored as readable YAML frontmatter + structured Markdown sections. Hand-editing, appending custom sections, or removing files syncs automatically; future LLM `refine` passes preserve human-added sections.
2. **Local-First Redaction & Hard CWD Project Jail**
   - Every text payload passes through `ingest.Redact` before persistence, telemetry logging, or outbound LLM extraction (stripping `<private>` blocks, key assignments, common vendor tokens, DB URIs, PEM keys, and PII).
   - The `stdio` MCP server locks scope to the process startup `cwd` (`<project> + personal`) and rejects cross-project reads or symlink escapes.
3. **4-Question Distillation + Tiered Model Escalation (`QMEMORY_MERGE_MODEL`)**
   - Captures only durable engineering knowledge (`decision`, `bugfix`, `correction`, `rule`) and skips routine chores.
   - Run 90% of sessions on an ultra-cheap fast model (e.g., `deepseek-flash`). When `QMEMORY_MERGE_MODEL` is set, malformed JSON outputs or high-risk `supersede` rule replacements automatically escalate to the stronger model; transient gateway failures land in `failed_hooks` for zero-loss replay via `qmemory retry`.
4. **Code-Aware FTS5 Search, Prompt-Aware Recall, Incremental Distillation & Lifecycle GC**
   - Handles mixed CJK/English queries, snake_case/camelCase identifier variants (`storedcard` matches `stored_card`), error-code aliases, and SQL window-function per-card deduplication.
   - **Prompt-Aware Recall (`qmemory recall`)**: Lock-free read-only Top 3–5 task matching for CLI and `UserPromptSubmit` hooks (silent on casual chat, maturity/type/project re-ranked), paired with maturity-first L1 `INDEX.md` sorting (`verified > implemented > confirmed > discussed`).
   - **Incremental Watermark & Dual-Host Codex Scan (`qmemory scan`)**: Tracks per-session turn watermarks to distill only new turns, suppresses no-op `refine` churn (guarding numeric and polarity flips), filters Codex subagent rollouts, scans both WSL and Windows Codex sessions idempotently, and breaks down telemetry by client in `qmemory report`.
   - Includes `qmemory gc` (read-only plan by default; explicit `--promote` or reversible `--quarantine` by exact card ID) and `qmemory report --html` (self-contained offline HTML dashboard with evolution chains and live filtering).

---

## Reproducible Offline Benchmarks

Measured locally on 500 synthetic bilingual (English + CJK) cards (size/token savings and quote verification rates are deterministic; latency numbers are reference measurements that vary by machine and load; search includes sync check; L1 rebuild includes disk scan and atomic write):

| Benchmark Metric | Result |
|---|---:|
| 500-card FTS5 search (`BenchmarkSearch500Cards`) | **1.93 ms/op** |
| Search latency P50 / P99 | **1.85 ms / 2.29 ms** |
| L1 `INDEX.md` vs full 500-card corpus | **2,049 B vs 294,600 B (99.30% saved)** |
| Estimated L1 token savings | **99.31%** |
| Synthetic hallucinated quote rejection (`VerifyQuote`) | **500 / 500 (100%)** |
| Verbatim ground-truth quote acceptance (`VerifyQuote`) | **500 / 500 (100%)** |

Reproduce locally:

```bash
go test -tags sqlite_fts5 -run TestBenchmarkMetricsSummary -v ./internal/store
go test -tags sqlite_fts5 -bench=. -benchmem ./internal/store
go test -tags sqlite_fts5 -run TestABEvalSummary -v ./internal/eval
```

### Offline A/B Evaluation (120 Active + 5 Superseded Cards / 15 Queries)

| Strategy | Target Coverage | MRR@5 | Stale Rule Leakage | Avg Bytes | Avg Est. Tokens | Token Savings |
|---|---:|---:|---:|---:|---:|---:|
| A. No Memory | 0% | — | 0% | 0 | 0 | 100% |
| B. Full Context Dump | 100% | — | 100% | 57,475 | 16,394 | 0% |
| **C. QMemory (L1+L2+L3)** | **100% (Recall@5)** | **0.9667** | **0%** | **5,150** | **1,429** | **91.29%** |

---

## Quick Start & Zero-Setup Demo

Requires Go 1.24+ and a C compiler (for embedded SQLite FTS5):

```bash
# Build & install to ~/.local/bin/qmemory
./scripts/install.sh

# Try the interactive Web UI on a temporary copy of the synthetic demo vault
tmp_demo=$(mktemp -d) && cp -r examples/demo-vault "$tmp_demo/vault"
qmemory ui --vault "$tmp_demo/vault"

# 1. Detect installed AI clients (Claude Code / Codex / Cursor) in read-only dry-run mode
qmemory init

# 2. Apply idempotently (creates .qmemory.bak backups before modifying existing files)
qmemory init --apply
```

---

## Configuration (Env Vars & `config.json`)

Precedence: `QMEMORY_LLM_*` environment variables > `~/.local/share/qmemory/config.json` (or `QMEMORY_CONFIG`) > provider API key env vars (`DEEPSEEK_API_KEY` / `OPENAI_API_KEY` / `ANTHROPIC_API_KEY`).

| Variable | Description | Default |
|---|---|---|
| `QMEMORY_HOME` | Vault root directory | `~/.local/share/qmemory/vault` |
| `QMEMORY_CONFIG` | Local JSON config path | `~/.local/share/qmemory/config.json` |
| `DEEPSEEK_API_KEY` | Official DeepSeek API key (`https://api.deepseek.com/v1`) | empty |
| `OPENAI_API_KEY` | Official OpenAI API key (`https://api.openai.com/v1`) | empty |
| `ANTHROPIC_API_KEY` | Official Anthropic API key (`https://api.anthropic.com`) | empty |
| `QMEMORY_LLM_PROTOCOL` | Extraction API protocol: `openai` or `anthropic` | auto-detected |
| `QMEMORY_LLM_BASE_URL` | Custom OpenAI / Anthropic-compatible endpoint | empty |
| `QMEMORY_LLM_API_KEY` | Custom endpoint API key | empty |
| `QMEMORY_LLM_MODEL` | Primary fast distillation model | provider default |
| `QMEMORY_MERGE_MODEL` | Optional stronger fallback model (auto-escalated on malformed JSON or `supersede` review) | empty |
| `QMEMORY_IGNORE_DIRS` | Extra directory names to skip (comma-separated, supports trailing `*` prefix match) | empty |

---

## CLI Reference

```bash
qmemory init     [--client all|claude|codex|cursor] [--apply] [--bin <path>] [--json]
qmemory ui       [--addr 127.0.0.1:8787] [--days 7] [--stale-days 14] [--vault <dir>]
qmemory backfill [--project <slug>] [--limit <n>] [--file <jsonl>] [--dry-run]
qmemory scan     [--source codex|claude|antigravity|all] [--since 24h] [--min-age 45s] [--limit <n>] [--dry-run] [--vault <dir>]
qmemory retry    [--project <slug>] [--limit <n>] [--dry-run] [--vault <dir>]
qmemory gc       [--project <slug>] [--stale-days 14] [--promote <id> --maturity confirmed | --quarantine <id>] [--json]
qmemory move     <card-id> --to <project> [--json] [--vault <dir>]
qmemory search   [--cwd <dir>] [--limit <n>] [--archived] <query>
qmemory recall   [--hook] [--cwd <dir>] [--client <name>] [--limit 3] [--max-runes 520] [--json] [prompt...]
qmemory read     [--cwd <dir>] [--history] <card-id>
qmemory sync     [--rebuild] [--vault <dir>]
qmemory status   [--vault <dir>]
qmemory report   [--days 7] [--stale-days 14] [--cwd <dir>] [--fix-links] [--json | --html] [--out <file>]
qmemory mcp      [--cwd <dir>] [--client <name>] [--vault <dir>]
```

## License

[MIT](LICENSE)
