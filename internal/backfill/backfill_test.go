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

func TestIngestSingleSessionEvolvesPersonalProfileFromProjectSession(t *testing.T) {
	tmp := t.TempDir()
	v, err := store.OpenVault(filepath.Join(tmp, "vault"))
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	defer v.Close()

	baseTime := time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC)
	if _, err := v.UpsertCard(store.Card{
		Project:    "personal",
		TopicKey:   "profile/current-focus",
		Type:       store.TypeDecision,
		Maturity:   store.MaturityConfirmed,
		Title:      "考前主线与三级考试",
		Conclusion: "2027年1月16日参加人工智能训练师三级考试",
		Reason:     "硬截止日优先",
		ValidFrom:  "2026-12-17",
	}, false, baseTime); err != nil {
		t.Fatalf("seed personal profile card: %v", err)
	}

	var sawProfileInPrompt atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil && len(req.Messages) > 0 {
			if strings.Contains(req.Messages[0].Content, "topic_key=profile/current-focus") {
				sawProfileInPrompt.Store(true)
			}
		}
		text := `{"action":"save","brief":"更新阶段学习主线","items":[{"mode":"supersede","scope":"personal","type":"decision","maturity":"confirmed","topic_key":"profile/current-focus","title":"考后主线切换为系统架构","conclusion":"人工智能训练师三级已考完，下阶段主攻系统架构与Agent复盘","reason":"阶段切换","excluded":"考前冲刺阶段","quote":"三级考试考完了，下阶段主攻系统架构","tags":["profile"]}]}`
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
		SessionID: "sess-profile-update",
		Source:    "codex",
		StartedAt: baseTime.Add(30 * 24 * time.Hour),
		Turns: []ingest.Turn{
			{
				UserText:    "顺便说一句，三级考试考完了，下阶段主攻系统架构和 Agent 复盘。",
				FinalAnswer: "恭喜考完，后续按系统架构与 Agent 复盘方向配合。",
			},
		},
	}

	st, err := IngestSingleSessionDetailed(context.Background(), v, ext, "acme-app", "/tmp/fake.jsonl", rec)
	if err != nil {
		t.Fatalf("IngestSingleSessionDetailed: %v", err)
	}
	if !sawProfileInPrompt.Load() {
		t.Fatalf("expected existing personal profile card to be included in project extraction prompt")
	}
	if st.Superseded != 1 {
		t.Fatalf("expected 1 superseded personal card, got %+v", st)
	}

	personalCards, err := v.ActiveCards("personal")
	if err != nil || len(personalCards) != 1 || !strings.Contains(personalCards[0].Title, "系统架构") {
		t.Fatalf("expected updated personal focus card, got %+v (err=%v)", personalCards, err)
	}
	projCards, err := v.ActiveCards("acme-app")
	if err != nil || len(projCards) != 0 {
		t.Fatalf("expected business project to stay clean, got %+v (err=%v)", projCards, err)
	}
}
