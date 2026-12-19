package store_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
	"unicode/utf8"

	"qmemory/internal/extract"
	"qmemory/internal/ingest"
	"qmemory/internal/store"
)

const (
	benchmarkProject = "synthetic"
	benchmarkCards   = 500
)

var modules = []struct{ name, keyword string }{
	{"订单同步", "orderSync"},
	{"缓存刷新", "cacheRefresh"},
	{"消息投递", "messageDelivery"},
	{"文件上传", "fileUpload"},
	{"库存预留", "stockReserve"},
}

type textSize struct {
	bytes, estimatedTokens int
}

// Use the same offline proxy for both inputs, never a model billing count.
// Count one token per non-ASCII rune and one per four ASCII bytes.
func (s *textSize) add(text string) {
	s.bytes += len(text)
	ascii := 0
	for _, r := range text {
		if r < utf8.RuneSelf {
			ascii++
		} else {
			s.estimatedTokens++
		}
	}
	s.estimatedTokens += (ascii + 3) / 4
}

func savedPercent(full, index int) float64 {
	return 100 * float64(full-index) / float64(full)
}

// Generate deterministic Markdown in a fresh vault and index it in one batch.
// The fixtures, database and first sync are outside the benchmark timers.
func syntheticVault(tb testing.TB) (*store.Vault, textSize) {
	tb.Helper()
	v, err := store.OpenVault(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { v.Close() })
	dir := filepath.Join(v.Root(), "projects", benchmarkProject, "cards")
	if err := os.MkdirAll(dir, 0700); err != nil {
		tb.Fatal(err)
	}
	var full textSize
	for i := range benchmarkCards {
		m := modules[i%len(modules)]
		stamp := time.Unix(1700000000+int64(i), 0).UTC().Format(time.RFC3339)
		card := store.Card{
			ID:         fmt.Sprintf("rule-%03d", i),
			Project:    benchmarkProject,
			TopicKey:   fmt.Sprintf("%s/worker-%03d", m.keyword, i),
			Type:       store.TypeRule,
			ValidFrom:  stamp,
			UpdatedAt:  stamp,
			Title:      fmt.Sprintf("%s %s 分片 %03d 重试策略", m.name, m.keyword, i),
			Conclusion: fmt.Sprintf("worker-%03d 遇到 HTTP 503 时最多重试 %d 次，等待 %d ms。", i, 1+i%4, 100+i),
			Reason:     "上游服务短时不可用，使用指数退避以减少请求峰值。",
			Excluded:   "禁止无限重试，超过次数后写入 dead letter queue。",
			Quote:      fmt.Sprintf("%s 分片 %03d 必须限制重试次数", m.name, i),
		}
		raw, _ := ingest.Redact(store.FormatCardMarkdown(&card))
		full.add(raw)
		if err := os.WriteFile(filepath.Join(dir, card.ID+".md"), []byte(raw), 0600); err != nil {
			tb.Fatal(err)
		}
	}
	if n, err := v.Sync(); err != nil || n != benchmarkCards {
		tb.Fatalf("indexed %d cards, want %d, err=%v", n, benchmarkCards, err)
	}
	return v, full
}

func indexPath(v *store.Vault) string {
	return filepath.Join(v.Root(), "projects", benchmarkProject, "INDEX.md")
}

func indexSize(tb testing.TB, v *store.Vault) textSize {
	tb.Helper()
	data, err := os.ReadFile(indexPath(v))
	if err != nil || len(data) == 0 {
		tb.Fatalf("read L1 index: bytes=%d err=%v", len(data), err)
	}
	var size textSize
	size.add(string(data))
	return size
}

// Exercise the public FTS5 search path, including its on-disk sync check.
func searchCards(tb testing.TB, v *store.Vault, i int) {
	m := modules[i%len(modules)]
	resp, err := v.Search([]string{benchmarkProject}, m.name+" "+m.keyword, 8, false)
	if err != nil || len(resp.Hits) != 8 {
		tb.Fatalf("search %s: expected 8 hits, err=%v", m.keyword, err)
	}
}

func BenchmarkSearch500Cards(b *testing.B) {
	v, _ := syntheticVault(b)
	i := 0
	for b.Loop() {
		searchCards(b, v, i)
		i++
	}
}

// Removing only INDEX.md forces Sync to recreate L1 from unchanged indexed
// cards. The timer includes the sync scan and atomic write, not fixture removal.
func BenchmarkBuildIndex500Cards(b *testing.B) {
	v, full := syntheticVault(b)
	for b.Loop() {
		b.StopTimer()
		if err := os.Remove(indexPath(v)); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if n, err := v.Sync(); err != nil || n != 0 {
			b.Fatalf("unexpected card changes=%d err=%v", n, err)
		}
	}
	index := indexSize(b, v)
	b.ReportMetric(float64(full.bytes), "cards-B")
	b.ReportMetric(float64(index.bytes), "L1-B")
	b.ReportMetric(float64(full.bytes)/float64(index.bytes), "cards/L1")
	b.ReportMetric(savedPercent(full.bytes, index.bytes), "bytes-saved-%")
}

func TestBenchmarkMetricsSummary(t *testing.T) {
	v, full := syntheticVault(t)
	index := indexSize(t, v)
	if index.bytes >= full.bytes || index.estimatedTokens >= full.estimatedTokens {
		t.Fatal("L1 did not reduce the synthetic corpus")
	}
	t.Logf("L1 INDEX.md vs %d cards: %d/%d bytes (%.2f%% saved), ~%d/%d tokens (%.2f%% saved, 4 ASCII bytes or 1 non-ASCII rune per token)",
		benchmarkCards, index.bytes, full.bytes, savedPercent(full.bytes, index.bytes),
		index.estimatedTokens, full.estimatedTokens, savedPercent(full.estimatedTokens, index.estimatedTokens))

	for i := range modules {
		searchCards(t, v, i)
	}
	// One hundred sorted samples give nearest-rank P50 and P99 at 49 and 98.
	var latencies [100]time.Duration
	for i := range latencies {
		start := time.Now()
		searchCards(t, v, i)
		latencies[i] = time.Since(start)
	}
	slices.Sort(latencies[:])
	t.Logf("FTS5 Search: n=%d P50=%s P99=%s", len(latencies), latencies[49], latencies[98])

	// Pair every fabricated quote with a verbatim control so rejecting all
	// quotes cannot produce a passing benchmark.
	rejected := 0
	for i := range benchmarkCards {
		m := modules[i%len(modules)]
		quote := fmt.Sprintf("%s 分片 %03d 必须限制重试次数", m.name, i)
		corpus := fmt.Sprintf("用户：%s。助手：%s 遇到 HTTP 503 时最多重试 3 次。", quote, m.keyword)
		if !extract.VerifyQuote(corpus, quote) {
			t.Fatalf("rejected verbatim quote %d", i)
		}
		fake := fmt.Sprintf("%s 分片 %03d 必须限制重试次数", m.name, i+1)
		switch i % 3 {
		case 1:
			fake = fmt.Sprintf("%s 遇到 HTTP 503 时最多重试 4 次", m.keyword)
		case 2:
			fake = fmt.Sprintf("%s 分片 %03d 允许无限重试", m.name, i)
		}
		if !extract.VerifyQuote(corpus, fake) {
			rejected++
		}
	}
	t.Logf("VerifyQuote: rejected %d/%d synthetic hallucinations (%.2f%%), accepted %d verbatim controls",
		rejected, benchmarkCards, 100*float64(rejected)/benchmarkCards, benchmarkCards)
	if rejected != benchmarkCards {
		t.Error("accepted a fabricated quote")
	}
}
