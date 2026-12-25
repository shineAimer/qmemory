package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qmemory/internal/backfill"
	"qmemory/internal/ingest"
	"qmemory/internal/store"
	"qmemory/internal/telemetry"
)

func TestParseHookPayloadGuards(t *testing.T) {
	// 1. Mid-turn Antigravity pause (fullyIdle=false or 0) must skip immediately
	if _, _, skip := parseHookPayload([]byte(`{"fullyIdle":false,"transcriptPath":"/tmp/a.jsonl"}`)); !skip {
		t.Fatal("expected fullyIdle=false to skip")
	}
	if _, _, skip := parseHookPayload([]byte(`{"fullyIdle":0,"transcriptPath":"/tmp/a.jsonl"}`)); !skip {
		t.Fatal("expected fullyIdle=0 to skip")
	}

	// 2. Child subagent payload must skip
	if _, _, skip := parseHookPayload([]byte(`{"parentConversationId":"p1","transcriptPath":"/tmp/a.jsonl"}`)); !skip {
		t.Fatal("expected parentConversationId to skip")
	}

	// 3. Antigravity artifactDir resolves .system_generated/logs/transcript.jsonl
	art := t.TempDir()
	logDir := filepath.Join(art, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wantPath := filepath.Join(logDir, "transcript.jsonl")
	if err := os.WriteFile(wantPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	gotPath, gotCWD, skip := parseHookPayload([]byte(`{"fullyIdle":true,"artifactDir":"` + filepath.ToSlash(art) + `","workingDirectory":"/workspace/acme-app"}`))
	if skip || gotPath != wantPath || gotCWD != "/workspace/acme-app" {
		t.Fatalf("unexpected parseHookPayload: path=%q cwd=%q skip=%t", gotPath, gotCWD, skip)
	}

	// 4. Windows Stop hook payload translates Windows drive transcript_path & WSL UNC cwd
	winPayload := []byte(`{"transcript_path":"C:\\Users\\demo\\.codex\\sessions\\2026\\12\\16\\rollout-1234.jsonl","cwd":"\\\\wsl.localhost\\Ubuntu-24.04\\workspace\\acme-app"}`)
	winPath, winCWD, winSkip := parseHookPayload(winPayload)
	if winSkip || winPath != "/mnt/c/Users/demo/.codex/sessions/2026/12/16/rollout-1234.jsonl" || winCWD != "/workspace/acme-app" {
		t.Fatalf("unexpected Windows parseHookPayload: path=%q cwd=%q skip=%t", winPath, winCWD, winSkip)
	}
}

func TestLocateTranscriptInRootsAndHookLogRedaction(t *testing.T) {
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions", "2026", "12")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(codexDir, "rollout-2026-12-16-01a27cd7-ea3a-7033.jsonl")
	other := filepath.Join(codexDir, "rollout-2026-12-16-999901a27cd7-other.jsonl")
	_ = os.WriteFile(target, []byte("{}\n"), 0o600)
	_ = os.WriteFile(other, []byte("{}\n"), 0o600)

	// Short IDs (<8 chars) must be rejected to prevent substring collision
	if got := locateTranscriptInRoots("01a2", []string{root}); got != "" {
		t.Fatalf("expected short sid to return empty, got %q", got)
	}
	// Exact rollout suffix match must find target, not prefix-colliding other
	if got := locateTranscriptInRoots("01a27cd7-ea3a-7033", []string{root}); got != target {
		t.Fatalf("expected %q, got %q", target, got)
	}

	// Verify appendHookLog redacts secrets and creates 0600 log file
	vaultDir := filepath.Join(t.TempDir(), "vault")
	_ = os.MkdirAll(vaultDir, 0o700)
	appendHookLog(vaultDir, "hook_error token=my_secret_value api_key_v2=hunter2")
	logBytes, err := os.ReadFile(filepath.Join(filepath.Dir(vaultDir), "hook.log"))
	if err != nil {
		t.Fatalf("read hook.log: %v", err)
	}
	if strings.Contains(string(logBytes), "my_secret_value") || strings.Contains(string(logBytes), "hunter2") {
		t.Fatalf("hook.log leaked secret: %s", string(logBytes))
	}

	// Verify runIndex and runHook --async return cleanly
	v, err := store.OpenVault(vaultDir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.UpsertCard(store.Card{
		Project:    "acme-app",
		TopicKey:   "arch/storage",
		Type:       store.TypeDecision,
		Title:      "使用Markdown存储",
		Conclusion: "原件存Markdown",
	}, false, time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
	_ = v.Close()
	if err != nil {
		t.Fatal(err)
	}

	if err := runIndex([]string{"--vault", vaultDir, "--cwd", "/workspace/acme-app"}); err != nil {
		t.Fatalf("runIndex: %v", err)
	}
	isWorker, err := runHook(context.Background(), []string{"--async", "--vault", vaultDir, "--file", target, "--cwd", "/tmp/skip-sandbox"})
	if isWorker || err != nil {
		t.Fatalf("runHook --async: isWorker=%t err=%v", isWorker, err)
	}
}

func TestDebounceHookWorkerTrailingEdgeCoalescing(t *testing.T) {
	vaultDir := filepath.Join(t.TempDir(), "vault")
	if err := os.MkdirAll(vaultDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var wg sync.WaitGroup
	var firstProceed, secondProceed bool
	wg.Add(2)
	go func() {
		defer wg.Done()
		firstProceed, _, _ = debounceHookWorker(context.Background(), vaultDir, "codex:rapid-sess", 90*time.Millisecond, now, false)
	}()
	time.Sleep(25 * time.Millisecond)
	go func() {
		defer wg.Done()
		secondProceed, _, _ = debounceHookWorker(context.Background(), vaultDir, "codex:rapid-sess", 90*time.Millisecond, now.Add(25*time.Millisecond), false)
	}()
	wg.Wait()

	if firstProceed {
		t.Fatal("expected first overlapping hook worker to be debounced")
	}
	if !secondProceed {
		t.Fatal("expected newest trailing-edge hook worker to proceed")
	}

	// Verify fail-open when debounce directory is not writable (must never silently drop final turn)
	roBase := t.TempDir()
	roVault := filepath.Join(roBase, "vault")
	if err := os.MkdirAll(filepath.Join(roBase, "debounce"), 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Join(roBase, "debounce"), 0o700)
	if proceed, waited, cancelled := debounceHookWorker(context.Background(), roVault, "codex:ro-sess", 90*time.Millisecond, time.Now(), false); !proceed || waited || cancelled {
		t.Fatalf("expected fail-open on read-only debounce dir, got proceed=%t waited=%t cancelled=%t", proceed, waited, cancelled)
	}

	// Verify per-session ingest lock prevents concurrent double-ingest near cooldown boundary
	unlock, busy := tryLockSessionIngest(vaultDir, "codex:double-sess")
	if busy || unlock == nil {
		t.Fatal("expected first session lock acquisition to succeed")
	}
	if _, busy2 := tryLockSessionIngest(vaultDir, "codex:double-sess"); !busy2 {
		unlock()
		t.Fatal("expected second concurrent session lock to report busy=true")
	}
	unlock()
	if unlock3, busy3 := tryLockSessionIngest(vaultDir, "codex:double-sess"); busy3 || unlock3 == nil {
		t.Fatal("expected lock acquisition to succeed after release")
	} else {
		unlock3()
	}

	// Verify busy+MarkSessionIngested combination: worker C arriving while worker B holds lock
	// waits once, sees B finished and new turns arrived, and acquires lock without dropping final turns.
	v, err := store.OpenVault(vaultDir)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	sKey := "codex:busy-combo"
	recOld := &ingest.SessionRecord{
		Source: "codex", SessionID: "busy-combo",
		Turns: []ingest.Turn{{UserText: "turn one user question", FinalAnswer: "turn one answer"}},
	}
	recNew := &ingest.SessionRecord{
		Source: "codex", SessionID: "busy-combo",
		Turns: []ingest.Turn{
			{UserText: "turn one user question", FinalAnswer: "turn one answer"},
			{UserText: "turn two new decision", FinalAnswer: "turn two confirmed"},
		},
	}
	unlockB, busyB := tryLockSessionIngest(vaultDir, sKey)
	if busyB || unlockB == nil {
		t.Fatal("worker B failed to acquire lock")
	}
	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = v.MarkSessionIngested(sKey, "codex", "demo", "/tmp/x.jsonl", hookDigest("demo", recOld), 1)
		unlockB()
	}()
	unlockC, latestRec, _, action := acquireHookSessionLock(
		context.Background(), v, "demo", sKey, 80*time.Millisecond, recOld, hookDigest("demo", recOld),
		func() (*ingest.SessionRecord, error) { return recNew, nil },
	)
	if action != "proceed" || unlockC == nil || len(latestRec.Turns) != 2 {
		t.Fatalf("expected worker C to proceed with latest 2-turn transcript after busy wait, got action=%q turns=%d", action, len(latestRec.Turns))
	}
	unlockC()
}

func TestRunReportJSONAndAgentsDrift(t *testing.T) {
	base := t.TempDir()
	vaultDir := filepath.Join(base, "vault")
	v, err := store.OpenVault(vaultDir)
	if err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().UTC().Add(-20 * 24 * time.Hour)
	_, err = v.UpsertCard(store.Card{
		Project: "acme-app", TopicKey: "rule/old-flow", Type: store.TypeRule, Maturity: store.MaturityVerified,
		Title: "旧版原型流程红线", Conclusion: "先改原型",
	}, false, oldTime)
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.UpsertCard(store.Card{
		Project: "acme-app", TopicKey: "bug/stale-draft", Type: store.TypeBugfix, Maturity: store.MaturityDiscussed,
		Title: "陈年未验证排查", Conclusion: "待确认",
	}, false, oldTime)
	if err != nil {
		t.Fatal(err)
	}
	_ = v.Close()

	// Seed telemetry events
	_ = telemetry.Append(vaultDir, telemetry.Event{Kind: "mcp_search", Project: "acme-app", Query: "原型", Hits: 1, Hit: true, DurationMS: 3})
	_ = telemetry.Append(vaultDir, telemetry.Event{Kind: "mcp_search", Project: "acme-app", Query: "不存在的词", Hits: 0, Hit: false, DurationMS: 2})
	_ = telemetry.Append(vaultDir, telemetry.Event{Kind: "hook", Project: "acme-app", Action: "debounced", DurationMS: 5})

	// Create fake workspace with a newer AGENTS.md
	projDir := filepath.Join(base, "acme-app")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "AGENTS.md"), []byte("# Rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var jsonBuf bytes.Buffer
	if err := runReportTo([]string{"--vault", vaultDir, "--cwd", projDir, "--days", "7", "--stale-days", "14", "--json"}, &jsonBuf); err != nil {
		t.Fatalf("runReport --json: %v", err)
	}
	var parsed fullReport
	if err := json.Unmarshal(jsonBuf.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal report json: %v\n%s", err, jsonBuf.String())
	}
	if parsed.Telemetry.MCP.Searches != 2 || parsed.Telemetry.MCP.Hits != 1 || parsed.Telemetry.Hook.Debounced != 1 {
		t.Fatalf("unexpected telemetry summary: %+v", parsed.Telemetry)
	}
	if len(parsed.Health.StaleDiscussed) != 1 {
		t.Fatalf("expected 1 stale discussed card, got %d", len(parsed.Health.StaleDiscussed))
	}
	drift := detectAgentsMDDriftAt("acme-app", projDir, parsed.Health.ActiveRules)
	if len(drift) != 1 || drift[0].Title != "旧版原型流程红线" || !strings.HasSuffix(drift[0].CardUpdated, "Z") || !strings.HasSuffix(drift[0].AgentsMtime, "Z") {
		t.Fatalf("expected 1 AGENTS.md drift item with UTC minute precision, got %+v", drift)
	}

	var textBuf bytes.Buffer
	if err := runReportTo([]string{"--vault", vaultDir, "--cwd", projDir, "--days", "7"}, &textBuf); err != nil {
		t.Fatalf("runReport text: %v", err)
	}
	if !strings.Contains(textBuf.String(), "命中率 50.0%") || !strings.Contains(textBuf.String(), "陈年未验证排查") || !strings.Contains(textBuf.String(), "重复卡片 ID：无") {
		t.Fatalf("unexpected report text output:\n%s", textBuf.String())
	}
}

func TestRunHookSkipsScratchSessions(t *testing.T) {
	base := t.TempDir()
	vaultDir := filepath.Join(base, "vault")
	transcriptPath := filepath.Join(base, "rollout-scratch.jsonl")
	lines := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"sess-scratch","cwd":"/home/demo/.t3/scratch/2026-12-17-chat","timestamp":"2026-12-17T10:00:00Z"}}`,
		`{"type":"event_msg","payload":{"type":"user_message","message":"随便聊聊最近有什么好玩的工具"}}`,
		`{"type":"event_msg","payload":{"type":"agent_message","message":"可以看看几个开源项目"}}`,
	}, "\n")
	if err := os.WriteFile(transcriptPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	// Point LLM endpoint to an unreachable address; if scratch isn't skipped before extraction, this would error or log.
	t.Setenv("QMEMORY_LLM_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("QMEMORY_LLM_API_KEY", "test")

	// 1. Skipped via transcript CWD even without --cwd flag
	if isWorker, err := runHook(context.Background(), []string{"--worker", "--debounce", "0s", "--vault", vaultDir, "--file", transcriptPath}); !isWorker || err != nil {
		t.Fatalf("expected scratch session to skip cleanly, got isWorker=%t err=%v", isWorker, err)
	}
	// 2. Skipped early via --cwd hint before spawning async worker
	if isWorker, err := runHook(context.Background(), []string{"--async", "--vault", vaultDir, "--file", transcriptPath, "--cwd", `\\wsl.localhost\Ubuntu-24.04\home\demo\.t3\scratch\chat`}); isWorker || err != nil {
		t.Fatalf("expected async scratch hint to skip cleanly, got isWorker=%t err=%v", isWorker, err)
	}
	if _, err := os.Stat(vaultDir); !os.IsNotExist(err) {
		t.Fatalf("expected scratch hook skip to never create or touch vault, stat err=%v", err)
	}
}

func TestHookDigestMatchesBackfillSessionDigest(t *testing.T) {
	rec := &ingest.SessionRecord{
		Source:    "codex",
		SessionID: "sess-idempotent",
		Turns: []ingest.Turn{
			{UserText: "  确认支付规则  ", FinalAnswer: "  储值卡必须先核销后退款  "},
		},
	}
	if got, want := hookDigest("acme-app", rec), backfill.SessionDigest("acme-app", rec); got != want {
		t.Fatalf("hookDigest=%q != backfill.SessionDigest=%q", got, want)
	}
}

func TestHookFailurePersistsAndRetryReplays(t *testing.T) {
	base := t.TempDir()
	vaultDir := filepath.Join(base, "vault")
	// Include a directory segment resembling a vendor key prefix ("sk-toolkit")
	// to ensure local transcript paths are preserved verbatim for replay.
	skDir := filepath.Join(base, "sk-toolkit")
	if err := os.MkdirAll(skDir, 0o700); err != nil {
		t.Fatal(err)
	}
	transcriptPath := filepath.Join(skDir, "rollout-retry.jsonl")
	lines := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"sess-retry-1","cwd":"/workspace/acme-app","timestamp":"2026-12-18T10:00:00Z"}}`,
		`{"type":"event_msg","payload":{"type":"user_message","message":"规则拍板：后续网关超时必须落失败队列，不能直接丢弃会话。"}}`,
		`{"type":"event_msg","payload":{"type":"agent_message","message":"已确认：后续网关超时必须落失败队列，并支持 qmemory retry 补跑。"}}`,
	}, "\n")
	if err := os.WriteFile(transcriptPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	// Step 1: Hook fails against a rejecting local gateway (400 is non-retryable, fails immediately) and records failed_hooks
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway payload", http.StatusBadRequest)
	}))
	defer failSrv.Close()

	t.Setenv("QMEMORY_LLM_PROTOCOL", "openai")
	t.Setenv("QMEMORY_LLM_BASE_URL", failSrv.URL)
	t.Setenv("QMEMORY_LLM_API_KEY", "test-key")
	isWorker, hookErr := runHook(context.Background(), []string{"--worker", "--debounce", "0s", "--vault", vaultDir, "--file", transcriptPath})
	if !isWorker || hookErr == nil {
		t.Fatalf("expected hook worker error on unreachable gateway, got isWorker=%t err=%v", isWorker, hookErr)
	}

	// Verify dry-run shows 1 queued failed hook
	var dryBuf bytes.Buffer
	if err := runRetryTo(context.Background(), []string{"--vault", vaultDir, "--dry-run"}, &dryBuf); err != nil {
		t.Fatalf("runRetry --dry-run: %v", err)
	}
	var dryRep retryReport
	if err := json.Unmarshal(dryBuf.Bytes(), &dryRep); err != nil {
		t.Fatalf("unmarshal dry-run report: %v", err)
	}
	if dryRep.Queued != 1 || len(dryRep.Items) != 1 || dryRep.Items[0].Project != "acme-app" {
		t.Fatalf("unexpected dry-run report: %+v", dryRep)
	}

	// Step 2: Bring up mock OpenAI server and replay via qmemory retry
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"action\":\"save\",\"brief\":\"确认网关超时落失败队列规则\",\"items\":[{\"mode\":\"create\",\"scope\":\"project\",\"type\":\"rule\",\"maturity\":\"confirmed\",\"topic_key\":\"hook/retry-queue\",\"title\":\"网关超时须落失败队列\",\"conclusion\":\"网关超时不能直接丢弃会话\",\"reason\":\"防止本地网关重启漏掉知识沉淀\",\"excluded\":\"\",\"quote\":\"后续网关超时必须落失败队列\",\"tags\":[\"hook\",\"retry\"]}]}"}}]}`))
	}))
	defer srv.Close()
	t.Setenv("QMEMORY_LLM_BASE_URL", srv.URL)

	var retryBuf bytes.Buffer
	if err := runRetryTo(context.Background(), []string{"--vault", vaultDir, "--project", "acme-app"}, &retryBuf); err != nil {
		t.Fatalf("runRetry: %v", err)
	}
	var rep retryReport
	if err := json.Unmarshal(retryBuf.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal retry report: %v\n%s", err, retryBuf.String())
	}
	if rep.Queued != 1 || rep.Succeeded != 1 || rep.Failed != 0 || rep.Created != 1 {
		t.Fatalf("unexpected retry report: %+v", rep)
	}

	// Step 3: Failed queue must now be empty and session marked ingested
	v, err := store.OpenVault(vaultDir)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	cnt, err := v.CountFailedHooks()
	if err != nil || cnt != 0 {
		t.Fatalf("expected 0 remaining failed hooks, got cnt=%d err=%v", cnt, err)
	}
	cards, err := v.ActiveCards("acme-app")
	if err != nil || len(cards) != 1 || cards[0].TopicKey != "hook/retry-queue" {
		t.Fatalf("expected 1 persisted card after retry, got %+v err=%v", cards, err)
	}
}

func TestGCPlanPromoteQuarantineAndReportHTML(t *testing.T) {
	base := t.TempDir()
	vaultDir := filepath.Join(base, "vault")
	v, err := store.OpenVault(vaultDir)
	if err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().UTC().Add(-20 * 24 * time.Hour)
	c1, err := v.UpsertCard(store.Card{
		Project: "acme-app", TopicKey: "draft/promote-me", Type: store.TypeDecision, Maturity: store.MaturityDiscussed,
		Title: "待晋升架构决策", Conclusion: "先试运行一周",
	}, false, oldTime)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := v.UpsertCard(store.Card{
		Project: "acme-app", TopicKey: "draft/quarantine-me", Type: store.TypeBugfix, Maturity: store.MaturityDiscussed,
		Title: "待隔离旧草稿", Conclusion: "临时排查",
	}, false, oldTime)
	if err != nil {
		t.Fatal(err)
	}
	_ = v.Close()

	// 1. Default gc outputs read-only plan
	var planBuf bytes.Buffer
	if err := runGCTo([]string{"--vault", vaultDir, "--project", "acme-app", "--json"}, &planBuf); err != nil {
		t.Fatalf("runGC plan: %v", err)
	}
	var plan store.GCPlan
	if err := json.Unmarshal(planBuf.Bytes(), &plan); err != nil {
		t.Fatalf("unmarshal gc plan: %v", err)
	}
	if len(plan.StaleDiscussed) != 2 {
		t.Fatalf("expected 2 stale discussed cards, got %d", len(plan.StaleDiscussed))
	}

	// 2. Explicit promote & quarantine
	var promoBuf bytes.Buffer
	if err := runGCTo([]string{"--vault", vaultDir, "--promote", c1.ID, "--maturity", "confirmed"}, &promoBuf); err != nil {
		t.Fatalf("runGC promote: %v", err)
	}
	if !strings.Contains(promoBuf.String(), "maturity=confirmed") {
		t.Fatalf("unexpected promote output: %s", promoBuf.String())
	}

	var quarBuf bytes.Buffer
	if err := runGCTo([]string{"--vault", vaultDir, "--quarantine", c2.ID}, &quarBuf); err != nil {
		t.Fatalf("runGC quarantine: %v", err)
	}
	if !strings.Contains(quarBuf.String(), "quarantine") {
		t.Fatalf("unexpected quarantine output: %s", quarBuf.String())
	}

	// 3. Offline HTML dashboard generation
	htmlPath := filepath.Join(base, "dashboard.html")
	var outBuf bytes.Buffer
	if err := runReportTo([]string{"--vault", vaultDir, "--html", "--out", htmlPath}, &outBuf); err != nil {
		t.Fatalf("runReport --html: %v", err)
	}
	htmlBytes, err := os.ReadFile(htmlPath)
	if err != nil {
		t.Fatalf("read dashboard html: %v", err)
	}
	if !strings.Contains(string(htmlBytes), "QMemory 知识星图与健康看板") || !strings.Contains(string(htmlBytes), c1.ID) {
		t.Fatalf("dashboard html missing expected content")
	}
}

func TestRunInitDryRunAndApply(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	var dryBuf bytes.Buffer
	if err := runInitTo([]string{"--home", home, "--client", "codex", "--bin", "/usr/local/bin/qmemory"}, &dryBuf); err != nil {
		t.Fatalf("runInit dry-run: %v", err)
	}
	if !strings.Contains(dryBuf.String(), "would_configure") {
		t.Fatalf("expected would_configure in dry-run output:\n%s", dryBuf.String())
	}
	var applyBuf bytes.Buffer
	if err := runInitTo([]string{"--home", home, "--client", "codex", "--bin", "/usr/local/bin/qmemory", "--apply"}, &applyBuf); err != nil {
		t.Fatalf("runInit apply: %v", err)
	}
	if !strings.Contains(applyBuf.String(), "configured") {
		t.Fatalf("expected configured in apply output:\n%s", applyBuf.String())
	}
}

func TestMoveCardAndDoctorFixLinks(t *testing.T) {
	base := t.TempDir()
	vaultDir := filepath.Join(base, "vault")
	v, err := store.OpenVault(vaultDir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := v.UpsertCard(store.Card{
		Project: "proj-a", TopicKey: "arch/move-me", Type: store.TypeDecision, Maturity: store.MaturityConfirmed,
		Title: "归属到 proj-b 的决策", Conclusion: "应迁移到 proj-b",
	}, false, time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	// Inject a self-referential supersedes link on disk
	brokenPath := filepath.Join(vaultDir, "projects", "proj-a", "cards", "DEC-20261217-self01.md")
	brokenMD := "---\nid: DEC-20261217-self01\nproject: proj-a\ntopic_key: arch/broken\ntype: decision\nstatus: active\nmaturity: confirmed\nsupersedes: DEC-20261217-self01\nupdated_at: 2026-12-17T08:00:00Z\n---\n\n# 自引用断链卡片\n\n## 核心结论\n修复自引用断链。\n"
	if err := os.WriteFile(brokenPath, []byte(brokenMD), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Sync(); err != nil {
		t.Fatal(err)
	}
	_ = v.Close()

	// 1. Move card using `<card-id> --to <project>` positional-first syntax
	var moveBuf bytes.Buffer
	if err := runMoveTo([]string{c.ID, "--to", "proj-b", "--vault", vaultDir}, &moveBuf); err != nil {
		t.Fatalf("runMoveTo: %v", err)
	}
	if !strings.Contains(moveBuf.String(), "project=proj-b") {
		t.Fatalf("unexpected move output: %s", moveBuf.String())
	}

	// 2. Repair self-referential supersedes link via report --fix-links
	var repBuf bytes.Buffer
	if err := runReportTo([]string{"--vault", vaultDir, "--fix-links"}, &repBuf); err != nil {
		t.Fatalf("runReportTo --fix-links: %v", err)
	}
	if !strings.Contains(repBuf.String(), "DEC-20261217-self01") {
		t.Fatalf("expected repaired card ID in report output:\n%s", repBuf.String())
	}
}

func TestRunUIRejectsNonLoopbackAndStopsOnCancel(t *testing.T) {
	vaultDir := filepath.Join(t.TempDir(), "vault")
	if err := runUI(context.Background(), []string{"--vault", vaultDir, "--addr", "0.0.0.0:8787"}); err == nil {
		t.Fatal("expected runUI to reject non-loopback address 0.0.0.0")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runUI(ctx, []string{"--vault", vaultDir, "--addr", "127.0.0.1:0"})
	}()
	time.Sleep(60 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runUI clean shutdown returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runUI did not shut down cleanly after context cancel")
	}
}

func TestRunScanCodexIdempotencyMinAgeSubagentAndClientReport(t *testing.T) {
	base := t.TempDir()
	vaultDir := filepath.Join(base, "vault")

	// 1. Valid Codex rollout (old enough for --min-age)
	validPath := filepath.Join(base, "rollout-valid.jsonl")
	validLines := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"codex-scan-1","cwd":"/home/demo/projects/acme-app","timestamp":"2026-12-23T08:00:00Z","source":"vscode"}}`,
		`{"type":"event_msg","payload":{"type":"user_message","message":"以后 acme-app 的定时任务必须加互斥锁防重入，这是硬规范"}}`,
		`{"type":"event_msg","payload":{"type":"agent_message","message":"已按要求为 acme-app 定时任务加上互斥锁并补齐并发单测。"}}`,
	}, "\n")
	if err := os.WriteFile(validPath, []byte(validLines), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-5 * time.Minute)
	if err := os.Chtimes(validPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// 2. Active (just-modified) rollout should be skipped by --min-age 45s
	activePath := filepath.Join(base, "rollout-active.jsonl")
	activeLines := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"codex-scan-active","cwd":"/home/demo/projects/acme-app","timestamp":"2026-12-23T09:00:00Z","source":"vscode"}}`,
		`{"type":"event_msg","payload":{"type":"user_message","message":"正在流式输出的会话"}}`,
		`{"type":"event_msg","payload":{"type":"agent_message","message":"处理中"}}`,
	}, "\n")
	if err := os.WriteFile(activePath, []byte(activeLines), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Guardian subagent rollout should be skipped as subagent
	subPath := filepath.Join(base, "rollout-guardian.jsonl")
	subLines := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"codex-scan-sub","cwd":"/home/demo/projects/acme-app","timestamp":"2026-12-23T08:10:00Z","source":{"subagent":{"other":"guardian"}}}}`,
		`{"type":"event_msg","payload":{"type":"user_message","message":"审核命令风险"}}`,
		`{"type":"event_msg","payload":{"type":"agent_message","message":"允许执行"}}`,
	}, "\n")
	if err := os.WriteFile(subPath, []byte(subLines), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(subPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		resp := map[string]any{
			"content": []map[string]string{
				{
					"type": "text",
					"text": `{"action":"save","brief":"定时任务加互斥锁规范","items":[{"mode":"create","scope":"project","type":"rule","maturity":"confirmed","topic_key":"cron/mutex-lock","title":"定时任务必须加互斥锁防重入","conclusion":"acme-app 定时任务必须加互斥锁防重入","reason":"防止并发重复执行","excluded":"","quote":"定时任务必须加互斥锁防重入","tags":["cron"]}]}`,
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	t.Setenv("QMEMORY_LLM_PROTOCOL", "anthropic")
	t.Setenv("QMEMORY_LLM_BASE_URL", srv.URL)
	t.Setenv("QMEMORY_LLM_API_KEY", "test")
	t.Setenv("QMEMORY_LLM_MODEL", "deepseek/deepseek-flash")

	args := []string{
		"--vault", vaultDir,
		"--source", "codex",
		"--since", "24h",
		"--min-age", "45s",
		"--file", validPath,
		"--file", activePath,
		"--file", subPath,
	}

	var buf1 bytes.Buffer
	if err := runScanTo(context.Background(), args, &buf1); err != nil {
		t.Fatalf("first runScanTo: %v", err)
	}
	var rep1 scanReport
	if err := json.Unmarshal(buf1.Bytes(), &rep1); err != nil {
		t.Fatalf("unmarshal scan report 1: %v\n%s", err, buf1.String())
	}
	if rep1.Processed != 1 || rep1.Created != 1 || rep1.SkippedActive != 1 || rep1.SkippedSub != 1 || rep1.ByClient["codex-wsl"] != 1 || rep1.ByProject["acme-app"] != 1 {
		t.Fatalf("unexpected scan report 1: %+v", rep1)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 LLM call, got %d", calls.Load())
	}

	// Second run must be strictly idempotent (0 LLM calls).
	var buf2 bytes.Buffer
	if err := runScanTo(context.Background(), args, &buf2); err != nil {
		t.Fatalf("second runScanTo: %v", err)
	}
	var rep2 scanReport
	if err := json.Unmarshal(buf2.Bytes(), &rep2); err != nil {
		t.Fatalf("unmarshal scan report 2: %v", err)
	}
	if rep2.Processed != 0 || rep2.SkippedAlready != 1 || calls.Load() != 1 {
		t.Fatalf("expected idempotent second scan, got %+v calls=%d", rep2, calls.Load())
	}

	// Report must include [分客户端活跃度] with codex-wsl.
	var repBuf bytes.Buffer
	if err := runReportTo([]string{"--vault", vaultDir, "--days", "1"}, &repBuf); err != nil {
		t.Fatalf("runReportTo: %v", err)
	}
	if !strings.Contains(repBuf.String(), "[分客户端活跃度]") || !strings.Contains(repBuf.String(), "codex-wsl") {
		t.Fatalf("expected report to include client breakdown for codex-wsl:\n%s", repBuf.String())
	}
}

func TestRunScanMultiSourceAndClaude(t *testing.T) {
	base := t.TempDir()
	vaultDir := filepath.Join(base, "vault")

	claudePath := filepath.Join(base, "claude-session.jsonl")
	claudeLines := strings.Join([]string{
		`{"type":"user","sessionId":"cl-1","cwd":"/home/demo/projects/acme-app","timestamp":"2026-12-24T08:00:00Z","message":{"role":"user","content":"新仓库改名后必须先确认历史红线再动手"}}`,
		`{"type":"assistant","sessionId":"cl-1","cwd":"/home/demo/projects/acme-app","timestamp":"2026-12-24T08:01:00Z","message":{"role":"assistant","content":[{"type":"text","text":"已确认并落盘红线规则。"}]}}`,
	}, "\n")
	if err := os.WriteFile(claudePath, []byte(claudeLines), 0o600); err != nil {
		t.Fatal(err)
	}

	subPath := filepath.Join(base, "claude-sub.jsonl")
	subLines := strings.Join([]string{
		`{"type":"user","isSidechain":true,"sessionId":"cl-sub","cwd":"/home/demo/projects/acme-app","timestamp":"2026-12-24T08:02:00Z","message":{"role":"user","content":"子代理检查"}}`,
		`{"type":"assistant","isSidechain":true,"sessionId":"cl-sub","cwd":"/home/demo/projects/acme-app","timestamp":"2026-12-24T08:02:05Z","message":{"role":"assistant","content":[{"type":"text","text":"检查完成"}]}}`,
	}, "\n")
	if err := os.WriteFile(subPath, []byte(subLines), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(claudePath, oldTime, oldTime)
	_ = os.Chtimes(subPath, oldTime, oldTime)

	// Invalid multi-source must fail cleanly.
	var errBuf bytes.Buffer
	if err := runScanTo(context.Background(), []string{"--vault", vaultDir, "--source", "codex,bogus", "--dry-run"}, &errBuf); err == nil {
		t.Fatal("expected error for invalid --source codex,bogus")
	}

	var buf bytes.Buffer
	if err := runScanTo(context.Background(), []string{
		"--vault", vaultDir,
		"--source", "codex,claude",
		"--since", "24h",
		"--min-age", "45s",
		"--dry-run",
		"--file", claudePath,
		"--file", subPath,
	}, &buf); err != nil {
		t.Fatalf("runScanTo multi-source: %v", err)
	}
	var rep scanReport
	if err := json.Unmarshal(buf.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, buf.String())
	}
	if rep.Source != "codex,claude" || rep.Matched != 1 || rep.SkippedSub != 1 || rep.ByClient["claude-code"] != 1 {
		t.Fatalf("unexpected multi-source report: %+v", rep)
	}
}

func TestRunRecallCLIAndHookMode(t *testing.T) {
	base := t.TempDir()
	vaultDir := filepath.Join(base, "vault")
	v, err := store.OpenVault(vaultDir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	if _, err := v.UpsertCard(store.Card{
		ID: "RUL-20261223-ref001", Project: "acme-app", TopicKey: "billing/refund-freeze",
		Type: store.TypeRule, Maturity: store.MaturityVerified,
		Title:      "课包退款必须复用 refund:manual 权限并冻结余额",
		Conclusion: "退款审批期间禁止返课并校验 refund:manual 权限。",
	}, false, now); err != nil {
		t.Fatal(err)
	}
	if _, err := v.UpsertCard(store.Card{
		ID: "RUL-20261223-sec999", Project: "other-app", TopicKey: "billing/refund-freeze",
		Type: store.TypeRule, Maturity: store.MaturityVerified,
		Title:      "其他项目机密退款规则",
		Conclusion: "不得跨项目泄露 refund:manual 规则。",
	}, false, now); err != nil {
		t.Fatal(err)
	}
	_ = v.Close()

	// 1. Hook mode on relevant prompt returns hookSpecificOutput.additionalContext without cross-project leak.
	var hookBuf bytes.Buffer
	inJSON := `{"prompt":"帮我看下课包退款的 refund:manual 权限和冻结逻辑","cwd":"/home/demo/projects/acme-app"}`
	if err := runRecallTo([]string{"--hook", "--client", "codex-wsl", "--vault", vaultDir}, strings.NewReader(inJSON), &hookBuf); err != nil {
		t.Fatalf("runRecallTo hook hit: %v", err)
	}
	var hookResp struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(hookBuf.Bytes(), &hookResp); err != nil {
		t.Fatalf("unmarshal hook response: %v\n%s", err, hookBuf.String())
	}
	if hookResp.HookSpecificOutput.HookEventName != "UserPromptSubmit" ||
		!strings.Contains(hookResp.HookSpecificOutput.AdditionalContext, "RUL-20261223-ref001") ||
		strings.Contains(hookResp.HookSpecificOutput.AdditionalContext, "RUL-20261223-sec999") {
		t.Fatalf("unexpected hook recall output: %+v", hookResp)
	}

	// 2. Hook mode on trivial chitchat returns empty JSON {}.
	var quietBuf bytes.Buffer
	if err := runRecallTo([]string{"--hook", "--client", "codex-wsl", "--vault", vaultDir}, strings.NewReader(`{"prompt":"好的，可以的","cwd":"/home/demo/projects/acme-app"}`), &quietBuf); err != nil {
		t.Fatalf("runRecallTo hook quiet: %v", err)
	}
	if strings.TrimSpace(quietBuf.String()) != "{}" {
		t.Fatalf("expected {} on trivial prompt, got: %s", quietBuf.String())
	}

	// 3. Report includes proactive recall telemetry section.
	var repBuf bytes.Buffer
	if err := runReportTo([]string{"--vault", vaultDir, "--days", "1"}, &repBuf); err != nil {
		t.Fatalf("runReportTo: %v", err)
	}
	if !strings.Contains(repBuf.String(), "[主动任务召回") || !strings.Contains(repBuf.String(), "触发：2 次 | 命中：1 次") {
		t.Fatalf("expected recall metrics in report:\n%s", repBuf.String())
	}
}

func TestRunHookIncrementalWatermarkSkipsTrivialAndExtractsOnlyDelta(t *testing.T) {
	base := t.TempDir()
	vaultDir := filepath.Join(base, "vault")
	transcriptPath := filepath.Join(base, "rollout-long.jsonl")

	writeLines := func(lines []string) {
		t.Helper()
		if err := os.WriteFile(transcriptPath, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	turn1 := []string{
		`{"type":"session_meta","payload":{"id":"sess-inc-e2e","cwd":"/home/demo/projects/acme-app","timestamp":"2026-12-23T08:00:00Z","source":"vscode"}}`,
		`{"type":"event_msg","payload":{"type":"user_message","message":"第一轮唯一标记ALPHA_OLD_TURN：缓存必须按租户隔离键前缀"}}`,
		`{"type":"event_msg","payload":{"type":"agent_message","message":"已确认第一轮租户隔离键前缀规范。"}}`,
	}
	writeLines(turn1)

	var bodies []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		callIdx := len(bodies)
		mu.Unlock()
		var text string
		if callIdx == 1 {
			text = `{"action":"save","brief":"租户隔离缓存键","items":[{"mode":"create","scope":"project","type":"rule","maturity":"confirmed","topic_key":"cache/tenant-prefix","title":"缓存键必须带租户前缀","conclusion":"缓存必须按租户隔离键前缀","quote":"缓存必须按租户隔离键前缀"}]}`
		} else {
			text = `{"action":"save","brief":"批处理限流规范","items":[{"mode":"create","scope":"project","type":"rule","maturity":"verified","topic_key":"worker/rate-limit","title":"批处理任务必须启用令牌桶限流","conclusion":"新轮次决定批处理任务必须启用令牌桶限流","quote":"批处理任务必须启用令牌桶限流"}]}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"content": []map[string]string{{"type": "text", "text": text}}})
	}))
	defer srv.Close()

	t.Setenv("QMEMORY_LLM_PROTOCOL", "anthropic")
	t.Setenv("QMEMORY_LLM_BASE_URL", srv.URL)
	t.Setenv("QMEMORY_LLM_API_KEY", "test")
	t.Setenv("QMEMORY_LLM_MODEL", "deepseek/deepseek-flash")

	hookArgs := []string{"--worker", "--debounce", "0s", "--vault", vaultDir, "--file", transcriptPath}

	// 1. Initial turn distills normally (1 LLM call).
	if _, err := runHook(context.Background(), hookArgs); err != nil {
		t.Fatalf("hook 1: %v", err)
	}
	if len(bodies) != 1 {
		t.Fatalf("expected 1 LLM call after turn 1, got %d", len(bodies))
	}

	// 2. Append trivial confirmation turn: must advance watermark with 0 LLM calls.
	turn2 := append(append([]string(nil), turn1...),
		`{"type":"event_msg","payload":{"type":"user_message","message":"好的"}}`,
		`{"type":"event_msg","payload":{"type":"agent_message","message":"收到。"}}`,
	)
	writeLines(turn2)
	if _, err := runHook(context.Background(), hookArgs); err != nil {
		t.Fatalf("hook 2: %v", err)
	}
	if len(bodies) != 1 {
		t.Fatalf("expected 0 extra LLM calls on trivial turn 2, got total %d", len(bodies))
	}

	// 3. Append substantial new turn (>=40 rune user text): must send ONLY new delta, NOT ALPHA_OLD_TURN!
	turn3 := append(append([]string(nil), turn2...),
		`{"type":"event_msg","payload":{"type":"user_message","message":"第四轮新需求BETA_NEW_TURN：经过压测确认，所有后台批处理任务必须启用令牌桶限流，避免打满数据库连接池，请按此规范落实。"}}`,
		`{"type":"event_msg","payload":{"type":"agent_message","message":"已按要求为批处理任务接入令牌桶限流并通过压测验证。"}}`,
	)
	writeLines(turn3)
	if _, err := runHook(context.Background(), hookArgs); err != nil {
		t.Fatalf("hook 3: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("expected 2nd LLM call on substantial new turn, got %d", len(bodies))
	}
	if strings.Contains(bodies[1], "ALPHA_OLD_TURN") || !strings.Contains(bodies[1], "BETA_NEW_TURN") {
		t.Fatalf("expected incremental delta prompt without old turn 1, got body:\n%s", bodies[1])
	}
}
