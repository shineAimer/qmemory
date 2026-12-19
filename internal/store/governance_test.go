package store

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"qmemory/internal/ingest"
)

func writeManualCard(t *testing.T, v *Vault, name, raw string) string {
	t.Helper()
	path := filepath.Join(v.Root(), "personal", "cards", name+".md")
	clean, _ := ingest.Redact(raw)
	if err := os.WriteFile(path, []byte(clean), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readMarkdown(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestPlanGCAndPromoteExactCard(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	seedStoreCard(t, v, Card{ID: "other", Project: "demo", Title: "其他项目"}, now.AddDate(0, 0, -30))
	seedStoreCard(t, v, Card{ID: "boundary", Project: "personal", Title: "截止日"}, now.AddDate(0, 0, -14))
	const header = "---\r\ntopic_key: same\r\ncustom: keep\r\nmaturity: discussed\r\n"
	const body = "---\r\n# 相同标题\r\n\r\n## 私人笔记\r\nmaturity: discussed\r\n  保留空白  \r\n"
	path := writeManualCard(t, v, "first", header+"id: first\r\nupdated_at: 2026-12-01T00:00:00Z\r\n"+body)
	second := header + "id: second\r\nupdated_at: malformed\r\nsupersedes: missing\r\n" + body
	sibling := writeManualCard(t, v, "second", second)
	writeManualCard(t, v, "old", "---\nstatus: superseded\nmaturity: discussed\nupdated_at: 2026-11-01T00:00:00Z\nsuperseded_by: other\n---\n# 旧卡")
	plan, err := v.PlanGC("personal", 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if plan.StaleDays != 14 || len(plan.StaleDiscussed) != 1 || plan.StaleDiscussed[0].ID != "first" || len(plan.UnparsedDates) != 1 || plan.UnparsedDates[0].ID != "second" || len(plan.BrokenLinks) != 2 {
		t.Fatalf("unexpected plan %+v", plan)
	}
	all, err := v.PlanGC("", 14, now)
	if err != nil || len(all.StaleDiscussed) != 2 || len(all.BrokenLinks) != 2 {
		t.Fatalf("all projects: %+v %v", all, err)
	}
	if _, err := v.PromoteCard("fir", MaturityVerified, now); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for _, bad := range []CardMaturity{MaturityDiscussed, "not-valid", ""} {
		if _, err := v.PromoteCard("first", bad, now); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	for _, mat := range []CardMaturity{MaturityConfirmed, MaturityImplemented, MaturityVerified} {
		got, err := v.PromoteCard("first", mat, now)
		if err != nil || got.ID != "first" || got.Maturity != mat || got.UpdatedAt != now.Format(time.RFC3339) || got.FilePath != path {
			t.Fatalf("promoted %+v %v", got, err)
		}
		if idx := v.ReadProjectIndexFast("personal"); !strings.Contains(idx, "[first] (decision/"+string(mat)+")") {
			t.Fatal(idx)
		}
	}
	if _, err := v.PromoteCard("first", MaturityConfirmed, now); err == nil {
		t.Fatal("downgrade accepted")
	}
	if got := readMarkdown(t, path); !strings.HasSuffix(got, body) || !strings.Contains(got, "custom: keep\r\n") {
		t.Fatalf("manual edit lost %q", got)
	}
	if readMarkdown(t, sibling) != second {
		t.Fatal("same title/topic sibling changed")
	}
	if after, err := v.PlanGC("personal", 14, now); err != nil || len(after.StaleDiscussed) != 0 {
		t.Fatalf("plan after promotion: %+v %v", after, err)
	}
}

func TestSnapshotAndQuarantine(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now().UTC()
	old := seedStoreCard(t, v, Card{ID: "before", Project: "demo", Title: "旧方案", TopicKey: "same", Conclusion: "旧摘要"}, now)
	current, err := v.UpsertCard(Card{ID: "after", Project: "demo", TopicKey: "same", Type: TypeBugfix, Maturity: MaturityVerified, Title: "新方案", Conclusion: "新摘要"}, true, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	seedStoreCard(t, v, Card{ID: "other", Project: "personal", Title: "个人"}, now)
	idx := filepath.Join(v.projectBaseDir("demo"), "INDEX.md")
	if err := os.Remove(idx); err != nil {
		t.Fatal(err)
	}
	if _, err := v.db.Exec("PRAGMA query_only=ON"); err != nil {
		t.Fatal(err)
	}
	cards, err := v.ListCardsSnapshot("demo")
	if err != nil || len(cards) != 2 {
		t.Fatalf("%+v %v", cards, err)
	}
	for _, c := range cards {
		switch c.ID {
		case old.ID:
			if c.Status != StatusSuperseded || c.SupersededBy != current.ID || c.Summary != "旧摘要" {
				t.Fatalf("%+v", c)
			}
		case current.ID:
			if c.Status != StatusActive || c.Supersedes != old.ID || c.Summary != "新摘要" || c.TopicKey != "same" || c.Type != TypeBugfix || c.Maturity != MaturityVerified || c.UpdatedAt != current.UpdatedAt {
				t.Fatalf("%+v", c)
			}
		default:
			t.Fatalf("project leaked %+v", c)
		}
	}
	if all, err := v.ListCardsSnapshot(""); err != nil || len(all) != 3 {
		t.Fatalf("%+v %v", all, err)
	}
	if _, err := os.Stat(idx); !os.IsNotExist(err) {
		t.Fatalf("snapshot rebuilt INDEX: %v", err)
	}
	if _, err := v.db.Exec("PRAGMA query_only=OFF"); err != nil {
		t.Fatal(err)
	}
	if plan, err := v.PlanGC("", 14, now); err != nil || len(plan.BrokenLinks) != 0 {
		t.Fatalf("valid chain: %+v %v", plan, err)
	}
	if _, err := v.QuarantineCard(old.ID, now); err == nil || !strings.Contains(err.Error(), "supersedes") {
		t.Fatalf("active reference ignored: %v", err)
	}
	if _, err := v.PromoteCard(old.ID, MaturityVerified, now); err == nil {
		t.Fatal("promoted archived card")
	}
	dir := filepath.Join(v.projectBaseDir("demo"), "quarantine")
	if err := os.Symlink(t.TempDir(), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := v.QuarantineCard(current.ID, now); !errors.Is(err, ErrAccessDenied) {
		t.Fatal(err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	before := readMarkdown(t, current.FilePath)
	dest, err := v.QuarantineCard(current.ID, now)
	if err != nil || filepath.Dir(dest) != dir || readMarkdown(t, dest) != before {
		t.Fatalf("dest=%s err=%v", dest, err)
	}
	if _, err := os.Stat(current.FilePath); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if idx := readMarkdown(t, idx); !strings.Contains(idx, "(暂无已提炼卡片)") || strings.Contains(idx, current.ID) {
		t.Fatal(idx)
	}
	if got, err := v.ListCardsSnapshot("demo"); err != nil || len(got) != 1 || got[0].ID != old.ID {
		t.Fatalf("%+v %v", got, err)
	}
	if got, err := v.Search([]string{"demo"}, "新摘要", 3, true); err != nil || len(got.Hits) != 1 || got.Hits[0].ID != old.ID {
		t.Fatalf("search after quarantine %+v %v", got, err)
	}
}

func TestGovernanceLockContention(t *testing.T) {
	dir := t.TempDir()
	a, b := testVaultAt(t, dir), testVaultAt(t, dir)
	now := time.Now()
	card := seedStoreCard(t, a, Card{ID: "target", Project: "personal", Title: "待定"}, now)
	if err := a.lockProcess(); err != nil {
		t.Fatal(err)
	}
	defer a.unlockProcess()
	results := make(chan error, 2)
	go func() { _, err := b.QuarantineCard(card.ID, now); results <- err }()
	// Verify b is in its critical section while a holds the process lock,
	// then prove contention on the same file descriptor with nonblocking flock.
	deadline := time.Now().Add(3 * time.Second)
	for b.mu.TryLock() {
		b.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("quarantine did not start")
		}
		runtime.Gosched()
	}
	if err := syscall.Flock(int(b.lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("expected contention: %v", err)
	}
	ref := writeManualCard(t, a, "new", "---\nid: new\nsupersedes: target\n---\n# 仍在引用")
	a.unlockProcess()
	if err := <-results; err == nil || !strings.Contains(err.Error(), "supersedes") {
		t.Fatalf("stale reference check: %v", err)
	}
	if err := os.Remove(ref); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	for _, v := range []*Vault{a, b} {
		go func() { <-start; _, err := v.QuarantineCard(card.ID, now); results <- err }()
	}
	close(start)
	var successes int
	for range 2 {
		if err := <-results; err == nil {
			successes++
		} else if !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
	if successes != 1 {
		t.Fatalf("quarantined %d times", successes)
	}
}
