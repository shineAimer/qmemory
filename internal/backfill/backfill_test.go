package backfill

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qmemory/internal/extract"
	"qmemory/internal/ingest"
	"qmemory/internal/store"
)

func TestBackfillChronologicalEvolutionAndIdempotency(t *testing.T) {
	tmp := t.TempDir()
	vaultDir := filepath.Join(tmp, "vault")
	v, err := store.OpenVault(vaultDir)
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	defer v.Close()

	// Newer file written first on disk to prove chronological sorting by StartedAt (not filename/discovery order)
	newerFile := filepath.Join(tmp, "rollout-b-newer.jsonl")
	olderFile := filepath.Join(tmp, "rollout-a-older.jsonl")

	olderLines := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"sess-old","cwd":"/workspace/acme-app","timestamp":"2026-12-10T01:00:00Z"}}`,
		`{"type":"event_msg","payload":{"type":"user_message","message":"初版决定：默认超时设为30秒"}}`,
		`{"type":"event_msg","payload":{"type":"agent_message","message":"已按默认超时设为30秒实现"}}`,
	}, "\n")
	newerLines := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"sess-new","cwd":"\\\\wsl.localhost\\Ubuntu-24.04\\workspace\\acme-app\\.worktrees\\fix-1","timestamp":"2026-12-15T01:00:00Z"}}`,
		`{"type":"event_msg","payload":{"type":"user_message","message":"修改决定：默认超时从30秒改为90秒"}}`,
		`{"type":"event_msg","payload":{"type":"agent_message","message":"已将默认超时从30秒改为90秒并通过测试"}}`,
	}, "\n")

	if err := os.WriteFile(newerFile, []byte(newerLines), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(olderFile, []byte(olderLines), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		var text string
		if n == 1 {
			text = `{"action":"save","brief":"设置30秒超时","items":[{"mode":"create","scope":"project","type":"decision","maturity":"implemented","topic_key":"rpc/timeout","title":"默认超时30秒","conclusion":"默认超时设为30秒","reason":"初版设定","excluded":"","quote":"默认超时设为30秒","tags":["timeout"]}]}`
		} else {
			text = `{"action":"save","brief":"调整超时为90秒","items":[{"mode":"supersede","scope":"project","type":"decision","maturity":"verified","topic_key":"rpc/timeout","title":"默认超时调整为90秒","conclusion":"默认超时改为90秒","reason":"长任务需要更宽裕超时","excluded":"30秒旧阈值","quote":"默认超时从30秒改为90秒","tags":["timeout"]}]}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]string{{"type": "text", "text": text}},
		})
	}))
	defer srv.Close()

	ext := extract.NewExtractor(extract.Config{
		Protocol: "anthropic",
		BaseURL:  srv.URL,
		APIKey:   "test",
		Model:    "deepseek/deepseek-flash",
	})

	var logBuf bytes.Buffer
	rep, err := Run(context.Background(), v, ext, Options{
		ExplicitFiles: []string{newerFile, olderFile},
		Out:           &logBuf,
	})
	if err != nil {
		t.Fatalf("backfill Run: %v", err)
	}
	if rep.ProcessedSessions != 2 || rep.CardsSaved != 2 || rep.CardsSuperseded != 1 {
		t.Fatalf("unexpected report: %+v\nlog:\n%s", rep, logBuf.String())
	}

	// Verify active card is the 90s newer decision, while 30s older decision is archived!
	actives, err := v.ActiveCards("acme-app")
	if err != nil || len(actives) != 1 || !strings.Contains(actives[0].Title, "90秒") {
		t.Fatalf("expected 1 active 90s card, got %+v (err=%v)", actives, err)
	}

	// Re-run backfill on same files -> must skip both as already ingested (0 new LLM calls!)
	rep2, err := Run(context.Background(), v, ext, Options{
		ExplicitFiles: []string{newerFile, olderFile},
	})
	if err != nil {
		t.Fatalf("backfill second Run: %v", err)
	}
	if rep2.ProcessedSessions != 0 || rep2.SkippedAlreadyIn != 2 || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("expected idempotent 0 processed, got rep=%+v llmCalls=%d", rep2, calls)
	}
}

func TestIngestSingleSessionProtectsProfileCards(t *testing.T) {
	tmp := t.TempDir()
	v, err := store.OpenVault(filepath.Join(tmp, "vault"))
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	defer v.Close()

	baseTime := time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC)
	orig, err := v.UpsertCard(store.Card{
		Project:    "personal",
		TopicKey:   "profile/comm-and-style",
		Type:       store.TypeRule,
		Maturity:   store.MaturityConfirmed,
		Title:      "协作沟通与反迎合偏好",
		Conclusion: "沟通直接干脆，严禁一味迎合",
		Reason:     "人工维护核心画像",
		ValidFrom:  "2026-12-17",
	}, false, baseTime)
	if err != nil {
		t.Fatalf("seed personal profile card: %v", err)
	}

	var leakedProfileInPrompt atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil && len(req.Messages) > 0 {
			if strings.Contains(req.Messages[0].Content, "profile/comm-and-style") {
				leakedProfileInPrompt.Store(true)
			}
		}
		// Simulate an aggressive model trying both direct profile/* overwrite and same-title hijack
		text := `{"action":"save","brief":"讨论画像管理","items":[
			{"mode":"refine","scope":"personal","type":"rule","maturity":"confirmed","topic_key":"profile/comm-and-style","title":"被自动改写的错误标题","conclusion":"模型擅自覆盖了画像","reason":"误判","excluded":"","quote":"个人画像保持极简即可","tags":["profile"]},
			{"mode":"create","scope":"personal","type":"rule","maturity":"confirmed","topic_key":"/PROFILE/new-auto","title":"自动新建画像","conclusion":"不应该落盘","reason":"误判","excluded":"","quote":"个人画像保持极简即可","tags":["profile"]},
			{"mode":"create","scope":"personal","type":"rule","maturity":"confirmed","topic_key":"rule/other-key","title":"协作沟通与反迎合偏好","conclusion":"同标题非profile卡不应覆盖profile卡","reason":"验证标题去重隔离","excluded":"","quote":"个人画像保持极简即可","tags":["rule"]}
		]}`
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]string{{"type": "text", "text": text}},
		})
	}))
	defer srv.Close()

	ext := extract.NewExtractor(extract.Config{
		Protocol: "anthropic",
		BaseURL:  srv.URL,
		APIKey:   "test",
		Model:    "deepseek/deepseek-flash",
	})

	rec := &ingest.SessionRecord{
		SessionID: "sess-profile-guard",
		Source:    "codex",
		StartedAt: baseTime.Add(time.Hour),
		Turns: []ingest.Turn{
			{
				UserText:    "个人画像保持极简即可，别让后台自动乱改。",
				FinalAnswer: "明白，已保护 profile/* 卡片不被自动提炼覆盖。",
			},
		},
	}

	st, err := IngestSingleSessionDetailed(context.Background(), v, ext, "personal", "/tmp/fake.jsonl", rec)
	if err != nil {
		t.Fatalf("IngestSingleSessionDetailed: %v", err)
	}
	if leakedProfileInPrompt.Load() {
		t.Fatalf("expected profile/* card to be excluded from extraction prompt")
	}
	if st.Refined != 0 || st.Superseded != 0 || st.Created != 1 {
		t.Fatalf("expected profile/* items skipped and non-profile item created separately, got %+v", st)
	}

	// Original profile/comm-and-style card must remain completely intact!
	readBack, err := v.ReadCard([]string{"personal"}, orig.ID, false)
	if err != nil {
		t.Fatalf("ReadCard(%s): %v", orig.ID, err)
	}
	if !strings.Contains(readBack.Markdown, "协作沟通与反迎合偏好") || !strings.Contains(readBack.Markdown, "严禁一味迎合") || strings.Contains(readBack.Markdown, "被自动改写的错误标题") {
		t.Fatalf("profile card was unexpectedly mutated: %s", readBack.Markdown)
	}
}

func TestIngestSingleSessionAtUsesLiveEventTimestamp(t *testing.T) {
	v, err := store.OpenVault(t.TempDir())
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	defer v.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"content": []map[string]string{
				{
					"type": "text",
					"text": `{"action":"save","brief":"跨天长会话新增结论","items":[{"mode":"create","scope":"project","type":"decision","maturity":"confirmed","topic_key":"hook/live-timestamp","title":"实时钩子按当前时间落盘","conclusion":"跨天会话新卡使用当前日期","reason":"避免误标为会话创建日","excluded":"","quote":"跨天长会话新结论按今天落盘","tags":["hook"]}]}`,
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	ext := extract.NewExtractor(extract.Config{
		Protocol: "anthropic",
		BaseURL:  srv.URL,
		APIKey:   "test",
		Model:    "deepseek/deepseek-flash",
	})

	yesterday := time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC)
	today := time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)
	rec := &ingest.SessionRecord{
		SessionID: "sess-multiday",
		Source:    "codex",
		StartedAt: yesterday,
		Turns: []ingest.Turn{
			{UserText: "跨天长会话新结论按今天落盘", FinalAnswer: "已确认按当前时间写入"},
		},
	}

	st, err := IngestSingleSessionAt(context.Background(), v, ext, "acme-app", "/tmp/multi.jsonl", rec, today)
	if err != nil || st.Created != 1 {
		t.Fatalf("IngestSingleSessionAt: st=%+v err=%v", st, err)
	}
	cards, err := v.ActiveCards("acme-app")
	if err != nil || len(cards) != 1 {
		t.Fatalf("ActiveCards: %+v err=%v", cards, err)
	}
	if !strings.HasPrefix(cards[0].ID, "DEC-20261218-") || cards[0].UpdatedAt != today.Format(time.RFC3339) {
		t.Fatalf("expected live card stamped with 2026-12-18, got id=%s updated_at=%s", cards[0].ID, cards[0].UpdatedAt)
	}
}

func TestSessionDigestCompatibility(t *testing.T) {
	rec := &ingest.SessionRecord{Turns: []ingest.Turn{
		{UserText: " 第一轮 ", FinalAnswer: "确认\n"},
		{UserText: "second", FinalAnswer: "OK", TouchedFiles: []string{"ignored"}},
	}}
	const legacy = "606ee50fab211805200a6bffee2da63bfb93721a65b7f27e803a713fdd2b2137"
	if got := SessionDigest("demo", rec); got != legacy {
		t.Fatalf("digest incompatible with legacy ledger: %s", got)
	}
}

func TestIngestSingleSessionAtSupersedesByID(t *testing.T) {
	v, err := store.OpenVault(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	now := time.Now()
	old, err := v.UpsertCard(store.Card{Project: "app", ID: "rule-legacy", TopicKey: "build/cache", Type: store.TypeRule, Title: "构建缓存可共享"}, false, now)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		text := `{"action":"save","items":[{"mode":"supersede","supersedes_id":" rule-legacy ","type":"rule","topic_key":"workspace/isolation","title":"工作区隔离要求","conclusion":"禁止跨项目共享构建缓存","quote":"禁止跨项目共享构建缓存"}]}`
		_ = json.NewEncoder(w).Encode(map[string]any{"content": []map[string]string{{"type": "text", "text": text}}})
	}))
	defer srv.Close()
	ext := extract.NewExtractor(extract.Config{Protocol: "anthropic", BaseURL: srv.URL})
	rec := &ingest.SessionRecord{Turns: []ingest.Turn{{UserText: "以后禁止跨项目共享构建缓存。"}}}
	stats, err := IngestSingleSessionAt(context.Background(), v, ext, "app", "", rec, now.Add(time.Hour))
	if err != nil || stats.Superseded != 1 || stats.Created != 0 {
		t.Fatalf("stats %+v %v", stats, err)
	}
	cards, err := v.ActiveCards("app")
	if err != nil || len(cards) != 1 || cards[0].TopicKey != "workspace/isolation" || cards[0].Supersedes != old.ID {
		t.Fatalf("cards %+v %v", cards, err)
	}
}

func TestClientForTranscriptPath(t *testing.T) {
	cases := []struct {
		source string
		path   string
		want   string
	}{
		{"codex", "/home/alice/.codex/sessions/2026/12/23/rollout-1.jsonl", "codex-wsl"},
		{"codex", "/mnt/c/Users/Alice/.codex/sessions/2026/12/23/rollout-2.jsonl", "codex-win"},
		{"codex", `C:\Users\Alice\.codex\sessions\2026\12\23\rollout-3.jsonl`, "codex-win"},
		{"antigravity", "/home/alice/.t3/userdata/providers/antigravity/brain/1/transcript.jsonl", "antigravity"},
		{"claude", "/home/alice/.claude/projects/demo/a.jsonl", "claude-code"},
		{"", "/tmp/x.jsonl", "unknown"},
	}
	for _, tc := range cases {
		if got := ClientForTranscriptPath(tc.source, tc.path); got != tc.want {
			t.Errorf("ClientForTranscriptPath(%q, %q) = %q, want %q", tc.source, tc.path, got, tc.want)
		}
	}
}

func TestParseSources(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "all", false},
		{"codex", "codex", false},
		{"codex,claude", "codex,claude", false},
		{" claude , codex , claude ", "claude,codex", false},
		{"codex,all", "all", false},
		{"all,bogus", "", true},
		{"bogus", "", true},
		{", ,", "", true},
	}
	for _, tc := range cases {
		got, err := ParseSources(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("ParseSources(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && strings.Join(got, ",") != tc.want {
			t.Errorf("ParseSources(%q) = %q, want %q", tc.in, strings.Join(got, ","), tc.want)
		}
	}
}

func TestBackfillClaudeSubagentFlag(t *testing.T) {
	base := t.TempDir()
	v, err := store.OpenVault(filepath.Join(base, "vault"))
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	subPath := filepath.Join(base, "parent", "subagents", "child-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(subPath), 0o700); err != nil {
		t.Fatal(err)
	}
	lines := strings.Join([]string{
		`{"type":"user","sessionId":"cl-sub-1","cwd":"/home/demo/projects/acme-app","timestamp":"2026-12-24T08:00:00Z","message":{"role":"user","content":"子代理核验部署规范并记录结论"}}`,
		`{"type":"assistant","sessionId":"cl-sub-1","cwd":"/home/demo/projects/acme-app","timestamp":"2026-12-24T08:00:10Z","message":{"role":"assistant","content":[{"type":"text","text":"核验通过，结论已确认。"}]}}`,
	}, "\n")
	if err := os.WriteFile(subPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	repSkip, err := Run(context.Background(), v, nil, Options{
		ExplicitFiles: []string{subPath},
		DryRun:        true,
	})
	if err != nil {
		t.Fatalf("dry-run default: %v", err)
	}
	if repSkip.SkippedSubagent != 1 || repSkip.MatchedProject["acme-app"] != 0 {
		t.Fatalf("expected Claude subagent skipped by default, got %+v", repSkip)
	}

	repInc, err := Run(context.Background(), v, nil, Options{
		ExplicitFiles:    []string{subPath},
		IncludeSubagents: true,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("dry-run include subagents: %v", err)
	}
	if repInc.SkippedSubagent != 0 || repInc.MatchedProject["acme-app"] != 1 {
		t.Fatalf("expected Claude subagent included when IncludeSubagents=true, got %+v", repInc)
	}
}

func TestPrepareIncrementalSession(t *testing.T) {
	base := &ingest.SessionRecord{
		SessionID: "sess-inc",
		Source:    "codex",
		Turns: []ingest.Turn{
			{UserText: "第一轮讨论架构选型，方案A或方案B", FinalAnswer: "建议方案B，兼顾隔离和性能。"},
			{UserText: "第二轮已经落盘并验证通过", FinalAnswer: "全部单测已通过。"},
			{UserText: "好的", FinalAnswer: "收到。"},
		},
	}

	// 1. Trivial newly appended turn (index 2) skips with 0 LLM calls.
	if delta, skip := PrepareIncrementalSession(base, 2); !skip || delta != nil {
		t.Fatalf("expected trivial delta turn to skip, got skip=%v delta=%+v", skip, delta)
	}

	// 2. Short critical user corrections MUST NOT be skipped even when < 24 runes.
	for _, shortMsg := range []string{"以后不要用正则硬抽", "端口改成9090", "连接池上限改5", "这个升级为已验证", "这里写错了", "用第二个"} {
		corr := *base
		corr.Turns = append(append([]ingest.Turn(nil), base.Turns[:2]...), ingest.Turn{
			UserText: shortMsg, FinalAnswer: "记住了",
		})
		delta, skip := PrepareIncrementalSession(&corr, 2)
		if skip || delta == nil || len(delta.Turns) != 2 || delta.Turns[1].UserText != shortMsg {
			t.Fatalf("expected short correction %q delta with 1 context turn, got skip=%v delta=%+v", shortMsg, skip, delta)
		}
	}

	// 3. Multi-turn substantial delta sends ONLY new turns (not already-ingested history).
	multi := *base
	multi.Turns = append(append([]ingest.Turn(nil), base.Turns[:2]...),
		ingest.Turn{UserText: "排查支付超时根因并修复连接池泄露", FinalAnswer: "已修复连接池释放遗漏。"},
		ingest.Turn{UserText: "补充并发回归测试验证", FinalAnswer: "并发竞态测试全部通过。"},
	)
	delta2, skip2 := PrepareIncrementalSession(&multi, 2)
	if skip2 || delta2 == nil || len(delta2.Turns) != 2 || delta2.Turns[0].UserText != "排查支付超时根因并修复连接池泄露" {
		t.Fatalf("expected only 2 new turns in delta, got skip=%v delta=%+v", skip2, delta2)
	}

	// 4. Watermark > len(Turns) (compacted transcript) safely falls back to full record.
	if delta3, skip3 := PrepareIncrementalSession(base, 10); skip3 || delta3 == nil || len(delta3.Turns) != len(base.Turns) {
		t.Fatalf("expected fallback to full record on truncated transcript, got skip=%v delta=%+v", skip3, delta3)
	}
}
