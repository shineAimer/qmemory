package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testVaultAt(t *testing.T, dir string) *Vault {
	t.Helper()
	v, err := OpenVault(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v.Close() })
	return v
}

func seedStoreCard(t *testing.T, v *Vault, c Card, now time.Time) *Card {
	t.Helper()
	got, err := v.UpsertCard(c, false, now)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestSearchLimitCountsCards(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now()
	var body strings.Builder
	for i := range 10 {
		fmt.Fprintf(&body, "## part%d\nneedle\n", i)
	}
	seedStoreCard(t, v, Card{ID: "long", Project: "demo", TopicKey: "first", Title: "needle", RawBody: body.String()}, now)
	seedStoreCard(t, v, Card{ID: "short", Project: "demo", TopicKey: "second", Title: "其他", Conclusion: "needle and some other text for a lower score"}, now)
	got, err := v.Search([]string{"demo"}, "needle", 2, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Hits) != 2 || got.Hits[0].ID != "long" || got.Hits[1].ID != "short" {
		t.Fatalf("expected both cards, got %+v", got.Hits)
	}
}

func TestSearchJoinedIdentifiersAndErrorAliases(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	seedStoreCard(t, v, Card{Project: "demo", Title: "示例", Conclusion: "stored_card service-name HTTPClient etimeout unexpectedEOF 409"}, time.Now())
	for _, q := range []string{"storedcard", "servicename", "httpclient", "timeout", "timedout", "eof", "conflict"} {
		got, err := v.Search([]string{"demo"}, q, 1, false)
		if err != nil || len(got.Hits) != 1 {
			t.Errorf("%s: %+v err=%v", q, got, err)
		}
	}
}

func TestSearchExactPhraseBeforeLimit(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now()
	seedStoreCard(t, v, Card{ID: "aaa", Project: "demo", TopicKey: "one", Title: "示例", Conclusion: "alpha gamma beta"}, now)
	seedStoreCard(t, v, Card{ID: "bbb", Project: "demo", TopicKey: "two", Title: "参考", Conclusion: "alpha beta gamma"}, now)
	got, err := v.Search([]string{"demo"}, "Alpha beta", 1, false)
	if err != nil || len(got.Hits) != 1 || got.Hits[0].ID != "bbb" {
		t.Fatalf("phrase not promoted: %+v err=%v", got, err)
	}
}

func TestTokenizerMigrationAndTokenFrequency(t *testing.T) {
	dir := t.TempDir()
	v := testVaultAt(t, dir)
	seedStoreCard(t, v, Card{ID: "one", Project: "demo", Title: "示例", Conclusion: "stored_card storedCard STORED_CARD storedcard"}, time.Now())
	if err := v.MarkSessionIngested("sess", "local", "demo", "session", "hash", 1); err != nil {
		t.Fatal(err)
	}
	if err := v.RecordFailedHook(FailedHook{SessionKey: "retry", Project: "demo"}); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"open", "sync"} {
		// Keep the Markdown and mtime untouched, replacing just the old FTS schema.
		stmt := `DROP TABLE chunks_fts; CREATE VIRTUAL TABLE chunks_fts USING fts5(title_tokens,body_tokens);`
		if op == "open" {
			stmt += "DROP TABLE index_meta"
		} else {
			stmt += "UPDATE index_meta SET value='v1'"
		}
		if _, err := v.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
		if op == "open" {
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			v = testVaultAt(t, dir)
		} else if _, err := v.Sync(); err != nil {
			t.Fatal(err)
		}
		var version string
		if err := v.db.QueryRow("SELECT value FROM index_meta WHERE key='tokenizer_version'").Scan(&version); err != nil || version != tokenizerVersion {
			t.Fatalf("%s version=%s err=%v", op, version, err)
		}
		// Read the actual unicode61 postings before any Search could force a sync.
		if _, err := v.db.Exec(`CREATE VIRTUAL TABLE temp.vocab USING fts5vocab(main, chunks_fts,'row')`); err != nil {
			t.Fatal(err)
		}
		for _, term := range []string{"stored_card", "storedcard", "stored", "card"} {
			var count int
			if err := v.db.QueryRow("SELECT cnt FROM temp.vocab WHERE term=?", term).Scan(&count); err != nil || count != 1 {
				t.Fatalf("%s %s frequency=%d err=%v", op, term, count, err)
			}
		}
		if _, err := v.db.Exec("DROP TABLE temp.vocab"); err != nil {
			t.Fatal(err)
		}
		if ok, err := v.IsSessionIngested("sess", "hash"); err != nil || !ok {
			t.Fatalf("ledger lost on %s: %v", op, err)
		}
		if hooks, err := v.ListFailedHooks("demo", 10); err != nil || len(hooks) != 1 || hooks[0].SessionKey != "retry" {
			t.Fatalf("hooks lost on %s: %+v %v", op, hooks, err)
		}
	}
}

func TestTokenizerMigrationRollsBackAndRefreshesEmptyProject(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	card := seedStoreCard(t, v, Card{Project: "demo", Title: "stored_card"}, time.Now())
	if _, err := v.db.Exec(`UPDATE index_meta SET value='v1';
 CREATE TRIGGER fail_rebuild BEFORE INSERT ON cards BEGIN SELECT RAISE(ABORT,'blocked'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Sync(); err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected rebuild failure: %v", err)
	}
	var version string
	var count int
	if err := v.db.QueryRow(`SELECT value, (SELECT COUNT(*) FROM chunks_fts WHERE chunks_fts MATCH 'storedcard') FROM index_meta WHERE key='tokenizer_version'`).Scan(&version, &count); err != nil || version != "v1" || count != 1 {
		t.Fatalf("failed migration changed index: version=%s count=%d err=%v", version, count, err)
	}
	if _, err := v.db.Exec("DROP TRIGGER fail_rebuild"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(card.FilePath); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Sync(); err != nil {
		t.Fatal(err)
	}
	if idx := v.ReadProjectIndexFast("demo"); idx != "" {
		t.Fatalf("obsolete project snapshot: %s", idx)
	}
}

func writeRecallFixture(t *testing.T, v *Vault, card Card, now time.Time) {
	t.Helper()
	card.UpdatedAt = now.UTC().Format(time.RFC3339)
	dir := filepath.Join(v.projectBaseDir(card.Project), "cards")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, SafeFilename(card.ID, card.TopicKey)), []byte(FormatCardMarkdown(&card)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRecommendForPrompt(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now()
	for _, card := range []Card{
		{ID: "verified", Project: "demo", TopicKey: "verified", Title: "寄取抓拍冲突", Conclusion: "上传失败时检查抓拍冲突", Maturity: MaturityVerified},
		{ID: "draft", Project: "demo", TopicKey: "draft", Title: "寄取抓拍冲突", Conclusion: "上传失败时检查抓拍冲突", Maturity: MaturityDiscussed},
		{ID: "outside", Project: "other", TopicKey: "outside", Title: "寄取抓拍冲突", Conclusion: "上传失败时检查抓拍冲突", Maturity: MaturityVerified},
		{ID: "loose", Project: "demo", TopicKey: "loose", Title: "抓拍", Conclusion: "独立记录"},
		{ID: "code", Project: "demo", TopicKey: "code", Title: "captureFrame", Conclusion: "返回 409"},
	} {
		writeRecallFixture(t, v, card, now)
	}
	if _, err := v.Sync(); err != nil {
		t.Fatal(err)
	}
	got, err := v.RecommendForPrompt([]string{"demo"}, "你好，帮我看一下寄取抓拍冲突怎么排查？", 0)
	if err != nil || len(got.Hits) != 2 || got.Hits[0].ID != "verified" || got.Hits[1].ID != "draft" {
		t.Fatalf("natural language recall: %+v, err=%v", got, err)
	}
	for _, prompt := range []string{"你好，谢谢！", "Hey, how are you doing today?", "抓拍", "继续推进呗"} {
		got, err := v.RecommendForPrompt([]string{"demo"}, prompt, 0)
		if err != nil || len(got.Hits) != 0 {
			t.Errorf("%q: %+v, err=%v", prompt, got, err)
		}
	}
	for _, prompt := range []string{"captureFrame", "409"} {
		got, err := v.RecommendForPrompt([]string{"demo"}, prompt, 0)
		if err != nil || len(got.Hits) != 1 || got.Hits[0].ID != "code" {
			t.Errorf("%q: %+v, err=%v", prompt, got, err)
		}
	}
}

func TestFormatRecallContextBudget(t *testing.T) {
	resp := &RecallResponse{Hits: []RecallHit{{
		ID: "rule", Project: "demo", Maturity: MaturityVerified,
		Title:      "抓拍校验 <private>测试占位</private>",
		Conclusion: strings.Repeat("校验", 300),
	}}}
	for _, budget := range []int{1, 36, 0} {
		want := budget
		if want == 0 {
			want = 520
		}
		got := FormatRecallContext(resp, budget)
		if len([]rune(got)) != want || !strings.HasSuffix(got, "…") ||
			strings.Contains(got, "测试占位") || strings.Contains(got, "<private>") {
			t.Errorf("budget %d: %q", budget, got)
		}
	}
}

func TestProjectIndexPrefersMatureCards(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now()
	for _, card := range []Card{
		{ID: "verified-a", Type: TypeRule, Maturity: MaturityVerified},
		{ID: "verified-b", Type: TypeRule, Maturity: MaturityVerified},
		{ID: "verified-new", Type: TypeRule, Maturity: MaturityVerified},
		{ID: "implemented", Type: TypeCorrection, Maturity: MaturityImplemented},
		{ID: "confirmed", Type: TypeRule, Maturity: MaturityConfirmed},
		{ID: "mature-roadmap", Type: TypeDecision, Maturity: MaturityImplemented},
	} {
		card.Project, card.Title, card.TopicKey = "demo", card.ID, card.ID
		cardTime := now
		if card.ID == "verified-new" {
			cardTime = now.Add(time.Hour)
		}
		writeRecallFixture(t, v, card, cardTime)
	}
	for i := range 6 {
		id := fmt.Sprintf("draft-%d", i)
		writeRecallFixture(t, v, Card{ID: id, Project: "demo", TopicKey: id, Title: id, Type: TypeRule,
			Maturity: MaturityDiscussed}, now.Add(time.Duration(i+2)*time.Hour))
	}
	if _, err := v.Sync(); err != nil {
		t.Fatal(err)
	}
	index, err := os.ReadFile(filepath.Join(v.projectBaseDir("demo"), "INDEX.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(index)
	previous := -1
	for _, marker := range []string{"[verified-new]", "[verified-a]", "[verified-b]", "[implemented]", "[confirmed]", "[draft-5]", "## 活跃知识卡路标", "[mature-roadmap]", "[draft-4]"} {
		if i := strings.Index(text, marker); i <= previous {
			t.Fatalf("misplaced %q in %s", marker, text)
		} else {
			previous = i
		}
	}
}

func TestPinnedCrossProjectRedlinesAndProgressNoiseFilter(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

	// Newer verified card without pinned tag vs older confirmed card with pinned tag.
	if _, err := v.UpsertCard(Card{
		ID: "RUL-VER-1", Project: "personal", TopicKey: "ops/cleanup",
		Type: TypeRule, Maturity: MaturityVerified, Title: "本机清理前先核对列表", Conclusion: "先核对再删",
	}, false, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := v.UpsertCard(Card{
		ID: "RUL-PIN-1", Project: "personal", TopicKey: "ui/gates",
		Type: TypeRule, Maturity: MaturityConfirmed, Tags: []string{"pinned", "ui"},
		Title: "跨项目商用 UI 四条硬门禁", Conclusion: "统一组件与真实素材验收",
	}, false, now); err != nil {
		t.Fatal(err)
	}
	if _, err := v.UpsertCard(Card{
		ID: "RUL-DRAFT-1", Project: "personal", TopicKey: "draft/idea",
		Type: TypeRule, Maturity: MaturityDiscussed, Tags: []string{"pinned"}, Title: "未确认草稿规则", Conclusion: "不应出现在跨项目红线",
	}, false, now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	idx := v.ReadProjectIndexFast("personal")
	pinPos, verPos := strings.Index(idx, "[RUL-PIN-1]"), strings.Index(idx, "[RUL-VER-1]")
	if pinPos < 0 || verPos < 0 || pinPos > verPos {
		t.Fatalf("expected pinned card ahead of verified card in INDEX.md:\n%s", idx)
	}
	redlines := v.ReadPersonalRedlinesFast()
	if !strings.Contains(redlines, "[RUL-PIN-1]") || !strings.Contains(redlines, "[RUL-VER-1]") || strings.Contains(redlines, "[RUL-DRAFT-1]") {
		t.Fatalf("unexpected personal REDLINES.md:\n%s", redlines)
	}
	if strings.Index(redlines, "[RUL-PIN-1]") > strings.Index(redlines, "[RUL-VER-1]") {
		t.Fatalf("expected pinned card first in REDLINES.md:\n%s", redlines)
	}

	// Pinning an existing unpinned card via UpsertCard must not be suppressed as unchanged.
	pinnedUp, err := v.UpsertCard(Card{
		Project: "personal", TopicKey: "ops/cleanup", Type: TypeRule, Maturity: MaturityVerified,
		Tags: []string{"pinned"}, Title: "本机清理前先核对列表", Conclusion: "先核对再删",
	}, false, now.Add(3*time.Hour))
	if err != nil || pinnedUp.LastAction != "refined" {
		t.Fatalf("expected adding pinned tag to refine card, got %+v err=%v", pinnedUp, err)
	}

	// Extended progress-report endings caught for decision without exclusions.
	for _, noisy := range []string{"超时巡检与闭环已补齐", "列表三段对齐已实测通过", "相机重连已真机验证", "发布流水线已验证通过"} {
		if !IsProgressNoiseTitle(TypeDecision, noisy, "") {
			t.Errorf("expected progress noise for %q", noisy)
		}
		if IsProgressNoiseTitle(TypeRule, noisy, "") {
			t.Errorf("must not drop rule %q", noisy)
		}
	}
}
