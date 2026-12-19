package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExplicitSupersedeAcrossTopics(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now()
	old := seedStoreCard(t, v, Card{ID: "old", Project: "app", TopicKey: "rpc/default", Title: "调用默认值", Conclusion: "原策略"}, now)
	other := seedStoreCard(t, v, Card{ID: "other", Project: "app", TopicKey: "net/retry", Title: "重试策略"}, now)
	before := readMarkdown(t, other.FilePath)
	in := Card{ID: "new", Project: "app", TopicKey: other.TopicKey, Title: other.Title, Type: TypeRule, TargetSupersedeID: " old "}
	data, err := json.Marshal(in)
	if err != nil || strings.Contains(string(data), "old") {
		t.Fatalf("transient hint exposed: %s %v", data, err)
	}
	got, err := v.UpsertCard(in, true, now.Add(time.Hour))
	if err != nil || got.LastAction != "superseded" || got.Supersedes != old.ID || got.TopicKey != in.TopicKey || got.TargetSupersedeID != "" {
		t.Fatalf("successor %+v, err %v", got, err)
	}
	if readMarkdown(t, other.FilePath) != before {
		t.Fatal("topic match took precedence over explicit target")
	}
	if _, err := os.Stat(old.FilePath); !os.IsNotExist(err) {
		t.Fatalf("original still active: %v", err)
	}
	archived := filepath.Join(v.projectBaseDir("app"), "archive", filepath.Base(old.FilePath))
	prior := ParseCardMarkdown(readMarkdown(t, archived), "", "")
	if prior.Status != StatusSuperseded || prior.SupersededBy != got.ID || prior.Conclusion != old.Conclusion {
		t.Fatalf("archive %+v", prior)
	}
	cards, err := v.ListCardsSnapshot("app")
	if err != nil || len(cards) != 3 {
		t.Fatalf("snapshot %+v %v", cards, err)
	}
	for _, c := range cards {
		switch c.ID {
		case old.ID:
			if c.FilePath != archived || c.Status != StatusSuperseded || c.SupersededBy != got.ID {
				t.Fatalf("indexed archive %+v", c)
			}
		case got.ID:
			if c.Supersedes != old.ID || c.Status != StatusActive {
				t.Fatalf("indexed successor %+v", c)
			}
		}
	}
}

func TestExplicitSupersedeGuardsAndFallback(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now()
	profile := seedStoreCard(t, v, Card{Project: "personal", ID: "profile-id", TopicKey: "/PROFILE/style", Title: "人工偏好"}, now)
	foreign := seedStoreCard(t, v, Card{Project: "app", ID: "foreign", TopicKey: "test/key", Title: "外部规则"}, now)
	original := seedStoreCard(t, v, Card{Project: "personal", ID: "original", TopicKey: "test/key", Title: "旧策略"}, now)
	prev := original
	for _, target := range []string{profile.ID, foreign.ID, original.ID, "missing"} {
		got, err := v.UpsertCard(Card{Project: "personal", ID: "next-" + target, TopicKey: prev.TopicKey, Title: "新策略", TargetSupersedeID: target}, true, now)
		if err != nil || got.Supersedes != prev.ID {
			t.Fatalf("target=%s expected fallback to %s, got %+v %v", target, prev.ID, got, err)
		}
		prev = got
	}
	got := seedStoreCard(t, v, Card{Project: "personal", TopicKey: "different", Title: "另建", TargetSupersedeID: prev.ID}, now)
	if got.LastAction != "created" || got.Supersedes != "" {
		t.Fatalf("target used outside supersede: %+v", got)
	}
	for _, c := range []*Card{foreign, profile, prev} {
		if parsed := ParseCardMarkdown(readMarkdown(t, c.FilePath), "", ""); parsed.Status != StatusActive || parsed.SupersededBy != "" {
			t.Fatalf("unrelated card changed: %+v", parsed)
		}
	}
}

func TestProjectWritesLeaveUnrelatedDriftForFullSync(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now()
	foreign := seedStoreCard(t, v, Card{Project: "other", ID: "foreign", Title: "外部项目"}, now)
	idx := filepath.Join(v.projectBaseDir("other"), "INDEX.md")
	if err := os.Remove(foreign.FilePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(idx); err != nil {
		t.Fatal(err)
	}
	c := Card{Project: "app", ID: "local", TopicKey: "config", Title: "配置"}
	seedStoreCard(t, v, c, now)
	c.Conclusion = "更新配置"
	seedStoreCard(t, v, c, now)
	if _, err := v.PromoteCard(c.ID, MaturityVerified, now); err != nil {
		t.Fatal(err)
	}
	if _, err := v.QuarantineCard(c.ID, now); err != nil {
		t.Fatal(err)
	}
	if rows, err := v.ListCardsSnapshot(""); err != nil || len(rows) != 1 || rows[0].ID != foreign.ID {
		t.Fatalf("unexpected rows before global sync: %+v %v", rows, err)
	}
	if _, err := os.Stat(idx); !os.IsNotExist(err) {
		t.Fatalf("unrelated index touched: %v", err)
	}
	if _, err := v.Sync(); err != nil {
		t.Fatal(err)
	}
	if rows, err := v.ListCardsSnapshot(""); err != nil || len(rows) != 0 || strings.Contains(readMarkdown(t, idx), foreign.ID) {
		t.Fatalf("global sync failed: %+v %v", rows, err)
	}
}

func TestProgressNoiseTitle(t *testing.T) {
	for _, title := range []string{"导出功能已落地", "登录模块已完成。", "客户端已通过回归", "任务排期顺延", "原型已完成并通过回归测试", "接口回归测试通过"} {
		if !IsProgressNoiseTitle(TypeDecision, title, "  ") {
			t.Errorf("missed progress report %q", title)
		}
		for _, typ := range []CardType{TypeRule, TypeCorrection, TypeBugfix} {
			if IsProgressNoiseTitle(typ, title, "") {
				t.Errorf("dropped %s: %s", typ, title)
			}
		}
		if IsProgressNoiseTitle(TypeDecision, title, "排除旧版本") {
			t.Errorf("dropped rejected alternative: %s", title)
		}
	}
	for _, title := range []string{"避免重复扣费的补丁已落地", "禁止跨区访问已落地", "原因调查已完成", "根因分析已完成", "不采用旧方案已落地", "弃用旧接口已完成", "订单状态改为已完成", "已完成订单不可取消", "上传改用分片传输"} {
		if IsProgressNoiseTitle(TypeDecision, title, "") {
			t.Errorf("dropped decision %q", title)
		}
	}
}

func TestPlanGCProgressNoiseReadsExclusions(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now()
	report := seedStoreCard(t, v, Card{Project: "app", TopicKey: "release", Maturity: MaturityVerified, Title: "导出功能已落地"}, now)
	before := readMarkdown(t, report.FilePath)
	seedStoreCard(t, v, Card{Project: "app", TopicKey: "db", Title: "数据迁移已完成", Excluded: "旧方案不兼容"}, now)
	seedStoreCard(t, v, Card{Project: "app", TopicKey: "ops", Title: "运维排期顺延", Type: TypeRule}, now)
	old := seedStoreCard(t, v, Card{Project: "app", TopicKey: "auth", Title: "登录模块已通过回归"}, now)
	if _, err := v.UpsertCard(Card{Project: "app", TopicKey: old.TopicKey, Title: "登录凭证改用短期令牌"}, true, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	plan, err := v.PlanGC("app", 14, now)
	if err != nil || len(plan.ProgressNoise) != 1 || plan.ProgressNoise[0].ID != report.ID {
		t.Fatalf("plan %+v, err %v", plan, err)
	}
	if readMarkdown(t, report.FilePath) != before {
		t.Fatal("GC plan mutated the report")
	}
}

func TestScopedWriteRejectsForeignIDBeforeArchiving(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now()
	foreign := seedStoreCard(t, v, Card{Project: "other", ID: "foreign", Title: "其他项目"}, now)
	local := seedStoreCard(t, v, Card{Project: "app", ID: "local", Title: "当前配置"}, now)
	in := Card{Project: "app", ID: foreign.ID, TopicKey: "new", Title: "新配置", TargetSupersedeID: local.ID}
	if _, err := v.UpsertCard(in, true, now); err == nil {
		t.Fatal("allowed a conflicting ID")
	}
	if _, err := os.Stat(local.FilePath); err != nil {
		t.Fatalf("original archived despite conflict: %v", err)
	}
	if _, err := os.Stat(filepath.Join(v.projectBaseDir("app"), "cards", SafeFilename(in.ID, in.TopicKey))); !os.IsNotExist(err) {
		t.Fatalf("conflicting file exists: %v", err)
	}
}

func TestSupersedeSameEventTimeDoesNotLinkToSelf(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now()
	in := Card{Project: "app", TopicKey: "local", Title: "配置"}
	prev := seedStoreCard(t, v, in, now)
	in.TargetSupersedeID = prev.ID
	got, err := v.UpsertCard(in, true, now)
	if err != nil || got.ID == prev.ID || got.Supersedes != prev.ID {
		t.Fatalf("invalid successor %+v %v", got, err)
	}
}
