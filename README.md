# QMemory

> **Own Your Knowledge. Markdown as the Source of Truth, SQLite FTS5 as the Derived Index.**

**QMemory** 是一个极简、本地优先（Local-first）、零厂商锁定的 AI 研发长期知识库。打包为单个 Go 可执行文件，内置 SQLite FTS5 全文检索引擎与项目级硬隔离 `stdio` MCP 服务。

即使三年后更换任何 AI 模型或彻底停用本工具，沉淀下来的全部决策、排障经验与业务规则依然是普通目录下可直接阅读、可 Git 追踪、可用 Obsidian 打开的标准 Markdown 文件。

---

## 核心特性

1. **Markdown 是唯一权威原件（Files as Truth）**
   - 知识卡采用半结构化 YAML Frontmatter + 要点列表落盘，任何时候删掉 `index.sqlite` 均可从 Markdown 原件毫秒级重建索引。
   - **人机双向同步**：用编辑器手改 `.md`、追加自定义章节或直接 `rm` 删除废卡，检索或 `qmemory sync` 时自动同步更新索引，且后续模型 `refine` 不会覆盖人工新增章节。
2. **采集端本地强脱敏优先**
   - 在落盘与发往提炼模型前，先在本地剥离 `<private>` 标签、密钥赋值（`apiKey` / `SECRET` / `TOKEN` / `PASSWORD`）、常见厂商密钥（`sk-` / `AIza` / `ghp_` / `AKIA` / JWT）、数据库连接串、PEM 私钥块、手机号与身份证号。
3. **低成本“四问”提炼 + 原文引文词法强校验**
   - 默认对接高性价比轻量模型（如 `deepseek-flash`），仅在会话存在 **重要决定及原因（`decision`）、故障根因与解法（`bugfix`）、用户纠正（`correction`）、硬性规则（`rule`）** 时落卡，常规小操作自动跳过。
   - 强制校验对话原文引文（`VerifyQuote`）阻断小模型幻觉造卡，并严格区分状态成熟度（`discussed | confirmed | implemented | verified`）。
   - 规则变更（`supersede`）时旧 Markdown 原件一字不改移入 `archive/`（标记 `status: superseded`），保留完整决策演进链。
4. **跨端历史存量回填（`qmemory backfill`）**
   - 支持一次性扫描 Codex（Linux / WSL / Windows）、Antigravity（Gemini）、Claude Code 历史 JSONL 会话，自动归一 Windows UNC 与 Git `.worktrees` 路径、过滤委派子任务重复记录，并严格按时间正序回放演进。
5. **按进程 `cwd` 硬隔离 + 三层渐进式披露**
   - **L1（`< 500 Token` 静态路标）**：每项目自动维护精简 `INDEX.md`（核心红线 + 活跃卡片清单），并在 MCP `initialize` 握手指令中自动下发当前项目的路标（零额外工具调用，常驻命中模型缓存）；
   - **L2（`memory_search`）**：返回 BM25 命中摘要与近期未提炼会话简报；
   - **L3（`memory_read`）**：按卡片 ID 拉取完整 Markdown 原件（可选展开 `supersedes` 历史旧版）；
   - `stdio` MCP 服务按启动进程 `cwd` 锁定 `当前项目 + personal`，拒绝跨项目查询、越权 ID 读取及软链逃逸。
6. **毫秒级异步无阻塞 `Stop` Hook（`qmemory hook --async`）**
   - 收到客户端会话结束事件后立即派生独立后台进程完成脱敏提炼（自动跳过中途暂停与子智能体会话），前台 `< 20ms` 返回 `{}`，零交互卡顿。

---

## 构建与安装

需 Go 1.24+ 与 C 编译器（用于静态编译内置 SQLite FTS5）：

```bash
go test -tags sqlite_fts5 -race ./...
go build -tags sqlite_fts5 -o bin/qmemory ./cmd/qmemory
install -m 0755 bin/qmemory ~/.local/bin/qmemory
```

---

## 环境变量配置

| 变量名 | 说明 | 默认值 |
|---|---|---|
| `QMEMORY_HOME` | 知识库存储根目录 | `~/.local/share/qmemory/vault` |
| `DEEPSEEK_API_KEY` | DeepSeek 官方 OpenAI 兼容 API Key（设置后自动走 `https://api.deepseek.com/v1`） | 空 |
| `QMEMORY_LLM_PROTOCOL` | 提炼接口协议：`openai` 或 `anthropic` | 自动识别 |
| `QMEMORY_LLM_BASE_URL` | 自定义 OpenAI / Anthropic 兼容网关地址 | `http://127.0.0.1:3425` |
| `QMEMORY_LLM_API_KEY` | 自定义网关凭证 | 空 |
| `QMEMORY_LLM_MODEL` | 提炼模型名称 | `deepseek/deepseek-flash` |

---

## 常用命令

```bash
# 1. 只读盘点本机存量历史会话与项目分布（不调大模型）
qmemory backfill --dry-run

# 2. 按时间正序回填指定项目的历史会话
qmemory backfill --project acme-app --limit 30

# 3. 手工编辑或删除 Markdown 文件后同步/重建 FTS5 索引与 INDEX.md
qmemory sync
qmemory sync --rebuild

# 4. 在指定工作目录权限范围内检索与读取知识卡
qmemory search --cwd /workspace/acme-app "支付规则"
qmemory read --cwd /workspace/acme-app --history <CARD_ID>

# 5. 重放因网关超时或模型异常暂存的失败 Hook 会话
qmemory retry --dry-run
qmemory retry --project acme-app --limit 20

# 6. 卡片生命周期治理（默认只读预览，支持按 ID 晋升或可逆隔离超期草稿）
qmemory gc
qmemory gc --promote <CARD_ID> --maturity confirmed
qmemory gc --quarantine <CARD_ID>

# 7. 查看知识库全局统计、健康体检报告与零依赖离线 HTML 知识看板
qmemory status
qmemory report --days 7
qmemory report --days 7 --cwd /workspace/acme-app --json
qmemory report --days 7 --html --out /tmp/qmemory-dashboard.html

# 8. 启动按 CWD 硬隔离的 stdio MCP 服务
qmemory mcp
```

### MCP 客户端接入示例

**Linux / macOS / WSL 本地接入：**

```json
{
  "mcpServers": {
    "qmemory": {
      "command": "qmemory",
      "args": ["mcp"]
    }
  }
}
```

**Windows 桌面客户端（如 Codex Desktop）跨端共享 WSL 知识库（`config.toml`）：**

```toml
[mcp_servers.qmemory]
command = 'C:\Windows\System32\wsl.exe'
args = ["-d", "Ubuntu-24.04", "--", "/home/<wsl-user>/.local/bin/qmemory", "mcp"]
startup_timeout_sec = 30
```

> 自动将 Windows 盘符路径（`C:\...` -> `/mnt/c/...`）与 WSL UNC 工作区路径（`\\wsl.localhost\<distro>\...`）归一转换为 WSL 本地路径，与 WSL 内终端会话实时双向读写共享同一套 Markdown 原件与 SQLite 索引。

## License

[MIT](LICENSE)
