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

	"qmemory/internal/extract"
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
