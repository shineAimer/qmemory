package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mattn/go-sqlite3"
)

func TestVaultLifecycleIsolationAndSync(t *testing.T) {
	dir := t.TempDir()
	v, err := OpenVault(dir)
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	defer v.Close()

	t1 := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	c1, err := v.UpsertCard(Card{
		Project:    "venue-booking",
		TopicKey:   "payment/stored-card",
		Type:       TypeRule,
		Maturity:   MaturityConfirmed,
		Title:      "储值卡余额不足处理规则 V1",
		Conclusion: "储值卡余额不足6元时允许自动组合微信支付",
		Reason:     "早期测试规则",
		Quote:      "储值卡余额不足6元时允许自动组合微信支付",
		Tags:       []string{"storedCard", "409"},
		Sources:    []string{"codex:s1"},
	}, false, t1)
	if err != nil {
		t.Fatalf("UpsertCard v1: %v", err)
	}

	// Write a card in another project (locker-service) to verify hard project isolation
	other, err := v.UpsertCard(Card{
		Project:    "locker-service",
		TopicKey:   "cabinet/terminology",
		Type:       TypeCorrection,
		Maturity:   MaturityConfirmed,
		Title:      "智能柜术语统一为存取",
		Conclusion: "智能柜业务必须使用存取，严禁使用借还",
		Reason:     "用户明确纠正业务概念",
	}, false, t1)
	if err != nil {
		t.Fatalf("UpsertCard other: %v", err)
	}

	// 1. Cross-project search from sports-center MUST NOT return locker-service cards
	sr, err := v.Search([]string{"venue-booking", "personal"}, "智能柜 存取 借还", 10, false)
	if err != nil {
		t.Fatalf("Search cross-project: %v", err)
	}
	if len(sr.Hits) != 0 {
		t.Fatalf("expected 0 cross-project hits, got %+v", sr.Hits)
	}

	// 2. Cross-project ReadCard by exact ID MUST fail with ErrNotFound
	if _, err := v.ReadCard([]string{"venue-booking", "personal"}, other.ID, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on cross-project ID read, got %v", err)
	}

	// 3. Mixed Chinese + camelCase + error-code search (including unspaced Chinese+ASCII like "给T3做") succeeds
	toks := TokenizeForFTS("专门给T3做跨模型记忆修复409错误")
	if !strings.Contains(" "+toks+" ", " t3 ") || !strings.Contains(" "+toks+" ", " 409 ") || !strings.Contains(toks, "跨模") {
		t.Fatalf("unspaced CJK+ASCII tokenization failed: %s", toks)
	}
	sr2, err := v.Search([]string{"venue-booking", "personal"}, "储值卡 storedCard 409", 10, false)
	if err != nil {
		t.Fatalf("Search authorized: %v", err)
	}
	if len(sr2.Hits) != 1 || sr2.Hits[0].ID != c1.ID {
		t.Fatalf("expected hit %s, got %+v", c1.ID, sr2.Hits)
	}

	// 4. Supersede same topic_key: old Markdown preserved untouched in archive/, new active card created
	t2 := t1.Add(time.Hour)
	c2, err := v.UpsertCard(Card{
		Project:    "venue-booking",
		TopicKey:   "payment/stored-card",
		Type:       TypeRule,
		Maturity:   MaturityVerified,
		Title:      "储值卡余额不足禁止拼单支付",
		Conclusion: "储值卡余额不足时禁止自动拼接微信混合支付，直接提示充值",
		Reason:     "财务对账不允许单笔订单跨渠道拆账",
		Excluded:   "自动组合微信支付（旧 V1 方案已废止）",
		Sources:    []string{"codex:s2"},
	}, true, t2)
	if err != nil {
		t.Fatalf("UpsertCard supersede: %v", err)
	}
	if c2.ID == c1.ID || c2.Supersedes != c1.ID {
		t.Fatalf("expected new ID superseding %s, got %+v", c1.ID, c2)
	}

	// Default search returns ONLY active V2, never superseded V1
	sr3, err := v.Search([]string{"venue-booking"}, "储值卡 微信", 10, false)
	if err != nil {
		t.Fatalf("Search after supersede: %v", err)
	}
	if len(sr3.Hits) != 1 || sr3.Hits[0].ID != c2.ID {
		t.Fatalf("expected only V2 active card, got %+v", sr3.Hits)
	}

	// ReadCard with includeHistory=true returns V2 + untouched V1 archive body
	rr, err := v.ReadCard([]string{"venue-booking"}, c2.ID, true)
	if err != nil {
		t.Fatalf("ReadCard history: %v", err)
	}
	if len(rr.History) != 1 || !strings.Contains(rr.History[0], "早期测试规则") {
		t.Fatalf("expected untouched V1 archive in history, got %+v", rr.History)
	}

	// 5. Bidirectional human file edit & deletion sync + INDEX.md token budget check
	edited := strings.ReplaceAll(rr.Markdown, "直接提示充值", "直接返回错误码 409 并提示充值")
	if err := os.WriteFile(c2.FilePath, []byte(edited), 0o600); err != nil {
		t.Fatalf("human edit write: %v", err)
	}
	sr4, err := v.Search([]string{"venue-booking"}, "返回错误码", 10, false)
	if err != nil || len(sr4.Hits) != 1 {
		t.Fatalf("human edit not synced into FTS5: err=%v hits=%+v", err, sr4.Hits)
	}

	idxBytes, err := os.ReadFile(filepath.Join(dir, "projects", "venue-booking", "INDEX.md"))
	if err != nil {
		t.Fatalf("read INDEX.md: %v", err)
	}
	if len([]rune(string(idxBytes))) > 1500 || !strings.Contains(string(idxBytes), c2.ID) {
		t.Fatalf("INDEX.md invalid or too large: %s", string(idxBytes))
	}

	// 6. Delete index.sqlite completely and verify full rebuild from Markdown files alone!
	_ = v.Close()
	if err := os.Remove(filepath.Join(dir, "index.sqlite")); err != nil {
		t.Fatalf("remove sqlite: %v", err)
	}
	vRebuilt, err := OpenVault(dir)
	if err != nil {
		t.Fatalf("reopen vault: %v", err)
	}
	defer vRebuilt.Close()
	sr5, err := vRebuilt.Search([]string{"venue-booking"}, "财务对账", 10, false)
	if err != nil || len(sr5.Hits) != 1 || sr5.Hits[0].ID != c2.ID {
		t.Fatalf("rebuild from markdown failed: err=%v hits=%+v", err, sr5.Hits)
	}
}

func TestVaultConcurrentContention(t *testing.T) {
	dir := t.TempDir()
	v, err := OpenVault(dir)
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	defer v.Close()

	const workers = 12
	startGate := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			topic := fmt.Sprintf("concurrency/topic-%d", idx%4)
			_, err := v.UpsertCard(Card{
				Project:    "t3code",
				TopicKey:   topic,
				Type:       TypeDecision,
				Maturity:   MaturityImplemented,
				Title:      fmt.Sprintf("并发写入验证 %d", idx),
				Conclusion: fmt.Sprintf("并发协程 %d 更新结论", idx),
				Reason:     "验证互斥锁与原子重命名争用安全",
			}, idx%3 == 0, time.Now().UTC().Add(time.Duration(idx)*time.Millisecond))
			if err != nil {
				errCh <- err
				return
			}
			if _, err := v.Search([]string{"t3code", "personal"}, "并发写入", 10, false); err != nil {
				errCh <- err
			}
		}(i)
	}

	close(startGate)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent contention error: %v", err)
	}

	actives, err := v.ActiveCards("t3code")
	if err != nil {
		t.Fatalf("ActiveCards: %v", err)
	}
	if len(actives) != 4 {
		t.Fatalf("expected exactly 4 distinct active topic_keys after concurrent upserts, got %d", len(actives))
	}
}

func TestReviewerRegressionSuite(t *testing.T) {
	dir := t.TempDir()
	v, err := OpenVault(dir)
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	defer v.Close()

	now := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)

	// 1. Refine MUST preserve human-added custom Markdown sections
	card, err := v.UpsertCard(Card{
		Project:    "t3code",
		TopicKey:   "review/human-edit",
		Type:       TypeDecision,
		Maturity:   MaturityConfirmed,
		Title:      "初始决策标题",
		Conclusion: "初始结论V1",
		Reason:     "初始原因",
	}, false, now)
	if err != nil {
		t.Fatalf("create card: %v", err)
	}
	raw, err := os.ReadFile(card.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	withHuman := string(raw) + "\n## 手工补充章节\n- 人工编写的重要排障备注不许丢失\n"
	if err := os.WriteFile(card.FilePath, []byte(withHuman), 0o600); err != nil {
		t.Fatal(err)
	}
	refined, err := v.UpsertCard(Card{
		Project:    "t3code",
		TopicKey:   "review/human-edit",
		Type:       TypeDecision,
		Maturity:   MaturityVerified,
		Title:      "更新后的决策标题",
		Conclusion: "补充验证后的结论",
		Reason:     "补充原因",
	}, false, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("refine card: %v", err)
	}
	afterRaw, err := os.ReadFile(refined.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(afterRaw), "## 手工补充章节") || !strings.Contains(string(afterRaw), "人工编写的重要排障备注不许丢失") {
		t.Fatalf("human section lost after refine:\n%s", string(afterRaw))
	}

	// 2. Supersede MUST retain archive DB row immediately (without needing a second Sync!)
	sup, err := v.UpsertCard(Card{
		Project:    "t3code",
		TopicKey:   "review/human-edit",
		Type:       TypeDecision,
		Maturity:   MaturityVerified,
		Title:      "替代旧版的全新决策",
		Conclusion: "全新结论V2",
		Reason:     "方案重做",
	}, true, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("supersede card: %v", err)
	}
	var dbCount int
	if err := v.db.QueryRow(`SELECT COUNT(*) FROM cards WHERE project = 't3code'`).Scan(&dbCount); err != nil {
		t.Fatal(err)
	}
	if dbCount != 2 || sup.Supersedes != card.ID {
		t.Fatalf("expected immediate DB row count=2 (active + archived), got count=%d sup=%+v", dbCount, sup)
	}

	// 3. Symlink inside cards/ pointing outside vault MUST be ignored by Sync and blocked by safeJoinLocked
	outsideSecret := filepath.Join(t.TempDir(), "outside-secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("# Secret\nroot:x:0:0"), 0o600); err != nil {
		t.Fatal(err)
	}
	evilLink := filepath.Join(dir, "projects", "t3code", "cards", "EVIL-LINK.md")
	if err := os.Symlink(outsideSecret, evilLink); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Sync(); err != nil {
		t.Fatalf("Sync with symlink: %v", err)
	}
	sr, err := v.Search([]string{"t3code"}, "root", 10, true)
	if err != nil || len(sr.Hits) != 0 {
		t.Fatalf("symlink content leaked into search index: hits=%+v err=%v", sr.Hits, err)
	}
	if _, err := v.safeJoinLocked("projects/t3code/cards/EVIL-LINK.md"); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("expected ErrAccessDenied for symlink read, got %v", err)
	}
	_ = os.Remove(evilLink)

	// 4. Multi-instance contention (simulating concurrent MCP + hook processes on same vault dir)
	v2, err := OpenVault(dir)
	if err != nil {
		t.Fatalf("OpenVault v2: %v", err)
	}
	defer v2.Close()

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(k int) {
			defer wg.Done()
			_, e := v.UpsertCard(Card{
				Project:    "t3code",
				TopicKey:   fmt.Sprintf("multi/a-%d", k),
				Type:       TypeRule,
				Title:      fmt.Sprintf("实例A规则%d", k),
				Conclusion: "跨实例并发写入A",
			}, false, now.Add(time.Duration(k)*time.Second))
			if e != nil {
				errs <- e
			}
		}(i)
		go func(k int) {
			defer wg.Done()
			_, e := v2.UpsertCard(Card{
				Project:    "t3code",
				TopicKey:   fmt.Sprintf("multi/b-%d", k),
				Type:       TypeRule,
				Title:      fmt.Sprintf("实例B规则%d", k),
				Conclusion: "跨实例并发写入B",
			}, false, now.Add(time.Duration(k)*time.Second))
			if e != nil {
				errs <- e
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("multi-instance race error: %v", e)
	}
}

func TestUpsertCardMatchesNormalizedTitleWithinProject(t *testing.T) {
	v, err := OpenVault(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	now := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
	upsert := func(project, topic, title string, supersede bool) *Card {
		t.Helper()
		card, err := v.UpsertCard(Card{
			Project: project, TopicKey: topic, Title: title, Conclusion: "Test conclusion",
		}, supersede, now)
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
		return card
	}

	old := upsert("first", "original", "API：版本（升级）！", false)
	other := upsert("second", "incoming", "api 版本升级", false)
	if other.TopicKey != "incoming" || other.ID == old.ID {
		t.Fatalf("merged across projects: %+v", other)
	}
	refined := upsert("first", "incoming", "api - 版本 升级", false)
	if refined.ID != old.ID || refined.TopicKey != old.TopicKey || refined.FilePath != old.FilePath {
		t.Fatalf("refine did not reuse card: %+v", refined)
	}

	exact := upsert("first", "exact", "Unrelated title", false)
	updated := upsert("first", exact.TopicKey, "API：版本升级", false)
	if updated.ID != exact.ID || updated.TopicKey != "exact" {
		t.Fatalf("exact topic key lost priority: %+v", updated)
	}
	upsert("first", "exact", "Unrelated title", false)

	successor := upsert("first", "replacement", "API版本升级!", true)
	if successor.ID == old.ID || successor.TopicKey != old.TopicKey || successor.Supersedes != old.ID {
		t.Fatalf("invalid successor: %+v", successor)
	}
	var status, archivedBy string
	if err := v.db.QueryRow("SELECT status, superseded_by FROM cards WHERE id = ?", old.ID).Scan(&status, &archivedBy); err != nil {
		t.Fatal(err)
	}
	if status != string(StatusSuperseded) || archivedBy != successor.ID {
		t.Fatalf("old card status=%q superseded_by=%q", status, archivedBy)
	}

	short := upsert("first", "short", "短、标题", false)
	distinct := upsert("first", "distinct", "短 标题", false)
	if distinct.ID == short.ID || distinct.TopicKey != "distinct" {
		t.Fatalf("merged on a three-rune title: %+v", distinct)
	}

	// Same normalized title with DIFFERENT card type (rule vs bugfix) must NOT overwrite/downgrade redline type
	ruleCard, err := v.UpsertCard(Card{
		Project: "first", TopicKey: "rule/redline", Type: TypeRule, Title: "红线保护规则", Conclusion: "禁止覆盖红线",
	}, false, now)
	if err != nil {
		t.Fatal(err)
	}
	bugCard, err := v.UpsertCard(Card{
		Project: "first", TopicKey: "bug/redline-note", Type: TypeBugfix, Title: "红线保护规则", Conclusion: "排障记录",
	}, false, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if bugCard.ID == ruleCard.ID || bugCard.Type != TypeBugfix {
		t.Fatalf("cross-type title match overwrote rule card: rule=%+v bug=%+v", ruleCard, bugCard)
	}
}

func TestVaultLastActionSessionTimestampAndHealthCheck(t *testing.T) {
	v, err := OpenVault(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	c1, err := v.UpsertCard(Card{
		Project: "demo", TopicKey: "t/one", Type: TypeDecision, Maturity: MaturityDiscussed,
		Title: "长期未确认草稿", Conclusion: "待定",
	}, false, base)
	if err != nil || c1.LastAction != "created" {
		t.Fatalf("expected created, got %+v err=%v", c1, err)
	}
	c2, err := v.UpsertCard(Card{
		Project: "demo", TopicKey: "t/one", Type: TypeDecision, Maturity: MaturityDiscussed,
		Title: "长期未确认草稿", Conclusion: "补充",
	}, false, base.Add(time.Hour))
	if err != nil || c2.LastAction != "refined" {
		t.Fatalf("expected refined, got %+v err=%v", c2, err)
	}
	c3, err := v.UpsertCard(Card{
		Project: "demo", TopicKey: "t/one", Type: TypeDecision, Maturity: MaturityConfirmed,
		Title: "长期未确认草稿", Conclusion: "已拍板",
	}, true, base.Add(2*time.Hour))
	if err != nil || c3.LastAction != "superseded" {
		t.Fatalf("expected superseded, got %+v err=%v", c3, err)
	}

	// Add an old discussed card (20 days old relative to now) and an active rule
	_, err = v.UpsertCard(Card{
		Project: "demo", TopicKey: "t/old-draft", Type: TypeBugfix, Maturity: MaturityDiscussed,
		Title: "陈年未验证排查", Conclusion: "仅讨论",
	}, false, base)
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.UpsertCard(Card{
		Project: "demo", TopicKey: "t/rule", Type: TypeRule, Maturity: MaturityVerified,
		Title: "核心红线示例", Conclusion: "必须遵守",
	}, false, base)
	if err != nil {
		t.Fatal(err)
	}

	if err := v.MarkSessionIngested("codex:sess-1", "codex", "demo", "/tmp/a.jsonl", "h1", 1); err != nil {
		t.Fatal(err)
	}
	if ts, ok := v.LastSessionProcessedAt("codex:sess-1"); !ok || ts.IsZero() {
		t.Fatalf("expected valid LastSessionProcessedAt, got %v ok=%t", ts, ok)
	}

	hr, err := v.HealthCheck(14, base.Add(20*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(hr.StaleDiscussed) != 1 || hr.StaleDiscussed[0].Title != "陈年未验证排查" {
		t.Fatalf("unexpected StaleDiscussed: %+v", hr.StaleDiscussed)
	}
	if len(hr.ActiveRules) != 1 || hr.ActiveRules[0].Title != "核心红线示例" {
		t.Fatalf("unexpected ActiveRules: %+v", hr.ActiveRules)
	}
}

func TestIndexCollapsedTopicDirectoryAndSearchQuality(t *testing.T) {
	v, err := OpenVault(t.TempDir())
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	defer v.Close()

	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// Older cards that will be pushed into the collapsed tail of INDEX.md
	olderSeeds := []struct {
		topic string
		title string
	}{
		{"payment/refund-lock", "退款并发锁必须按订单粒度加锁"},
		{"payment/wechat-bill", "微信账单对账按商户单号对齐"},
		{"payment/stored-card", "储值卡余额不足提示充值禁止拼单"},
		{"gate-mqtt/cert-renew", "EMQX证书续期后核验四台闸机心跳"},
		{"gate-mqtt/reconnect", "闸机断网重连退避策略"},
		{"bugfix/删除旧容器后日志占满磁盘", "删除旧容器后需截断已删日志句柄"},
		{"bugfix/bundle-walk-silent-skip", "离线包遍历读取失败须显式报错"},
		{"decision/rule", "二次类型词不应进入主题目录"},
		{"sk-1234567890abcdef123456/secret", "密钥前缀不应泄露进主题目录"},
		{"aizasy1234567890abcdefghijklmno/gkey", "小写Google密钥前缀不应泄露进主题目录"},
		{"13812345678/phone-leak", "手机号前缀不应泄露进主题目录"},
	}
	for i, s := range olderSeeds {
		if _, err := v.UpsertCard(Card{
			Project: "big-app", TopicKey: s.topic, Type: TypeDecision, Maturity: MaturityConfirmed,
			Title: s.title, Conclusion: s.title,
		}, false, base.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	// Newer cards to fill the 1450-rune INDEX.md budget
	for i := 0; i < 24; i++ {
		if _, err := v.UpsertCard(Card{
			Project: "big-app", TopicKey: fmt.Sprintf("recent/item-%02d", i), Type: TypeDecision, Maturity: MaturityConfirmed,
			Title:      fmt.Sprintf("近期常规架构与接口迭代决策记录编号%02d", i),
			Conclusion: fmt.Sprintf("常规迭代结论%02d", i),
		}, false, base.Add(time.Duration(24+i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}

	idx := v.ReadProjectIndexFast("big-app")
	raw, err := os.ReadFile(filepath.Join(v.projectBaseDir("big-app"), "INDEX.md"))
	if err != nil || !utf8.Valid(raw) || utf8.RuneCount(raw) > 1450 {
		t.Fatalf("INDEX.md runes=%d err=%v", utf8.RuneCount(raw), err)
	}
	if !strings.Contains(idx, "覆盖主题：") {
		t.Fatalf("expected collapsed topic directory in INDEX.md, got:\n%s", idx)
	}
	if !strings.Contains(idx, "payment(3)") || !strings.Contains(idx, "gate-mqtt(2)") || !strings.Contains(idx, "bundle-walk(1)") {
		t.Fatalf("expected domain topic counts in collapsed line, got:\n%s", idx)
	}
	if strings.Contains(idx, "bugfix(") || strings.Contains(idx, "decision(") || strings.Contains(idx, "rule(") || strings.Contains(idx, "redacted(") {
		t.Fatalf("expected generic/redacted prefixes to be excluded from topic directory, got:\n%s", idx)
	}
	if strings.Contains(idx, "sk-1234567890abcdef") || strings.Contains(idx, "aizasy123456") || strings.Contains(idx, "13812345678") {
		t.Fatalf("expected secret/phone in topic_key to be redacted out of INDEX.md, got:\n%s", idx)
	}

	// Verify stopBigram fix for "为什么" ("为什" + "什么" both filtered out)
	fts := TokenizeQueryForFTS("为什么储值卡支付失败")
	if strings.Contains(fts, `"为什"`) || strings.Contains(fts, `"什么"`) {
		t.Fatalf("expected stop bigrams for 为什么 to be filtered, got: %s", fts)
	}
	if !strings.Contains(fts, `"储值"`) {
		t.Fatalf("expected domain bigrams preserved, got: %s", fts)
	}

	// Verify searching by collapsed topic name finds the hidden cards cleanly
	sr, err := v.Search([]string{"big-app", "personal"}, "gate-mqtt", 10, false)
	if err != nil {
		t.Fatalf("Search gate-mqtt: %v", err)
	}
	if len(sr.Hits) < 2 {
		t.Fatalf("expected >=2 gate-mqtt hits, got %+v", sr.Hits)
	}
}

func TestUpsertCardMatchesNearDuplicateTitle(t *testing.T) {
	const original = "网关转发端口8080配置方法"
	const similar = "网关转发端口8080配置说明"
	tests := []struct {
		name, firstTitle, secondTitle, firstKey, secondKey string
		secondType                                         CardType
		merge                                              bool
	}{
		{"near duplicate", original, similar, "one", "two", TypeDecision, true},
		{"different number", original, "网关转发端口9090配置说明", "one", "two", TypeDecision, false},
		{"short", "网关日志配置", "网关日志配置项", "one", "two", TypeDecision, false},
		{"different type", original, similar, "one", "two", TypeRule, false},
		{"existing profile", original, similar, "profile/one", "two", TypeDecision, false},
		{"incoming profile", original, similar, "one", "profile/two", TypeDecision, false},
		{"reordered blocks", "abcdefghijklmno", "klmnoabcdefghij", "one", "two", TypeDecision, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, err := OpenVault(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			now := time.Now()
			first, err := v.UpsertCard(Card{Project: "demo", Type: TypeDecision, TopicKey: tt.firstKey, Title: tt.firstTitle}, false, now)
			if err != nil {
				t.Fatal(err)
			}
			second, err := v.UpsertCard(Card{Project: "demo", Type: tt.secondType, TopicKey: tt.secondKey, Title: tt.secondTitle}, false, now.Add(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			if merged := first.ID == second.ID; merged != tt.merge {
				t.Fatalf("merged = %v, want %v (topics %q and %q)", merged, tt.merge, first.TopicKey, second.TopicKey)
			}
		})
	}
}

func TestHealthCheckFindsNearDuplicateTitles(t *testing.T) {
	v, err := OpenVault(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	now := time.Now()
	for i, card := range []Card{
		{Project: "demo", Type: TypeDecision, TopicKey: "one", Title: "网关转发端口8080配置方法"},
		{Project: "demo", Type: TypeDecision, TopicKey: "two", Title: "初始化配置卡片"},
		// Updating the existing topic directly retains both active cards.
		{Project: "demo", Type: TypeDecision, TopicKey: "two", Title: "网关转发端口8080配置说明"},
		{Project: "demo", Type: TypeDecision, TopicKey: "three", Title: "网关转发端口9090配置说明"},
		{Project: "demo", Type: TypeRule, TopicKey: "four", Title: "网关转发端口8080配置方式"},
		{Project: "demo", Type: TypeDecision, TopicKey: "profile/five", Title: "网关转发端口8080配置手册"},
		{Project: "other", Type: TypeDecision, TopicKey: "six", Title: "网关转发端口8080配置文档"},
	} {
		if _, err := v.UpsertCard(card, false, now.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}

	report, err := v.HealthCheck(14, now)
	if err != nil {
		t.Fatal(err)
	}
	const want = "demo (decision): 网关转发端口8080配置方法 ≈ 网关转发端口8080配置说明"
	if len(report.DuplicateTitles) != 1 || report.DuplicateTitles[0] != want {
		t.Fatalf("DuplicateTitles = %q, want [%q]", report.DuplicateTitles, want)
	}
}

func TestProjectIndexErrorAndRecovery(t *testing.T) {
	v, err := OpenVault(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	card := Card{Project: "demo", TopicKey: "docs/format", Title: "格式要求", Type: TypeRule, Conclusion: "使用统一格式"}
	idx := filepath.Join(v.projectBaseDir(card.Project), "INDEX.md")
	if err := os.MkdirAll(idx, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := v.UpsertCard(card, false, time.Time{}); err == nil || !strings.Contains(err.Error(), "INDEX.md") {
		t.Errorf("missing index write error: %v", err)
	}
	if _, err := v.Sync(); err == nil {
		t.Error("Sync ignored invalid index")
	}
	for _, op := range []string{"sync", "health", "upsert"} {
		if err := os.Remove(idx); err != nil {
			t.Fatal(err)
		}
		if got := v.ReadProjectIndexFast(card.Project); got != "" {
			t.Fatal("fast read should return empty")
		}
		switch op {
		case "sync":
			_, err = v.Sync()
		case "health":
			_, err = v.HealthCheck(14, time.Time{})
		case "upsert":
			_, err = v.UpsertCard(card, false, time.Time{})
		}
		if err != nil || !strings.Contains(v.ReadProjectIndexFast(card.Project), card.Title) {
			t.Fatalf("%s failed to repair missing index: %v", op, err)
		}
	}
}

func TestFailedHookLifecycle(t *testing.T) {
	v, err := OpenVault(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	fh := FailedHook{
		SessionKey: "codex:sk-sessiontest", Project: "demo/sk-projecttest",
		TranscriptPath: "/tmp/sk-pathtest/a.jsonl", CWDHint: "/tmp/sk-cwdtest",
		LastError: "TOKEN=firsttest", Attempts: 42, UpdatedAt: "ignored",
	}
	if err := v.RecordFailedHook(fh); err != nil {
		t.Fatal(err)
	}
	rows, err := v.ListFailedHooks(fh.Project, 0)
	if err != nil || len(rows) != 1 || rows[0].Attempts != 1 {
		t.Fatalf("first record: %+v err=%v", rows, err)
	}
	got := rows[0]
	if got.SessionKey != "codex:[REDACTED]" || got.Project != "demo/[REDACTED]" ||
		got.LastError != "[REDACTED]" || got.TranscriptPath != fh.TranscriptPath || got.CWDHint != fh.CWDHint {
		t.Fatalf("unexpected redaction/path preservation: %+v", got)
	}
	if _, err := time.Parse(time.RFC3339Nano, got.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	if err := v.RecordFailedHook(FailedHook{SessionKey: "other", Project: "alternate"}); err != nil {
		t.Fatal(err)
	}
	fh.TranscriptPath, fh.CWDHint, fh.LastError = "/tmp/b.jsonl", "/workspace", "timeout"
	if err := v.RecordFailedHook(fh); err != nil {
		t.Fatal(err)
	}
	rows, err = v.ListFailedHooks("", 1)
	if err != nil || len(rows) != 1 || rows[0].Attempts != 2 || rows[0].LastError != "timeout" ||
		rows[0].TranscriptPath != fh.TranscriptPath || rows[0].CWDHint != fh.CWDHint {
		t.Fatalf("latest failure: %+v err=%v", rows, err)
	}
	rows, err = v.ListFailedHooks("alternate", 0)
	if err != nil || len(rows) != 1 || rows[0].SessionKey != "other" {
		t.Fatalf("project filter: %+v err=%v", rows, err)
	}
	rep, err := v.HealthCheck(0, time.Time{})
	if err != nil || rep.FailedHooks != 2 {
		t.Fatalf("health: %+v err=%v", rep, err)
	}
	for _, key := range []string{fh.SessionKey, fh.SessionKey, "other"} {
		if err := v.ClearFailedHook(key); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := v.CountFailedHooks(); err != nil || n != 0 {
		t.Fatalf("after clear: count=%d err=%v", n, err)
	}
}

func TestFailedHookWriteContention(t *testing.T) {
	dir := t.TempDir()
	a, err := OpenVault(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := OpenVault(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	fh := FailedHook{SessionKey: "shared", Project: "demo", TranscriptPath: "/tmp/session.jsonl"}

	// Hold an immediate writer transaction and verify actual SQLITE_BUSY
	// on the other handle, without relying on a scheduling delay.
	tx, err := a.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := b.db.Exec("PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	var busy sqlite3.Error
	if err := b.RecordFailedHook(fh); !errors.As(err, &busy) || busy.Code != sqlite3.ErrBusy {
		t.Fatalf("expected writer contention, got %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("PRAGMA busy_timeout=5000"); err != nil {
		t.Fatal(err)
	}

	const workers = 16
	ready := sync.WaitGroup{}
	ready.Add(workers)
	start := make(chan struct{})
	results := make(chan error, workers)
	for i := range workers {
		v := []*Vault{a, b}[i%2]
		go func() {
			ready.Done()
			<-start
			results <- v.RecordFailedHook(fh)
		}()
	}
	ready.Wait()
	close(start)
	for range workers {
		if err := <-results; err != nil {
			t.Errorf("record shared session: %v", err)
		}
	}
	rows, err := a.ListFailedHooks("", 0)
	if err != nil || len(rows) != 1 || rows[0].Attempts != workers {
		t.Fatalf("lost updates: %+v err=%v", rows, err)
	}
}

func TestIndexBudgetIncludesLongRedlines(t *testing.T) {
	v, err := OpenVault(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	for i := range 6 {
		if _, err := v.UpsertCard(Card{
			ID:      fmt.Sprintf("%s%d", strings.Repeat("A", 210), i),
			Project: "rules", TopicKey: fmt.Sprintf("format/rule-%d", i),
			Type: TypeRule, Title: fmt.Sprintf("规则%d", i), Conclusion: strings.Repeat("约束", 40),
		}, false, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(v.projectBaseDir("rules"), "INDEX.md"))
	if err != nil || !utf8.Valid(raw) || utf8.RuneCount(raw) > 1450 {
		t.Fatalf("INDEX.md runes=%d err=%v", utf8.RuneCount(raw), err)
	}
	idx := string(raw)
	hidden := 6 - strings.Count(idx, "- [")
	if hidden < 1 || !strings.Contains(idx, fmt.Sprintf("其余 %d 张卡覆盖主题：format(%d)", hidden, hidden)) || !strings.HasSuffix(idx, "）\n") {
		t.Fatalf("incomplete redline footer: %s", idx)
	}
}

func TestDuplicateCardIDSyncStabilityAndUpsertAtomicity(t *testing.T) {
	v, err := OpenVault(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	now := time.Date(2026, 12, 21, 8, 45, 0, 0, time.UTC)
	// 1. Cross-project duplicate ID on disk
	personalExisting, err := v.UpsertCard(Card{
		ID: "PERS-KEEP-1", Project: "personal", TopicKey: "ui/existing",
		Type: TypeRule, Title: "现有个人规则卡", Conclusion: "原结论",
	}, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.UpsertCard(Card{
		ID: "DUP-CROSS-1", Project: "app", TopicKey: "rule/dup",
		Type: TypeRule, Title: "跨项目重复卡", Conclusion: "app 版本",
	}, false, now); err != nil {
		t.Fatal(err)
	}
	dupPersonal := filepath.Join(v.projectBaseDir("personal"), "cards", "DUP-CROSS-1-dup.md")
	if err := os.MkdirAll(filepath.Dir(dupPersonal), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dupPersonal, []byte("---\nid: DUP-CROSS-1\nproject: personal\ntopic_key: rule/dup\ntype: rule\nstatus: active\nmaturity: confirmed\nupdated_at: \"2026-12-21T08:40:00Z\"\n---\n\n# 跨项目重复卡\n\n## 要点\n- [结论] personal 版本\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := v.Sync(); err != nil {
		t.Fatal(err)
	}
	if changed, err := v.Sync(); err != nil || changed != 0 {
		t.Fatalf("cross-project duplicate ID should not flip-flop on repeated sync: changed=%d err=%v", changed, err)
	}

	// app already owned DUP-CROSS-1 in SQLite, so personal is the conflicting loser.
	var ownerProj string
	if err := v.db.QueryRow(`SELECT project FROM cards WHERE id = ?`, "DUP-CROSS-1").Scan(&ownerProj); err != nil {
		t.Fatal(err)
	}
	if ownerProj != "app" {
		t.Fatalf("expected existing owner app to retain DUP-CROSS-1, got %q", ownerProj)
	}
	loserProj := "personal"

	beforeEntries, err := os.ReadDir(filepath.Join(v.projectBaseDir(loserProj), "cards"))
	if err != nil {
		t.Fatal(err)
	}
	// Upsert in loserProj must fail BEFORE writing any new .md file or archiving existing cards.
	if _, err := v.UpsertCard(Card{
		Project: loserProj, TopicKey: "ui/new-gate", Type: TypeRule,
		Title: "全新商用门禁规则", Conclusion: "不应残留孤儿文件",
	}, false, now.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "DUP-CROSS-1") {
		t.Fatalf("expected descriptive duplicate ID error naming DUP-CROSS-1, got: %v", err)
	}
	afterEntries, err := os.ReadDir(filepath.Join(v.projectBaseDir(loserProj), "cards"))
	if err != nil {
		t.Fatal(err)
	}
	if len(afterEntries) != len(beforeEntries) {
		t.Fatalf("UpsertCard left orphan files after sync failure: before=%d after=%d", len(beforeEntries), len(afterEntries))
	}
	if _, err := v.UpsertCard(Card{
		Project: loserProj, TopicKey: "ui/existing", Type: TypeRule,
		Title: "现有个人规则卡", Conclusion: "尝试替代",
	}, true, now.Add(2*time.Minute)); err == nil || !strings.Contains(err.Error(), "DUP-CROSS-1") {
		t.Fatalf("expected supersede in conflicting project to fail with DUP-CROSS-1, got: %v", err)
	}
	if _, err := os.Stat(personalExisting.FilePath); err != nil {
		t.Fatalf("existing card should not be archived when pre-sync fails: %v", err)
	}
	if archEntries, err := os.ReadDir(filepath.Join(v.projectBaseDir(loserProj), "archive")); err == nil && len(archEntries) != 0 {
		t.Fatalf("archive should remain empty on failed supersede, got %d files", len(archEntries))
	}

	// 2. Same-project cards/ vs archive/ duplicate ID: active card must win and stay stable.
	sameActive, err := v.UpsertCard(Card{
		ID: "DUP-ARCH-1", Project: "demo", TopicKey: "arch/same",
		Type: TypeDecision, Title: "活跃架构决策", Conclusion: "当前生效版本",
	}, false, now)
	if err != nil {
		t.Fatal(err)
	}
	archCopy := filepath.Join(v.projectBaseDir("demo"), "archive", filepath.Base(sameActive.FilePath))
	if err := os.MkdirAll(filepath.Dir(archCopy), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archCopy, []byte("---\nid: DUP-ARCH-1\nproject: demo\ntopic_key: arch/same\ntype: decision\nstatus: superseded\nmaturity: confirmed\nupdated_at: \"2026-12-20T08:00:00Z\"\n---\n\n# 历史归档版本\n\n## 要点\n- [结论] 旧归档版本\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Sync(); err != nil {
		t.Fatal(err)
	}
	if changed, err := v.Sync(); err != nil || changed != 0 {
		t.Fatalf("same-project cards/archive duplicate should not flip-flop: changed=%d err=%v", changed, err)
	}
	var status, rel string
	if err := v.db.QueryRow(`SELECT status, rel_path FROM cards WHERE id = ?`, "DUP-ARCH-1").Scan(&status, &rel); err != nil {
		t.Fatal(err)
	}
	if status != string(StatusActive) || !strings.Contains(rel, "/cards/") {
		t.Fatalf("expected active cards/ file to win over archive/, got status=%q rel=%q", status, rel)
	}
	if _, err := v.UpsertCard(Card{
		Project: "demo", TopicKey: "arch/other", Type: TypeDecision,
		Title: "同项目其他新卡", Conclusion: "应允许正常写入",
	}, false, now.Add(3*time.Minute)); err != nil {
		t.Fatalf("same-project archive shadow should not block unrelated writes: %v", err)
	}
	// Simulate legacy DB state where archive/ had evicted cards/ before this fix:
	// Sync must restore active cards/ over archive/ and stay stable.
	if _, err := v.db.Exec(`UPDATE cards SET status = 'superseded', rel_path = ? WHERE id = ?`,
		"projects/demo/archive/"+filepath.Base(sameActive.FilePath), "DUP-ARCH-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := v.db.QueryRow(`SELECT status, rel_path FROM cards WHERE id = ?`, "DUP-ARCH-1").Scan(&status, &rel); err != nil {
		t.Fatal(err)
	}
	if status != string(StatusActive) || !strings.Contains(rel, "/cards/") {
		t.Fatalf("expected Sync to restore active cards/ over stale archive row, got status=%q rel=%q", status, rel)
	}

	// 3. HealthCheck surfaces both cross-project and cards/archive duplicate IDs.
	hr, err := v.HealthCheck(14, now.Add(4*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(hr.DuplicateIDs) != 2 ||
		!strings.Contains(strings.Join(hr.DuplicateIDs, "\n"), "DUP-CROSS-1") ||
		!strings.Contains(strings.Join(hr.DuplicateIDs, "\n"), "DUP-ARCH-1") {
		t.Fatalf("expected HealthCheck DuplicateIDs to report DUP-CROSS-1 and DUP-ARCH-1, got: %v", hr.DuplicateIDs)
	}

	// 4. After removing both duplicate files, HealthCheck clears and loserProj writes succeed.
	if err := os.Remove(dupPersonal); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(archCopy); err != nil {
		t.Fatal(err)
	}
	hrAfter, err := v.HealthCheck(14, now.Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(hrAfter.DuplicateIDs) != 0 {
		t.Fatalf("expected 0 DuplicateIDs after cleanup, got: %v", hrAfter.DuplicateIDs)
	}
	if _, err := v.UpsertCard(Card{
		Project: loserProj, TopicKey: "ui/new-gate", Type: TypeRule,
		Title: "全新商用门禁规则", Conclusion: "清理重复后应成功写入",
	}, false, now.Add(6*time.Minute)); err != nil {
		t.Fatalf("expected UpsertCard in %s to succeed after duplicate cleanup: %v", loserProj, err)
	}

	// 5. Project named "archive" must not misclassify its cards/ as archive/.
	archProjCard, err := v.UpsertCard(Card{
		ID: "ARCH-PROJ-1", Project: "archive", TopicKey: "rule/active",
		Type: TypeRule, Title: "名为 archive 的项目活跃卡", Conclusion: "活跃结论",
	}, false, now.Add(7*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	archProjDup := filepath.Join(v.projectBaseDir("archive"), "archive", filepath.Base(archProjCard.FilePath))
	if err := os.WriteFile(archProjDup, []byte("---\nid: ARCH-PROJ-1\nproject: archive\ntopic_key: rule/active\ntype: rule\nstatus: superseded\nmaturity: confirmed\nupdated_at: \"2026-12-20T08:00:00Z\"\n---\n\n# 旧归档\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, err := v.UpsertCard(Card{
		Project: "archive", TopicKey: "rule/second", Type: TypeRule,
		Title: "archive 项目第二张卡", Conclusion: "不应误判活跃卡为归档",
	}, false, now.Add(8*time.Minute)); err != nil {
		t.Fatalf("project named archive should keep active cards/ distinct from archive/: %v", err)
	}
	if err := v.db.QueryRow(`SELECT status, rel_path FROM cards WHERE id = ?`, "ARCH-PROJ-1").Scan(&status, &rel); err != nil {
		t.Fatal(err)
	}
	if status != string(StatusActive) || rel != "projects/archive/cards/"+filepath.Base(archProjCard.FilePath) {
		t.Fatalf("project named archive misclassified: status=%q rel=%q", status, rel)
	}
}

func TestSessionTurnCountMigratesLegacyLedger(t *testing.T) {
	root := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(root, "index.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
CREATE TABLE ingested_sessions (
	session_key TEXT PRIMARY KEY, source TEXT NOT NULL, project TEXT NOT NULL,
	file_path TEXT NOT NULL, content_hash TEXT NOT NULL,
	cards_created INTEGER NOT NULL DEFAULT 0, processed_at TEXT NOT NULL
);
INSERT INTO ingested_sessions VALUES ('sample', 'test', 'demo', 'sample.json', 'original', 2, '2026-12-01T00:00:00Z');
`)
	closeErr := db.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("create legacy ledger: %v, close: %v", err, closeErr)
	}

	v, err := OpenVault(root)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	checkCount := func(key string, want int) {
		t.Helper()
		if got, err := v.LastSessionTurnCount(key); err != nil || got != want {
			t.Fatalf("turn count for %q = %d, %v, want %d", key, got, err, want)
		}
	}
	checkCount("missing", 0)
	checkCount("sample", 0)
	if ok, err := v.IsSessionIngested("sample", "original"); err != nil || !ok {
		t.Fatalf("legacy entry missing: %v, %v", ok, err)
	}
	for _, turns := range []int{8, 12, 0, -1} {
		if err := v.MarkSessionIngestedTurns("sample", "test", "demo", "sample.json", "updated", 1, turns); err != nil {
			t.Fatal(err)
		}
		want := turns
		if want <= 0 {
			want = 12
		}
		checkCount("sample", want)
	}
	if err := v.MarkSessionIngested("sample", "test", "demo", "sample.json", "latest", 1); err != nil {
		t.Fatal(err)
	}
	checkCount("sample", 12)
	if err := v.MarkSessionIngestedTurns("new", "test", "demo", "new.json", "new", 1, 4); err != nil {
		t.Fatal(err)
	}
	checkCount("new", 4)
}

func TestUpsertCardSuppressesUpdatesWithoutMaterialChanges(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Card)
		action string
	}{
		{"empty update", func(c *Card) { c.Reason = "" }, "unchanged"},
		{"normalized title", func(c *Card) { c.Title = "网关，转发端口配置。" }, "unchanged"},
		{"similar conclusion", func(c *Card) { c.Conclusion += "即可" }, "unchanged"},
		{"polarity flip prefix", func(c *Card) { c.Conclusion = "不" + c.Conclusion }, "refined"},
		{"changed number", func(c *Card) { c.Conclusion = strings.Replace(c.Conclusion, "8080", "9090", 1) }, "refined"},
		{"maturity upgrade", func(c *Card) { c.Maturity = MaturityConfirmed }, "refined"},
		{"added exclusion", func(c *Card) { c.Excluded = "避免配置重复监听" }, "refined"},
		{"added reason", func(c *Card) { c.Reason += "，减少重复配置" }, "refined"},
		{"added notes", func(c *Card) { c.ExtraBody = "## 备注\n检查监听状态" }, "refined"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, err := OpenVault(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			input := Card{
				Project: "demo", TopicKey: "gateway", Type: TypeDecision, Maturity: MaturityDiscussed,
				Title: "网关转发端口配置", Conclusion: "将本地网关转发端口配置为8080并重新加载服务确认监听正常",
				Reason: "沿用默认端口",
			}
			original, err := v.UpsertCard(input, false, now)
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(original.FilePath)
			if err != nil {
				t.Fatal(err)
			}
			tt.change(&input)
			result, err := v.UpsertCard(input, false, now.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if result.ID != original.ID || result.FilePath != original.FilePath || result.LastAction != tt.action {
				t.Fatalf("unexpected update result: %+v", result)
			}
			var updatedAt string
			if err := v.db.QueryRow(`SELECT updated_at FROM cards WHERE id = ?`, original.ID).Scan(&updatedAt); err != nil {
				t.Fatal(err)
			}
			wantUpdated := now.Add(time.Hour).Format(time.RFC3339)
			if tt.action == "unchanged" {
				wantUpdated = original.UpdatedAt
				after, err := os.Stat(result.FilePath)
				if err != nil {
					t.Fatal(err)
				}
				if !after.ModTime().Equal(before.ModTime()) || result.Reason != original.Reason {
					t.Fatal("unchanged update modified the original card")
				}
			}
			if updatedAt != wantUpdated || result.UpdatedAt != wantUpdated {
				t.Fatalf("SQLite updated_at = %q, result updated_at = %q, want %q", updatedAt, result.UpdatedAt, wantUpdated)
			}
		})
	}
}
