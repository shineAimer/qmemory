package telemetry

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

func TestAppendRedactsAndLimitsText(t *testing.T) {
	root := filepath.Join(t.TempDir(), "vault")
	path := LogPath(root)
	if want := filepath.Join(filepath.Dir(root), "events.jsonl"); path != want {
		t.Fatalf("LogPath = %q, want %q", path, want)
	}
	ev := Event{
		Kind:       "mcp_search",
		Client:     "<private>sample</private>\n" + strings.Repeat("甲", 45),
		Project:    "proj-token=proj-secret\n",
		SessionKey: "codex:sk-1234567890abcdefghij\r\n",
		CardID:     "DEC-secret=card-secret",
		Action:     "ok\n",
		Query:      "token=hidden-query\r\n" + strings.Repeat("检", 130),
		Error:      "<private>hidden\nerror</private>\n" + strings.Repeat("错", 210),
	}
	if err := Append(root, ev); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("log permissions = %o", info.Mode().Perm())
	}
	events, err := ReadWindow(root, time.Time{})
	if err != nil || len(events) != 1 {
		t.Fatalf("ReadWindow = %+v, %v", events, err)
	}
	got := events[0]
	if got.TS.IsZero() {
		t.Fatal("missing timestamp")
	}
	for _, secret := range []string{"proj-secret", "sk-1234567890abcdefghij", "card-secret", "hidden-query", "hidden"} {
		if strings.Contains(got.Project+got.SessionKey+got.CardID+got.Query+got.Error, secret) {
			t.Errorf("leaked secret %q in telemetry event: %+v", secret, got)
		}
	}
	if strings.ContainsAny(got.Project+got.SessionKey+got.CardID+got.Action, "\r\n") {
		t.Errorf("unexpected newline in metadata fields: %+v", got)
	}
	for _, field := range []struct {
		value  string
		limit  int
		prefix string
	}{
		{got.Query, 120, "[REDACTED] "},
		{got.Error, 200, "[REDACTED] "},
		{got.Client, 40, "[redacted] "},
	} {
		if !strings.HasPrefix(field.value, field.prefix) ||
			strings.ContainsAny(field.value, "\r\n") ||
			utf8.RuneCountInString(field.value) != field.limit {
			t.Errorf("unexpected cleaned text %q", field.value)
		}
	}
}

func TestRotationAndReadWindow(t *testing.T) {
	root := filepath.Join(t.TempDir(), "vault")
	now := time.Now().UTC()
	for _, ev := range []Event{
		{TS: now.Add(-time.Second), Kind: "older"},
		{TS: now, Kind: "boundary"},
	} {
		if err := Append(root, ev); err != nil {
			t.Fatal(err)
		}
	}
	path := LogPath(root)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(append(bytes.Repeat([]byte("!"), maxLogBytes), '\n')); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Append(root, Event{TS: now.Add(time.Second), Kind: "latest"}); err != nil {
		t.Fatal(err)
	}
	events, err := ReadWindow(root, now)
	if err != nil || len(events) != 2 || events[0].Kind != "boundary" || events[1].Kind != "latest" {
		t.Fatalf("ReadWindow = %+v, %v", events, err)
	}
}

func TestConcurrentAppends(t *testing.T) {
	root := filepath.Join(t.TempDir(), "vault")
	const writers = 12
	var group sync.WaitGroup
	for range writers {
		group.Add(1)
		go func() {
			defer group.Done()
			if err := Append(root, Event{Kind: "mcp_read"}); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	events, err := ReadWindow(root, time.Time{})
	if err != nil || len(events) != writers {
		t.Fatalf("got %d events, err = %v", len(events), err)
	}
}

func TestAppendTimesOutUnderContention(t *testing.T) {
	root := filepath.Join(t.TempDir(), "vault")
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(root), ".events.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err := Append(root, Event{Kind: "mcp_read"}); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected lock timeout, got %v", err)
	}
	if _, err := os.Stat(LogPath(root)); !os.IsNotExist(err) {
		t.Fatalf("append under contention created the log, stat error = %v", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := Append(root, Event{Kind: "mcp_read"}); err != nil {
		t.Fatalf("append after lock release: %v", err)
	}
}

func TestSummarize(t *testing.T) {
	now := time.Now()
	events := []Event{
		{Kind: "mcp_initialize", Project: "a", Hit: true, IndexBytes: 420, DurationMS: 5},
		{Kind: "mcp_initialize", Project: "b", Hit: false, IndexBytes: 0, DurationMS: 1},
		{Kind: "mcp_search", Project: "a", Hits: 3, DurationMS: 7},
		{Kind: "mcp_search", Project: "a", Query: "missing"},
		{Kind: "mcp_search", Project: "b", Query: "missing"},
		{Kind: "mcp_search", Project: "b", Query: "failed", Error: "search failed", TS: now},
		{Kind: "mcp_read", Project: "b", CardID: "card"},
		{Kind: "mcp_read", Project: "b", CardID: "missing-card", Error: "not_found_or_denied"},
		{Kind: "mcp_record", Project: "a", DurationMS: 1},
		{Kind: "hook", Project: "a", Created: 2, Refined: 1, Superseded: 1, QuotesDropped: 3, DurationMS: 21},
		{Kind: "hook", Project: "a", Action: "debounced", DurationMS: 90000},
		{Kind: "hook", Project: "b", Action: "skipped", DurationMS: 6},
		{Kind: "hook", Project: "b", Action: "error", Error: "hook failed", TS: now.Add(time.Second)},
	}
	got := Summarize(events, 7)
	mcp, hook := got.MCP, got.Hook
	if got.Days != 7 || mcp.Handshakes != 2 || mcp.HandshakeHits != 1 || mcp.HandshakeRate != 0.5 ||
		mcp.Searches != 4 || mcp.Hits != 1 || mcp.HitRate != 0.25 ||
		mcp.Reads != 2 || mcp.ReadHits != 1 || mcp.ReadRate != 0.5 || mcp.Writes != 1 {
		t.Errorf("unexpected MCP summary %+v", mcp)
	}
	if hook.Created != 2 || hook.Refined != 1 || hook.Superseded != 1 || hook.QuotesDropped != 3 ||
		hook.Debounced != 1 || hook.Skipped != 1 || hook.Errors != 1 || hook.AvgMS != 9 {
		t.Errorf("unexpected hook summary %+v", hook)
	}
	if got.ByProject["a"].MCP.HitRate != 0.5 || got.ByProject["a"].MCP.HandshakeRate != 1.0 ||
		got.ByProject["b"].MCP.ReadRate != 0.5 || got.ByProject["b"].Hook.Errors != 1 {
		t.Errorf("unexpected project summary %+v", got.ByProject)
	}
	if len(got.TopReadCards) != 1 || got.TopReadCards[0] != (Count{Value: "card", Count: 1}) ||
		len(got.TopZeroHitQueries) != 1 || got.TopZeroHitQueries[0] != (Count{Value: "missing", Count: 2}) ||
		len(got.RecentErrors) != 3 || got.RecentErrors[0].Error != "hook failed" {
		t.Errorf("unexpected rankings or errors %+v", got)
	}
}

func TestNormalizeClient(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{" Antigravity-Client ", "antigravity"},
		{"CLAUDE", "claude-code"},
		{"Codex-MCP-Client", "codex"},
		{"antigravity", "antigravity"},
		{"claude-code", "claude-code"},
		{"codex", "codex"},
		{"codex-win", "codex-win"},
		{"codex-wsl", "codex-wsl"},
		{" \t ", ""},
	} {
		if got := NormalizeClient(tc.name); got != tc.want {
			t.Errorf("NormalizeClient(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestAppendNormalizesClient(t *testing.T) {
	root := filepath.Join(t.TempDir(), "vault")
	if err := Append(root, Event{Kind: "recall", Client: " Codex-MCP-Client "}); err != nil {
		t.Fatal(err)
	}
	events, err := ReadWindow(root, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Client != "codex" {
		t.Fatalf("expected one event with client codex, got %+v", events)
	}
}

func TestSummarizeMergesClientAliases(t *testing.T) {
	got := Summarize([]Event{
		{Kind: "recall", Client: "antigravity-client"},
		{Kind: "recall", Client: "antigravity"},
		{Kind: "recall", Client: "claude"},
		{Kind: "recall", Client: "claude-code"},
		{Kind: "recall", Client: "codex-mcp-client"},
		{Kind: "recall", Client: "codex"},
		{Kind: "recall", Client: "codex-win"},
		{Kind: "recall", Client: "codex-wsl"},
		{Kind: "recall", Client: " ", SessionKey: " ANTIGRAVITY-CLIENT :1"},
		{Kind: "recall", SessionKey: "CLAUDE:2"},
		{Kind: "recall", SessionKey: "CODEX-MCP-CLIENT:3"},
	}, 7)
	want := map[string]int{
		"antigravity": 3,
		"claude-code": 3,
		"codex":       3,
		"codex-win":   1,
		"codex-wsl":   1,
	}
	if len(got.ByClient) != len(want) {
		t.Fatalf("got %d client groups, want %d: %+v", len(got.ByClient), len(want), got.ByClient)
	}
	for client, prompts := range want {
		if count := got.ByClient[client].Recall.Prompts; count != prompts {
			t.Errorf("ByClient[%q] recall prompts = %d, want %d", client, count, prompts)
		}
	}
}

func TestSummarizeByClient(t *testing.T) {
	got := Summarize([]Event{
		{Kind: "mcp_search", Client: " Demo ", SessionKey: "other:1", Hits: 1},
		{Kind: "mcp_search", Client: " ", SessionKey: " DEMO :2"},
		{Kind: "hook", SessionKey: "no-prefix", Created: 1},
		{Kind: "hook", SessionKey: ":3", Created: 1},
	}, 7)
	if len(got.ByClient) != 2 || got.ByClient["demo"].MCP.HitRate != 0.5 ||
		got.ByClient["unknown"].Hook.Created != 2 {
		t.Errorf("unexpected client summary %+v", got.ByClient)
	}
}

func TestSummarizeRecallStats(t *testing.T) {
	got := Summarize([]Event{
		{Kind: "recall", Client: "codex-wsl", Project: "app", Hits: 2, Hit: true, IndexBytes: 320, DurationMS: 4},
		{Kind: "recall", Client: "codex-wsl", Project: "app", Hits: 0, Hit: false, DurationMS: 2},
	}, 7)
	if got.Recall.Prompts != 2 || got.Recall.Hits != 1 || got.Recall.HitRate != 0.5 ||
		got.Recall.InjectedBytes != 320 || got.Recall.AvgMS != 3 {
		t.Fatalf("unexpected recall summary: %+v", got.Recall)
	}
	if got.ByClient["codex-wsl"].Recall.Hits != 1 || got.ByProject["app"].Recall.Prompts != 2 {
		t.Fatalf("unexpected scoped recall summary: client=%+v project=%+v", got.ByClient["codex-wsl"].Recall, got.ByProject["app"].Recall)
	}
}
