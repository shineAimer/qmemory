# QMemory

> **Own Your Knowledge. Markdown as the Source of Truth, SQLite FTS5 as the Derived Index.**

[English](README.en.md) | **简体中文**

**QMemory** 是一个极简、本地优先（Local-first）、零厂商锁定的 AI 研发长期知识库。打包为**单个 Go 可执行文件**，内置 SQLite FTS5 全文检索引擎、项目级硬隔离 `stdio` MCP 服务、本地强脱敏提炼管线与零依赖离线 HTML 知识看板。

即使三年后更换任何 AI 模型或彻底停用本工具，沉淀下来的全部架构决策、排障根因与业务红线依然是普通目录下可直接阅读、可 Git 追踪、可用 Obsidian 打开的标准 Markdown 文件。

---

## 为什么选择 QMemory？

| 维度 | 传统云端记忆 / 向量数据库方案 | QMemory |
|---|---|---|
| **数据主权** | 锁死在云端或黑盒向量库中 | **100% 纯本地 Markdown 原件**，删掉 `index.sqlite` 随时毫秒重建 |
| **部署成本** | Docker + Embedding 模型 + 向量库 | **单 Go 二进制零外部服务**，冷启动毫秒级 |
| **Token 开销** | 全量注入或频繁大段召回 | **三层渐进式披露（L1/L2/L3）**，500 卡实测 L1 节省 **99.3%** |
| **隐私安全** | 原文直接发云端 | 落盘与外发前**本地强制脱敏** + 按进程 `cwd` 项目硬隔离 |
| **抗幻觉** | 易沉淀小模型臆造的“伪经验” | **原文引文词法强校验**（合成幻觉拦截 500/500）+ 强弱模型分级兜底 |

---

## 系统架构（三层渐进式披露）

```mermaid
flowchart LR
  H["AI 客户端会话结束\n(Claude / Codex / Cursor / Antigravity)"] -->|"Stop Hook (<20ms 异步派生)"| R["本地强脱敏\ningest.Redact"]
  R --> E["四问提炼 + 原文引文校验\n(主模型 flash / 异常与 supersede 升档 MergeModel)"]
  E -->|"失败自动入队"| Q["SQLite failed_hooks\n(qmemory retry 补跑)"]
  E -->|"原子写盘"| MD["Markdown 知识卡原件\n(cards/ + archive/ + INDEX.md)"]
  MD <-->|"双向同步 / FTS5"| DB["SQLite FTS5 派生索引\n(index.sqlite)"]
  MD -->|"L1 握手静态路标 (<500 tokens)"| MCP["按 CWD 硬隔离 stdio MCP"]
  DB -->|"L2 memory_search (BM25 按卡去重)"| MCP
  MD -->|"L3 memory_read (完整原件+演进链)"| MCP
```

---

## 核心特性

1. **Markdown 是唯一权威原件（Files as Truth）**
   - 知识卡采用 YAML Frontmatter + 结构化要点落盘；手工编辑、追加自定义章节或删除 `.md` 文件后自动双向同步，且模型 `refine` 不会覆盖人工新增章节。
2. **采集端本地强脱敏 + 按 `cwd` 硬隔离**
   - 落盘、遥测与发往提炼模型前均经 `ingest.Redact` 剥离 `<private>` 标签、密钥赋值、常见厂商 Token、数据库连接串、PEM 私钥与隐私字段。
   - `stdio` MCP 仅信任进程启动 `cwd`（或显式 `--cwd`）锁定的 `当前项目 + personal`，拒绝越权跨项目检索与符号链接逃逸。
3. **低成本“四问”提炼 + DeepSeek 强弱模型分级兜底**
   - 仅沉淀 **决策（`decision`）、排障根因（`bugfix`）、用户纠正（`correction`）、硬性规则（`rule`）**，常规小操作自动跳过。
   - **分级兜底（`QMEMORY_MERGE_MODEL`）**：日常 90% 会话走极低成本轻量模型（如 `deepseek-flash`）；首次遇到畸形 JSON 解析失败或高风险 `supersede` 规则替代时，自动升档调用 `QMEMORY_MERGE_MODEL`（如 `deepseek/deepseek-v4-pro` 或 `deepseek-chat`）兜底/复核；网络异常自动进入 `failed_hooks` 队列，可用 `qmemory retry` 零丢失补跑。
4. **中文友好的 FTS5 检索、任务主动召回与生命周期治理**
   - 支持中英文混合分词、下划线/驼峰标识符变体联合索引（如查 `storedcard` 命中 `stored_card`）、常见错误词别名与 SQL 窗口函数按卡去重。
   - **任务感知主动召回（`qmemory recall`）**：支持 CLI 与 `UserPromptSubmit` 钩子模式（无锁只读毫秒级返回，闲聊自动静音），按项目权重、成熟度与类型重排输出 Top 3–5 条精简记忆；L1 `INDEX.md` 按成熟度（`verified > implemented > confirmed > discussed`）优先展示，防止未验证草稿挤占核心红线。
   - **长会话增量提炼与双端扫描（`qmemory scan`）**：按 `last_turn_count` 水位线仅提炼新增轮次、自动抑制无实质变化的重复 `refine`（含数字与极性词校验防误吞）；支持 WSL + Windows Codex 增量会话扫描与子代理过滤，`qmemory report` 分客户端/分项目展示命中率与健康体检（含重复 ID 检测）。
   - 内置 `qmemory gc`（默认只读预览，支持按精确 ID 晋升或可逆隔离超期草稿）与 `qmemory report --html`（单文件零外链离线知识看板）。

---

## 可复现离线 Benchmark

以下数据基于 500 张合成中英文混合知识卡在本地离线实测（字节压缩比、估算 Token 节省比与引文拦截率为确定性结果；延迟类指标为参考实测，会因机器与系统负载而异；检索包含同步检查，L1 重建包含磁盘扫描与原子写入）：

| 实测指标 | 结果 |
|---|---:|
| 500 卡 FTS5 检索耗时（`BenchmarkSearch500Cards`） | **1.93 ms/op** |
| 500 卡检索延迟 P50 / P99 | **1.85 ms / 2.29 ms** |
| L1 静态路标体积（`INDEX.md` vs 500 卡全量原文） | **2,049 B vs 294,600 B（节省 99.30%）** |
| L1 估算 Token 节省比 | **99.31%** |
| 合成幻觉引文拦截率（`VerifyQuote`） | **500 / 500（100%）** |
| 真实原文对照通过率（`VerifyQuote`） | **500 / 500（100%）** |

一键本地复现：

```bash
go test -tags sqlite_fts5 -run TestBenchmarkMetricsSummary -v ./internal/store
go test -tags sqlite_fts5 -bench=. -benchmem ./internal/store
go test -tags sqlite_fts5 -run TestABEvalSummary -v ./internal/eval
```

### 离线 A/B 对照实测（120 张现行卡 + 5 张废止旧卡 / 15 场景）

| 方案 | 目标覆盖率 | MRR@5 | 废止旧卡误召回率 | 平均字节 | 平均估算 Token | Token 节省比 |
|---|---:|---:|---:|---:|---:|---:|
| A. 无记忆基线 | 0% | — | 0% | 0 | 0 | 100% |
| B. 全量注入上下文 | 100% | — | 100% | 57,475 | 16,394 | 0% |
| **C. QMemory（L1+L2+L3）** | **100% (Recall@5)** | **0.9667** | **0%** | **5,150** | **1,429** | **91.29%** |

---

## 快速上手（30 秒接入 / 零配置体验 Demo）

需 Go 1.24+ 与 C 编译器（静态编译内置 SQLite FTS5）：

```bash
# 一键从源码编译并安装到 ~/.local/bin/qmemory
./scripts/install.sh

# 零配置体验内置合成示例知识库（不写入示例仓目录，建议复制到临时目录后体验交互 UI）
tmp_demo=$(mktemp -d) && cp -r examples/demo-vault "$tmp_demo/vault"
qmemory ui --vault "$tmp_demo/vault"

# 1. 自动探测本机 Claude Code / Codex / Cursor 客户端（默认只读预览）
qmemory init

# 2. 确认无误后一键写入（自动先生成 .qmemory.bak 备份，严格幂等）
qmemory init --apply
```

---

## 环境变量与本地配置文件

优先级：`QMEMORY_LLM_*` 环境变量 > `~/.local/share/qmemory/config.json`（可用 `QMEMORY_CONFIG` 指定路径）> 云厂商标准环境变量（`DEEPSEEK_API_KEY` / `OPENAI_API_KEY` / `ANTHROPIC_API_KEY`）。

| 变量名 | 说明 | 默认值 |
|---|---|---|
| `QMEMORY_HOME` | 知识库存储根目录 | `~/.local/share/qmemory/vault` |
| `QMEMORY_CONFIG` | 本地 JSON 配置文件路径 | `~/.local/share/qmemory/config.json` |
| `DEEPSEEK_API_KEY` | DeepSeek 官方 OpenAI 兼容 API Key（自动走 `https://api.deepseek.com/v1`） | 空 |
| `OPENAI_API_KEY` | OpenAI 官方 API Key（自动走 `https://api.openai.com/v1`） | 空 |
| `ANTHROPIC_API_KEY` | Anthropic 官方 API Key（自动走 `https://api.anthropic.com`） | 空 |
| `QMEMORY_LLM_PROTOCOL` | 自定义提炼接口协议：`openai` 或 `anthropic` | 自动识别 |
| `QMEMORY_LLM_BASE_URL` | 自定义 OpenAI / Anthropic 兼容网关地址 | 空 |
| `QMEMORY_LLM_API_KEY` | 自定义网关凭证 | 空 |
| `QMEMORY_LLM_MODEL` | 日常低成本主提炼模型 | 按厂商自动选择 |
| `QMEMORY_MERGE_MODEL` | 强模型兜底（仅在畸形 JSON 解析失败或 `supersede` 替代复核时自动升档） | 空（单模型模式） |
| `QMEMORY_IGNORE_DIRS` | 额外忽略的临时目录名（逗号分隔，支持末尾 `*` 前缀通配） | 空 |

`~/.local/share/qmemory/config.json` 示例（可选，用于持久化本地网关与忽略目录）：

```json
{
  "llm_protocol": "openai",
  "llm_base_url": "https://api.deepseek.com/v1",
  "llm_model": "deepseek-chat",
  "merge_model": "deepseek-reasoner",
  "ignore_dirs": ["scratch-eval-*", "sandbox-tmp"]
}
```

---

## 常用命令

```bash
# 1. 一键探测/接入本机 AI 客户端（默认只读预览，加 --apply 备份后写入）
qmemory init
qmemory init --apply --client claude,codex,cursor

# 2. 只读盘点本机存量历史会话、按时间正序回填或增量扫描 Codex 会话
qmemory backfill --dry-run
qmemory backfill --project acme-app --limit 30
qmemory scan --source codex --since 24h --min-age 45s --dry-run
qmemory scan --source codex --since 24h --min-age 45s

# 3. 重放因网关超时或模型异常暂存的失败 Hook 会话
qmemory retry --dry-run
qmemory retry --project acme-app --limit 20

# 4. 卡片生命周期治理（只读预览超期草稿与进度流水账、晋升、隔离或跨项目迁卡）
qmemory gc
qmemory gc --promote <CARD_ID> --maturity confirmed
qmemory gc --quarantine <CARD_ID>
qmemory move <CARD_ID> --to <target-project>

# 5. 手工编辑或删除 Markdown 文件后同步/重建 FTS5 索引与 INDEX.md
qmemory sync
qmemory sync --rebuild

# 6. 在指定工作目录权限范围内检索、按任务意图主动召回与读取知识卡
qmemory search --cwd /workspace/acme-app "支付规则"
qmemory recall --cwd /workspace/acme-app "排查支付退款权限与冻结逻辑"
qmemory read --cwd /workspace/acme-app --history <CARD_ID>

# 7. 查看知识库统计、健康体检、修复自引用断链、离线 HTML 看板或本地交互 UI
qmemory status
qmemory report --days 7
qmemory doctor --fix-links
qmemory report --days 7 --cwd /workspace/acme-app --json
qmemory report --days 7 --html --out /tmp/qmemory-dashboard.html
qmemory ui --addr 127.0.0.1:8787

# 8. 启动按 CWD 硬隔离的 stdio MCP 服务（可选 --client 标记客户端来源）
qmemory mcp --client codex-wsl
```

### Windows 桌面客户端跨端共享 WSL 知识库示例（`config.toml`）

```toml
[mcp_servers.qmemory]
command = 'C:\Windows\System32\wsl.exe'
args = ["-d", "Ubuntu-24.04", "--", "/home/<wsl-user>/.local/bin/qmemory", "mcp", "--client", "codex-win"]
startup_timeout_sec = 30
```

> 自动将 Windows 盘符路径（`C:\...` -> `/mnt/c/...`）与 WSL UNC 工作区路径（`\\wsl.localhost\<distro>\...`）归一转换为 WSL 本地路径，与 WSL 内终端会话实时双向读写共享同一套 Markdown 原件与 SQLite 索引。

## License

[MIT](LICENSE)
