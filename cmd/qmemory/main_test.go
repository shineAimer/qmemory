package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qmemory/internal/store"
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
