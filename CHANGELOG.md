# Changelog

All notable changes to **QMemory** are documented in this file.

## [1.0.0] - 2026-12-19

First open-source production-ready release of QMemory — a single-binary, local-first Markdown + SQLite FTS5 long-term knowledge base and MCP server.

### Added
- **Local-First Markdown Vault & Derived FTS5 Index (`v0.1`–`v0.2`)**:
  - Plain Markdown knowledge cards with YAML frontmatter, bidirectional two-way sync (`qmemory sync`), and instant index rebuild (`--rebuild`).
  - Hard CWD-jailed `stdio` MCP server (`memory_search`, `memory_read`, `memory_record`) with lockless L1 `INDEX.md` handshake landmark injection.
  - Mandatory local redaction (`ingest.Redact`) before disk persistence, telemetry logging, or outbound LLM calls.
  - Async non-blocking Stop Hook (`qmemory hook --async`) with trailing-edge debounce and cross-host Windows/WSL path translation.
  - Historical transcript backfill (`qmemory backfill`) for Codex, Claude Code, and Antigravity.
- **Resilience & Observability (`v0.3`)**:
  - Classified LLM retry (429/5xx/EOF/transient network errors) and tolerant JSON extraction/repair.
  - Persistent SQLite `failed_hooks` queue with `qmemory retry` zero-loss replay.
  - Unified `SessionDigest` across real-time Hook and historical Backfill; atomic flock marker coalescing; full-field telemetry redaction and enhanced `qmemory report` metrics.
- **Search Recall, Card Lifecycle GC & Offline Dashboard (`v0.4`)**:
  - Code-aware FTS5 tokenizer (snake_case/camelCase joined variants, error aliases) with versioned auto-rebuild and SQL `ROW_NUMBER()` per-card deduplication.
  - `qmemory gc` read-only governance plan with explicit ID-based `--promote` and reversible `--quarantine`.
  - Self-contained, zero-dependency offline HTML knowledge dashboard (`qmemory report --html`).
- **Open-Source Packaging & Tiered Model Escalation (`v0.5`)**:
  - `QMEMORY_MERGE_MODEL` escalation for malformed JSON recovery and independent `supersede` rule review.
  - `qmemory init` read-only dry-run and idempotent `.qmemory.bak`-backed client setup for Claude Code, Codex, and Cursor.
  - Reproducible offline 500-card benchmark suite, bilingual `README.md` / `README.en.md`, and GitHub Actions CI & Release workflows.
- **Signal-Over-Noise Distillation & Incremental Sync (`v0.6`)**:
  - Progress-chatter noise filtering in both extraction and `qmemory gc`, plus cross-`topic_key` conflict superseding via `supersedes_id`.
  - Scoped per-project incremental sync on card mutations (`UpsertCard` / `PromoteCard` / `QuarantineCard`).
- **Generic OSS Configuration & Maintenance Tools (`v0.7`)**:
  - Local `config.json` support (`~/.local/share/qmemory/config.json`) plus standard `DEEPSEEK_API_KEY` / `OPENAI_API_KEY` / `ANTHROPIC_API_KEY` auto-detection and configurable `QMEMORY_IGNORE_DIRS`.
  - `qmemory move <card-id> --to <project>` cross-project card migration and `qmemory doctor --fix-links` bidirectional self-link repair.
- **Interactive Local Web UI (`v0.8`)**:
  - `qmemory ui` loopback-only interactive dashboard with DNS-rebinding Host validation, constant-time CSRF token protection, same-origin enforcement, full Markdown/history drawer, and one-click promote/move/quarantine/fix-links actions.
- **Demo Vault, Reproducible A/B Evaluation & Installer (`v1.0.0`)**:
  - Zero-setup synthetic `examples/demo-vault/` for immediate UI/GC exploration.
  - Offline reproducible A/B evaluation suite (`internal/eval`) measuring recall, stale-rule exclusion, and token reduction.
  - Cross-platform source/release installer script (`scripts/install.sh`).
