// Package eval_test compares deterministic retrieval and context sizes offline.
// No model is called. These measurements say nothing about answer accuracy.
package eval_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"qmemory/internal/ingest"
	"qmemory/internal/mcp"
	"qmemory/internal/store"
)

const project = "acme-payments"

// Each question has one independently specified relevant card. The first five
// ask about policies whose old versions compete for the same search terms.
var queries = []struct{ question, want string }{
	{"支付超时重试还能换 idempotencyKey 吗？", "checkout-retry"},
	{"退款额度计算还要扣除 pending 吗？", "refund-cap"},
	{"库存预留过期后 stock_reserve 可以续期多久", "inventory-expiry"},
	{"Webhook 重放去重还按订单号吗", "webhook-dedup"},
	{"结算日切 cutoffTime 现在按哪个时区？", "settlement-day"},
	{"订单版本冲突 HTTP 409 如何恢复", "orders-version"},
	{"ledgerEntry 为什么冲正之后余额翻倍", "ledger-sign"},
	{"ETIMEDOUT fetching invoice PDF", "invoice-timeout"},
	{"导出文件报 unexpectedEOF 怎么排查", "export-truncated"},
	{"缓存刷新后仍然读到旧价格", "pricing-cache"},
	{"对账单翻页漏掉相同时间的记录", "settlement-cursor"},
	{"Why did refundAmount lose a cent?", "refund-rounding"},
	{"库存归还重复消费了 cancel_event", "inventory-cancel"},
	{"支付回调乱序，成功变成处理中", "webhook-order"},
	{"发票作废后能否重用 invoice_no", "invoice-number"},
}

// Twenty critical rules and root causes. Prior versions are separate archived
// documents, not extra current answers or artificial duplicates.
var critical = []struct {
	id                               string
	kind                             store.CardType
	title, conclusion, reason, prior string
}{
	{"checkout-retry", store.TypeRule, "支付重试与 idempotency_key", "超时先查单，结果未知时沿用原键重发相同请求。", "响应丢失时扣款可能已经提交。", "支付超时重试时换一个新键，最多一次。"},
	{"refund-cap", store.TypeRule, "退款额度与 pending 状态", "可退金额要扣除成功和处理中的退款。", "并发受理的申请也会占用额度。", "退款额度只扣除成功部分，忽略 pending。"},
	{"inventory-expiry", store.TypeRule, "库存预留 stockReserve 到期策略", "过期不允许续期，必须重新预留。", "原库存已释放给其他订单。", "库存预留过期后可续期十分钟。"},
	{"webhook-dedup", store.TypeRule, "Webhook 重放去重", "按事件编号去重，同一订单可以有多个事件。", "扣款与退款的回调共享订单号。", "按订单号去重，同一订单只接收一条回调。"},
	{"settlement-day", store.TypeRule, "结算日切 cutoff_time", "日切按 UTC 零点执行，并在报表上标注时区。", "跨时区清算需要稳定的日界线。", "按商户所在时区的零点日切。"},
	{"orders-version", store.TypeBugfix, "订单更新返回 conflict", "刷新版本再提交一次，冲突未消除时交给人工处理。", "编辑器复用了旧版本号，乐观锁拒绝写入。", ""},
	{"ledger-sign", store.TypeBugfix, "冲正后的 ledger_entry 余额翻倍", "反向分录只在记账层取反一次。", "调用方和记账层同时对金额取负导致同向入账。", ""},
	{"invoice-timeout", store.TypeBugfix, "Invoice PDF download timeout", "Release the render slot before waiting on storage.", "All render workers held a slot while waiting for a download.", ""},
	{"export-truncated", store.TypeBugfix, "对账导出文件 EOF 截断", "关闭压缩流后再原子发布文件。", "读取方提前打开了尚未写完尾部的文件。", ""},
	{"pricing-cache", store.TypeBugfix, "价格缓存刷新读到旧值", "事务提交后再清除价格缓存。", "提交前失效使并发读重新填入旧价格。", ""},
	{"settlement-cursor", store.TypeBugfix, "对账单翻页漏行", "游标包含时间与分录编号，按两个字段排序。", "仅比较时间会跳过相同时间戳的下一条记录。", ""},
	{"refund-rounding", store.TypeBugfix, "Partial refund_amount rounding", "Allocate the remaining cent to the last line.", "Rounding each item independently lost a cent on split refunds.", ""},
	{"inventory-cancel", store.TypeBugfix, "重复取消事件 cancelEvent 导致库存归还两次", "仅在预留转为已取消时释放库存。", "消费者重启后又处理了最后一条取消消息。", ""},
	{"webhook-order", store.TypeBugfix, "支付回调乱序导致状态回退", "成功后忽略迟到的处理中事件。", "按到达顺序覆盖状态让终态回到了处理中。", ""},
	{"invoice-number", store.TypeRule, "发票号码 invoiceNo 永不复用", "发票作废后保留原号码，重开须分配新号码。", "历史附件仍引用原编号。", ""},
	{"checkout-conflict", store.TypeRule, "支付请求 HTTP 409", "同键不同金额必须拒绝，不可自动重试。", "请求内容冲突可能来自重复使用购物车。", ""},
	{"orders-cancel", store.TypeRule, "订单取消与支付成功竞态", "已支付的订单走退款流程，不能直接取消。", "取消不会撤销已提交的扣款。", ""},
	{"ledger-currency", store.TypeRule, "多币种余额隔离", "按币种分别汇总整数金额，禁止直接相加。", "最小货币单位的精度可能不同。", ""},
	{"export-retry", store.TypeRule, "导出任务超时重试", "重试必须复用原始快照与分页游标。", "运行中新增的数据会改变分页边界。", ""},
	{"pricing-expiry", store.TypeRule, "报价过期处理", "重新询价并让用户确认新价格。", "历史报价可能包含已结束的折扣。", ""},
}

// Ten modules share ten ordinary operational decisions, providing lexical
// overlap with the critical cards without copying the evaluation questions.
var modules = []struct{ slug, name, field string }{
	{"checkout", "支付", "payment_id"}, {"orders", "订单", "order_id"},
	{"refund", "退款", "refund_id"}, {"inventory", "库存预留", "reservation_id"},
	{"webhook", "回调", "event_id"}, {"settlement", "结算", "batch_id"},
	{"ledger", "账本", "entry_id"}, {"invoice", "发票", "invoice_id"},
	{"export", "对账导出", "export_id"}, {"pricing", "价格", "quote_id"},
}

var operations = []struct{ slug, title, action, reason string }{
	{"list", "列表分页", "每页最多返回 50 条，使用最后一条记录的游标翻页。", "限制单次查询的内存开销。"},
	{"audit", "变更审计", "保留修改前后的状态和版本号，按时间倒序展示。", "方便从工单追溯最近一次变更。"},
	{"filter", "时间筛选", "查询使用左闭右开区间，缺省显示最近七天。", "相邻区间的结果可合并且不会重复。"},
	{"metrics", "延迟监控", "记录请求耗时分布，按分钟汇总超时次数。", "区分少量慢请求与持续积压。"},
	{"refresh", "详情缓存刷新", "详情页刷新时保留当前筛选条件，加载完成再替换旧值。", "避免等待期间出现空白视图。"},
	{"download", "CSV 文件下载", "固定表头顺序，首列导出业务编号。", "便于离线对账时按编号合并记录。"},
	{"alerts", "失败通知", "相同错误码在五分钟内合并，只发送首条和汇总。", "重复告警容易淹没新的故障。"},
	{"replay", "消息重放", "预览先显示待重放的记录数和时间范围。", "操作员需要核对批次边界。"},
	{"lookup", "单条查询", "按完整编号精确匹配，无结果时显示明确提示。", "前缀查询可能返回无关记录。"},
	{"queue", "重试队列", "后台任务按创建时间出队，失败三次后转人工。", "防止异常任务反复阻塞后续批次。"},
}

type size struct{ bytes, tokens int }

// Same proxy as internal/store/benchmark_test.go. Count each input separately.
func (s *size) add(text string) {
	s.bytes += len(text)
	ascii := 0
	for _, r := range text {
		if r < utf8.RuneSelf {
			ascii++
		} else {
			s.tokens++
		}
	}
	s.tokens += (ascii + 3) / 4
}

func corpus(t *testing.T) (*store.Vault, size, map[string]store.CardStatus) {
	t.Helper()
	v, err := store.OpenVault(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v.Close() })
	var full size
	status := make(map[string]store.CardStatus)
	write := func(c store.Card) {
		t.Helper()
		c.Project = project
		dir := "cards"
		if c.Status == store.StatusSuperseded {
			dir = "archive"
		}
		raw, _ := ingest.Redact(store.FormatCardMarkdown(&c))
		path := filepath.Join(v.Root(), "projects", project, dir, c.ID+".md")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		full.add(raw)
		status[c.ID] = c.Status
	}
	stamp := func(i int) string { return time.Unix(1700000000+int64(i), 0).UTC().Format(time.RFC3339) }
	for i, c := range critical {
		card := store.Card{ID: c.id, TopicKey: strings.Replace(c.id, "-", "/", 1), Type: c.kind,
			Title: c.title, Conclusion: c.conclusion, Reason: c.reason, ValidFrom: stamp(i), UpdatedAt: stamp(i)}
		if c.prior != "" {
			card.Supersedes = c.id + "-v1"
			write(store.Card{ID: card.Supersedes, TopicKey: card.TopicKey, Type: c.kind, Title: c.title + "（旧版）",
				Conclusion: c.prior, Status: store.StatusSuperseded, SupersededBy: c.id,
				ValidFrom: stamp(i - 100), ValidUntil: card.ValidFrom, UpdatedAt: card.ValidFrom})
		}
		write(card)
	}
	for _, m := range modules {
		for _, op := range operations {
			when := stamp(len(status))
			write(store.Card{ID: m.slug + "-" + op.slug, TopicKey: m.slug + "/" + op.slug, Type: store.TypeDecision,
				Title: m.name + " " + m.slug + " " + op.title, Conclusion: op.action, Reason: op.reason,
				ExtraBody: fmt.Sprintf("## 验收\n\n在%s页面对照 %s 核对记录与详情是否一致。", m.name, m.field),
				ValidFrom: when, UpdatedAt: when})
		}
	}
	if n, err := v.Sync(); err != nil || n != 125 || len(status) != 125 || len(critical) != 20 || len(modules)*len(operations) != 100 {
		t.Fatalf("want 20 critical + 100 routine + 5 historical cards, indexed %d: %v", n, err)
	}
	return v, full, status
}

// Measure the MCP text content that reaches the client, excluding RPC framing.
func call(t *testing.T, s *mcp.Server, name string, args map[string]any, out any) string {
	t.Helper()
	req, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	raw := s.HandleJSON(req)
	if err := json.Unmarshal(raw, &res); err != nil || res.Result.IsError || len(res.Result.Content) != 1 {
		t.Fatalf("%s failed: %s", name, raw)
	}
	text := res.Result.Content[0].Text
	if err := json.Unmarshal([]byte(text), out); err != nil {
		t.Fatal(err)
	}
	return text
}

// Unranked baselines expose the same set of documents to every query.
func baseline(name string, cards map[string]store.CardStatus, cost size, full size) string {
	hits, stale := 0, 0
	for _, q := range queries {
		if cards[q.want] == store.StatusActive {
			hits++
		}
	}
	for _, state := range cards {
		if state == store.StatusSuperseded {
			stale = 100
			break
		}
	}
	return fmt.Sprintf("| %s | %.2f%% | — | %d%% | %d | %d | %.2f%% |", name,
		100*float64(hits)/float64(len(queries)), stale, cost.bytes, cost.tokens,
		100*(1-float64(cost.tokens)/float64(full.tokens)))
}

func TestABEvalSummary(t *testing.T) {
	v, full, status := corpus(t)
	t.Setenv("QMEMORY_CONFIG", filepath.Join(v.Root(), "absent.json"))
	t.Setenv("QMEMORY_IGNORE_DIRS", "")
	s := mcp.NewServer(v, "/workspace/"+project)
	index := v.ReadProjectIndexFast(s.LockedProject())
	if index == "" || len(queries) != 15 {
		t.Fatal("expected a populated L1 and 15 questions")
	}

	for id, state := range status {
		if state == store.StatusSuperseded && strings.Contains(index, "["+id+"]") {
			t.Fatalf("L1 lists archived card %s", id)
		}
	}

	var total size
	var reciprocal float64
	var hits, stale, controls int
	for _, q := range queries {
		if status[q.want] != store.StatusActive {
			t.Fatalf("missing active target %s", q.want)
		}
		var cost size
		cost.add(index)
		var results store.SearchResponse
		cost.add(call(t, s, "memory_search", map[string]any{"query": q.question, "limit": 5}, &results))
		if len(results.Hits) != 5 {
			t.Fatalf("%q: got %d results", q.question, len(results.Hits))
		}
		rank := 0
		hasOld := false
		for i, h := range results.Hits {
			if status[h.ID] == store.StatusSuperseded || h.Status == store.StatusSuperseded {
				hasOld = true
			}
			if h.ID == q.want && rank == 0 {
				rank = i + 1
			}
		}
		if rank > 0 {
			hits++
			reciprocal += 1 / float64(rank)
		}
		if hasOld {
			stale++
			t.Errorf("%q: superseded result in top five", q.question)
		}

		// Always read the first result, even when it isn't the expected card.
		first := results.Hits[0].ID
		var read store.ReadResult
		text := call(t, s, "memory_read", map[string]any{"id": first}, &read)
		if read.ID != first || read.Markdown == "" || len(read.History) != 0 || read.Status != "active" {
			t.Fatalf("%q: unexpected L3 result for %s", q.question, first)
		}
		// Replace only the machine-dependent file path with a stable vault-relative path.
		path, err := filepath.Rel(v.Root(), read.FilePath)
		if err != nil {
			t.Fatal(err)
		}
		absolute, _ := json.Marshal(read.FilePath)
		relative, _ := json.Marshal(filepath.ToSlash(path))
		cost.add(strings.Replace(text, string(absolute), string(relative), 1))
		total.bytes += cost.bytes
		total.tokens += cost.tokens
		t.Logf("%q → %s rank=%d, read=%s, %d B, ~%d tokens", q.question, q.want, rank, first, cost.bytes, cost.tokens)

		// Positive control, outside the measured workflow. The very same
		// question must retrieve its predecessor with history enabled.
		if old := q.want + "-v1"; status[old] == store.StatusSuperseded {
			var history store.SearchResponse
			call(t, s, "memory_search", map[string]any{"query": q.question, "limit": 5, "include_archived": true}, &history)
			for _, h := range history.Hits {
				if h.ID == old && h.Status == store.StatusSuperseded {
					controls++
					break
				}
			}
		}
	}

	n := float64(len(queries))
	recall, mrr := float64(hits)/n, reciprocal/n
	saving := 1 - float64(total.tokens)/(n*float64(full.tokens))
	fmt.Printf(`
120 active + 5 superseded cards, %d single-target queries. Bytes and estimated tokens are means per task.
Coverage = queries with target present (Recall@5 for C). Stale = queries with any obsolete card.
Only C has ranked results. MRR@5 assigns zero to misses. Savings are relative to B.
Estimate per input: 1 token per 4 ASCII bytes (rounded up) + 1 per non-ASCII rune.

| Mode | Coverage | MRR@5 | Stale | Bytes | Est. tokens | Saved |
|---|---:|---:|---:|---:|---:|---:|
%s
%s
| C · INDEX + search@5 + read@1 | %.2f%% | %.4f | %.2f%% | %.1f | %.1f | %.2f%% |

`, len(queries),
		baseline("A · No memory", nil, size{}, full),
		baseline("B · All Markdown", status, full, full),
		100*recall, mrr, 100*float64(stale)/n, float64(total.bytes)/n, float64(total.tokens)/n, 100*saving)
	t.Logf("Positive control: %d/5 predecessors retrieved with include_archived=true", controls)
	if controls != 5 {
		t.Errorf("only %d/5 historical controls returned an obsolete card", controls)
	}
	if recall < 0.90 || stale != 0 || saving < 0.90 {
		t.Errorf("require Recall@5 >= 90%%, no stale hits, and token savings >= 90%%; got %.2f%%, %d, %.2f%%", 100*recall, stale, 100*saving)
	}
}
