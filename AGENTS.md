# AGENTS.md

- 本项目为本地极简 AI 知识库 `qmemory`（Go 1.24 + SQLite FTS5）。
- 工具链统一复用全局 `mise` 管理的 `go`，禁止在仓库内私下下载工具链或依赖缓存。
- 所有构建与测试命令必须带 `-tags sqlite_fts5`：
  - 测试：`go test -tags sqlite_fts5 -race ./...`
  - 构建：`go build -tags sqlite_fts5 -o bin/qmemory ./cmd/qmemory`
- 安全红线：
  - `internal/mcp` 必须仅信任进程启动 `cwd`（或管理员显式 `--cwd` 参数）解析出的项目范围，严禁允许 MCP 工具调用参数覆盖或扩大项目权限边界。
  - 任何文本在落盘或发往外部提炼模型前必须先经过 `ingest.Redact`。
