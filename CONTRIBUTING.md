# Contributing to QMemory

Thank you for your interest in contributing to **QMemory**!

## Core Design Principles

1. **Markdown is the Source of Truth**: `index.sqlite` is strictly a derived cache that must always be rebuildable from plain `.md` files.
2. **Single Go Binary, Local-First**: Keep external runtime dependencies at zero. No mandatory cloud services, vector databases, or Docker containers.
3. **Security Redlines**:
   - `internal/mcp` must only trust the startup process `cwd` (or explicit `--cwd` flag). Tool arguments must never widen project scope.
   - Any text persisted to disk, logged to telemetry, or sent to an external LLM must pass through `ingest.Redact`.
4. **Signal Over Noise**: Prefer skipping routine progress chatter over bloating `INDEX.md`.

## Development Commands

Requires Go 1.24+ and a C compiler for embedded SQLite FTS5:

```bash
# Vet
go vet -tags sqlite_fts5 ./...

# Full test suite with race detector
go test -tags sqlite_fts5 -race -count=1 ./...

# Reproducible offline benchmarks
go test -tags sqlite_fts5 -run TestBenchmarkMetricsSummary -v ./internal/store
go test -tags sqlite_fts5 -bench=. -benchmem ./internal/store

# Build binary
go build -tags sqlite_fts5 -o bin/qmemory ./cmd/qmemory
```

## Pull Request Checklist

- All tests pass with `-tags sqlite_fts5 -race`.
- New behavior includes regression tests (especially redaction, concurrency, and scope isolation).
- Keep `README.md` and `README.en.md` in sync when adding CLI commands or flags.
- Never commit personal vault data, transcripts, or compiled binaries.
