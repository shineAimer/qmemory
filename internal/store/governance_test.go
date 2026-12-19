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
	assertVaultContended(t, b)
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

func TestMoveCardExactAndRefreshBothProjects(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Date(2026, 12, 19, 1, 2, 3, 0, time.UTC)
	const body = "---\r\n# 同一标题\r\n\r\n## 自定义章节\r\nproject: original\r\n  保留空白  \r\n"
	const head = "---\r\nproject: personal\r\ntopic_key: demo\r\ncustom: keep\r\nupdated_at: old\r\n"
	src := writeManualCard(t, v, "manual", head+"id: first\r\n"+body)
	sibling := writeManualCard(t, v, "second", head+body)
	if _, err := v.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, err := v.MoveCard("fir", "other", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("partial ID accepted: %v", err)
	}
	got, err := v.MoveCard("first", "other", now)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(v.projectBaseDir("other"), "cards", "manual.md")
	if got.FilePath != dest || got.ID != "first" || got.Project != "other" || got.UpdatedAt != now.Format(time.RFC3339) || got.Status != StatusActive {
		t.Fatalf("moved %+v", got)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) || readMarkdown(t, sibling) != head+body {
		t.Fatalf("source state incorrect: %v", err)
	}
	raw := readMarkdown(t, dest)
	if !strings.HasSuffix(raw, body) || !strings.Contains(raw, "custom: keep\r\n") || strings.Contains(raw, "project: personal") || !strings.Contains(raw, "project: other\r\n") {
		t.Fatalf("manual edit lost %q", raw)
	}
	for _, project := range []string{"personal", "other"} {
		idx := v.ReadProjectIndexFast(project)
		if strings.Contains(idx, "[first]") != (project == "other") || strings.Contains(idx, "[second]") != (project == "personal") {
			t.Fatal(idx)
		}
		cards, err := v.ListCardsSnapshot(project)
		if err != nil || len(cards) != 1 || (cards[0].ID == "first") != (project == "other") {
			t.Fatalf("snapshot %s: %+v %v", project, cards, err)
		}
	}
	if _, err := v.MoveCard("first", "personal", now); err != nil {
		t.Fatal(err)
	}
	if changed, err := v.Sync(); err != nil || changed != 0 {
		t.Fatalf("unreconciled changes=%d err=%v", changed, err)
	}
}

func TestMoveCardGuards(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now()
	old := seedStoreCard(t, v, Card{ID: "old", Project: "app", TopicKey: "demo", Title: "旧方案"}, now)
	active, err := v.UpsertCard(Card{ID: "active", Project: "app", TopicKey: old.TopicKey, Title: "新方案"}, true, now)
	if err != nil {
		t.Fatal(err)
	}
	profile := seedStoreCard(t, v, Card{ID: "profile-id", Project: "personal", TopicKey: "/PROFILE/style", Title: "偏好"}, now)
	before := readMarkdown(t, active.FilePath)
	for _, tc := range []struct{ id, target string }{
		{old.ID, "personal"}, {profile.ID, "app"}, {active.ID, "APP"}, {active.ID, ""}, {active.ID, "../outside"},
	} {
		if _, err := v.MoveCard(tc.id, tc.target, now); err == nil {
			t.Errorf("accepted move of %q to %q", tc.id, tc.target)
		}
	}
	conflict := writeManualCard(t, v, strings.TrimSuffix(filepath.Base(active.FilePath), ".md"), "# 保留现有文件")
	if _, err := v.MoveCard(active.ID, "personal", now); !errors.Is(err, os.ErrExist) || readMarkdown(t, conflict) != "# 保留现有文件" {
		t.Fatalf("destination conflict: %v", err)
	}
	if err := os.Remove(conflict); err != nil {
		t.Fatal(err)
	}
	duplicate := writeManualCard(t, v, "duplicate", "---\nid: active\n---\n# 另一张卡")
	if _, err := v.MoveCard(active.ID, "personal", now); err == nil {
		t.Fatal("allowed duplicate ID in target")
	}
	if err := os.Remove(duplicate); err != nil {
		t.Fatal(err)
	}
	external := t.TempDir()
	if err := os.Symlink(external, v.projectBaseDir("link")); err != nil {
		t.Fatal(err)
	}
	if _, err := v.MoveCard(active.ID, "link", now); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("symlink target: %v", err)
	}
	if entries, err := os.ReadDir(external); err != nil || len(entries) != 0 || readMarkdown(t, active.FilePath) != before {
		t.Fatalf("unexpected writes: %v %v", entries, err)
	}
}

func TestFixSelfSupersededLinks(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now().UTC()
	other := seedStoreCard(t, v, Card{ID: "other", Project: "app", Title: "外部规则", Supersedes: "other"}, now)
	otherBefore := readMarkdown(t, other.FilePath)
	const body = "---\r\n# 手工卡\r\n## 自定义章节\r\nsupersedes: first\r\n"
	active := writeManualCard(t, v, "first", "---\r\nsupersedes: first\r\ncustom: keep\r\n"+body)
	arch := writeManualCard(t, v, "history", "---\nid: old\nsupersedes: 'old'\nsuperseded_by: next\n---\n# 旧规则\n")
	archive := filepath.Join(v.projectBaseDir("personal"), "archive", filepath.Base(arch))
	if err := os.Rename(arch, archive); err != nil {
		t.Fatal(err)
	}
	valid := writeManualCard(t, v, "next", "---\nsupersedes: old\n---\n# 新规则")
	before := readMarkdown(t, valid)
	fixed, err := v.FixSelfSupersededLinks("personal", now)
	if err != nil || strings.Join(fixed, ",") != "first,old" {
		t.Fatalf("fixed=%v err=%v", fixed, err)
	}
	if raw := readMarkdown(t, active); !strings.HasSuffix(raw, body) || !strings.Contains(raw, "custom: keep\r\n") || ParseCardMarkdown(raw, "first", "personal").Supersedes != "" {
		t.Fatalf("active card: %q", raw)
	}
	if readMarkdown(t, other.FilePath) != otherBefore || readMarkdown(t, valid) != before {
		t.Fatal("unrelated card changed")
	}
	cards, err := v.ListCardsSnapshot("personal")
	if err != nil || len(cards) != 3 {
		t.Fatalf("cards=%v err=%v", cards, err)
	}
	for _, c := range cards {
		if c.ID == c.Supersedes || (c.ID == "old" && (c.Status != StatusSuperseded || c.SupersededBy != "next" || c.FilePath != archive)) {
			t.Fatalf("broken indexed history: %+v", c)
		}
	}
	fixed, err = v.FixSelfSupersededLinks("", now)
	if err != nil || strings.Join(fixed, ",") != "other" {
		t.Fatalf("global fixed=%v err=%v", fixed, err)
	}
	if fixed, err := v.FixSelfSupersededLinks("", now.Add(time.Hour)); err != nil || len(fixed) != 0 {
		t.Fatalf("repeat fixed=%v err=%v", fixed, err)
	}
	if plan, err := v.PlanGC("", 14, now); err != nil || len(plan.BrokenLinks) != 0 {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
}

func TestFixSelfSupersededBy(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now().UTC()
	const body = "---\r\n# 自定义章节\r\nsuperseded_by: both\r\n"
	both := writeManualCard(t, v, "both", "---\r\nsupersedes: both\r\nsuperseded_by: both\r\n"+body)
	only := writeManualCard(t, v, "only", "---\nsupersedes: both\nsuperseded_by: 'only'\n---\n# 保留上游")
	fixed, err := v.FixSelfSupersededLinks("", now)
	if err != nil || strings.Join(fixed, ",") != "both,only" {
		t.Fatalf("fixed=%v err=%v", fixed, err)
	}
	a, b := readMarkdown(t, both), readMarkdown(t, only)
	first := ParseCardMarkdown(a, "both", "personal")
	second := ParseCardMarkdown(b, "only", "personal")
	if !strings.HasSuffix(a, body) || first.Supersedes != "" || first.SupersededBy != "" ||
		second.Supersedes != "both" || second.SupersededBy != "" {
		t.Fatal("repair damaged the body or left incorrect links")
	}
	if again, err := v.FixSelfSupersededLinks("", now.Add(time.Hour)); err != nil || len(again) != 0 ||
		a != readMarkdown(t, both) || b != readMarkdown(t, only) {
		t.Fatalf("repeat fixed=%v err=%v", again, err)
	}
}

func assertVaultContended(t *testing.T, b *Vault) {
	t.Helper()
	// Verify b is in its critical section while a holds the process lock,
	// then prove contention on the same file descriptor with nonblocking flock.
	deadline := time.Now().Add(3 * time.Second)
	for b.mu.TryLock() {
		b.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("vault operation did not start")
		}
		runtime.Gosched()
	}
	if err := syscall.Flock(int(b.lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("expected contention: %v", err)
	}
}

func TestMoveAndRepairRecheckAfterLockContention(t *testing.T) {
	dir := t.TempDir()
	a, b := testVaultAt(t, dir), testVaultAt(t, dir)
	now := time.Now()
	path := writeManualCard(t, a, "target", "---\ntopic_key: demo\n---\n# 手工卡")
	if _, err := a.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := a.lockProcess(); err != nil {
		t.Fatal(err)
	}
	defer a.unlockProcess()
	moved := make(chan error, 1)
	go func() {
		_, err := b.MoveCard("target", "app", now)
		moved <- err
	}()
	assertVaultContended(t, b)
	writeManualCard(t, a, "target", "---\ntopic_key: profile/manual\n---\n# 手工卡")
	a.unlockProcess()
	if err := <-moved; err == nil || !strings.Contains(err.Error(), "profile") {
		t.Fatalf("missed profile edit: %v", err)
	}

	if err := a.lockProcess(); err != nil {
		t.Fatal(err)
	}
	type repairResult struct {
		ids []string
		err error
	}
	repaired := make(chan repairResult, 1)
	go func() {
		ids, err := b.FixSelfSupersededLinks("personal", now)
		repaired <- repairResult{ids, err}
	}()
	assertVaultContended(t, b)
	writeManualCard(t, a, "target", "---\ntopic_key: demo\nsupersedes: target\n---\n# 手工卡")
	a.unlockProcess()
	if got := <-repaired; got.err != nil || strings.Join(got.ids, ",") != "target" || strings.Contains(readMarkdown(t, path), "supersedes:") {
		t.Fatalf("missed self link: %+v", got)
	}
}

func TestReadCardByIDKeepsHistoryInProject(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now().UTC()
	seedStoreCard(t, v, Card{ID: "foreign", Project: "app", Title: "其他项目"}, now)
	writeManualCard(t, v, "prev", "---\nsupersedes: foreign\n---\n# 旧版\n")
	writeManualCard(t, v, "cur", "---\nsupersedes: prev\n---\n# 新版\n")
	got, err := v.ReadCardByID(" cur ", true)
	if err != nil || got.ID != "cur" || got.Project != "personal" || !strings.Contains(got.Markdown, "新版") ||
		len(got.History) != 1 || !strings.Contains(got.History[0], "旧版") {
		t.Fatalf("card or history mismatch: %v", err)
	}
	got, err = v.ReadCardByID("cur", false)
	if err != nil || len(got.History) != 0 {
		t.Fatalf("history should be disabled: %v", err)
	}
	if _, err := v.ReadCard([]string{"app"}, "cur", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("project scope check failed: %v", err)
	}
	for _, id := range []string{"", "missing", "../prev"} {
		if _, err := v.ReadCardByID(id, true); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unexpected error for %q: %v", id, err)
		}
	}
}

func TestReadResultRedactsOriginalAndHistory(t *testing.T) {
	result := ReadResult{
		Markdown: "# 正文\n<private>hidden</private>",
		History:  []string{"普通文本", "# 历史\npassword=example"},
	}
	result.redact()
	if result.Markdown != "# 正文\n[REDACTED]" || result.History[0] != "普通文本" || result.History[1] != "# 历史\n[REDACTED]" {
		t.Fatal("expected redaction of both the original and historical Markdown")
	}
}

func TestOpenVaultCanonicalizesSymlinkedAncestorForPromoteAndRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory symlink test")
	}
	base := t.TempDir()
	realDir := filepath.Join(base, "private-var", "vault")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkParent := filepath.Join(base, "var-link")
	if err := os.Symlink(filepath.Join(base, "private-var"), linkParent); err != nil {
		t.Fatal(err)
	}

	v := testVaultAt(t, filepath.Join(linkParent, "vault"))
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	path := writeManualCard(t, v, "first", "---\nid: first\ntopic_key: same\nmaturity: discussed\nupdated_at: 2026-12-01T00:00:00Z\n---\n# 标题\n")
	if _, err := v.Sync(); err != nil {
		t.Fatal(err)
	}

	got, err := v.PromoteCard("first", MaturityConfirmed, now)
	if err != nil {
		t.Fatalf("PromoteCard: %v", err)
	}
	if got.FilePath != path {
		t.Fatalf("PromoteCard FilePath mismatch under symlinked ancestor: got=%q want=%q", got.FilePath, path)
	}
	read, err := v.ReadCard([]string{"personal"}, "first", false)
	if err != nil {
		t.Fatalf("ReadCard: %v", err)
	}
	rel, err := filepath.Rel(v.Root(), read.FilePath)
	if err != nil || strings.HasPrefix(rel, "..") {
		t.Fatalf("ReadCard FilePath escaped v.Root(): root=%q file=%q rel=%q err=%v", v.Root(), read.FilePath, rel, err)
	}
}
