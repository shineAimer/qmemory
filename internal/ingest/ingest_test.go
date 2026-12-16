package ingest

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	for _, secret := range []string{
		"<private>one\ntwo</private>", `"API_KEY": "sample value"`, "APP_SECRET=sample",
		"TOKEN=sample", "PASSWORD=sample", "sk-test_123", "Bearer sample.token",
		"eyJabc.def.ghi", "mysql://user:pass@localhost/db", "postgres://localhost/db",
		"redis://localhost", "mongodb+srv://localhost/db",
		"-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----",
		"+86 13800138000", "11010519491231002X",
		"apiKey=AIzaSyXabc123def456ghi7890123",
		"token: hunter2_secret",
		"secret_key=my_secret_123",
		"auth_token=xxx", "accessToken: xxx", "api_key=xxx", "secret=xxx",
		"clientSecret=xxx", "password=xxx", "passwd=xxx", "pwd=xxx", "private_key=xxx",
		"AIzaSyXabc123def456ghi7890123", "ghp_1234567890abcdefghij123456",
		"AKIA1234567890ABCDEF", "LTAI1234567890ABCDEF",
		`api_key_v2: "hunter2"`, "client_secret_id=abc123", "token_1=secretval",
	} {
		t.Run(secret, func(t *testing.T) {
			clean, hits := Redact("prefix " + secret + " suffix")
			if clean != "prefix [REDACTED] suffix" || hits < 1 {
				t.Fatalf("Redact = %q, %d", clean, hits)
			}
		})
	}
}

func TestRedactPreservesNonCredentials(t *testing.T) {
	for _, input := range []string{
		"tokenizer: unicode61",
		"tokenize='unicode61'",
		"max_tokens: 4096",
		"input_tokens=120",
		"output_tokens: 32",
		"cache_read_tokens: 0",
		`{"max_tokens": 4096, "tokenizer": "unicode61"}`,
		"Use tokenizer: unicode61 for text indexing.",
		"password_policy: strong",
		"secret_key_rotation: enabled",
		"PWD=/home/user/workspace",
		"OLDPWD=/tmp",
	} {
		t.Run(input, func(t *testing.T) {
			clean, hits := Redact(input)
			if clean != input || hits != 0 {
				t.Errorf("Redact = %q, %d; want %q, 0", clean, hits, input)
			}
		})
	}
}

func TestResolveProject(t *testing.T) {
	for _, tt := range []struct {
		path, slug, root string
		skip             bool
	}{
		{`\\wsl.localhost\Ubuntu-24.04\home\ubuntu\demo\.worktrees\fix`, "demo", "/home/ubuntu/demo", false},
		{`\\?\unc\wsl$\Ubuntu\home\ubuntu\demo`, "demo", "/home/ubuntu/demo", false},
		{`C:\Users\u\Documents\Codex\draft`, "personal", "C:/Users/u/Documents/Codex", false},
		{"/home/u/.t3/scratch/session", "personal", "/home/u/.t3/scratch", false},
		{"/home/u/shrimp-pilot/nested", "", "/home/u/shrimp-pilot/nested", true},
		{"/home/u/venue-eval-test", "", "/home/u/venue-eval-test", true},
		{"/home/u/t3-rd-check", "", "/home/u/t3-rd-check", true},
		{"/home/ubuntu", "personal", "/home/ubuntu", false},
		{`C:\Users\demo`, "personal", "C:/Users/demo", false},
		{"/home/u/.t3/worktrees/acme-app/wt-1", "acme-app", "/home/u/.t3/worktrees/acme-app", false},
		{"/tmp/example", "", "/tmp/example", true},
	} {
		slug, root, skip := ResolveProject(tt.path)
		if slug != tt.slug || root != tt.root || skip != tt.skip {
			t.Errorf("ResolveProject(%q) = %q, %q, %t", tt.path, slug, root, skip)
		}
	}
}

func TestParseTranscript(t *testing.T) {
	for _, tt := range []struct {
		name, source string
		lines        []string
	}{
		{"rollout-demo.jsonl", "codex", []string{
			`{"type":"session_meta","payload":{"id":"session","cwd":"/home/demo","timestamp":"2026-01-02T03:04:05Z"}}`,
			`{"type":"event_msg","payload":{"type":"user_message","message":"check TOKEN=sample"}}`,
			`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"check TOKEN=sample"}]}}`,
			`{"type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","input":"*** Update File: example.go"}}`,
			`{"type":"response_item","payload":{"role":"assistant","phase":"commentary","content":"progress"}}`,
			`{"type":"event_msg","payload":{"type":"agent_message","message":"done"}}`,
		}},
		{"transcript.jsonl", "antigravity", []string{
			`{"type":"session","id":"session","cwd":"/home/demo","startedAt":"2026-01-02T03:04:05Z"}`,
			`{"role":"user","content":"check TOKEN=sample"}`,
			`{"role":"model","content":"done","touchedFiles":["example.go"]}`,
		}},
		{"demo.jsonl", "claude", []string{
			`{"type":"user","sessionId":"session","cwd":"/home/demo","timestamp":"2026-01-02T03:04:05Z","message":{"role":"user","content":"check TOKEN=sample"}}`,
			`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","input":{"file_path":"example.go"}},{"type":"text","text":"done"}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","content":"ignored"}]}}`,
		}},
	} {
		t.Run(tt.source, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tt.name)
			oversized := `{"type":"tool_output","text":"` + strings.Repeat("x", maxTranscriptLine) + `"}`
			lines := append([]string{oversized}, tt.lines...)
			if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0600); err != nil {
				t.Fatal(err)
			}
			record, err := ParseTranscript(path)
			if err != nil {
				t.Fatal(err)
			}
			want := []Turn{{UserText: "check [REDACTED]", FinalAnswer: "done", TouchedFiles: []string{"example.go"}}}
			if record.Source != tt.source || record.SessionID != "session" || record.CWD != "/home/demo" ||
				record.StartedAt.IsZero() || record.IsSubagent || !reflect.DeepEqual(record.Turns, want) {
				t.Fatalf("unexpected transcript: %+v", record)
			}
		})
	}

	// Verify T3 delegated subagent prompt detection
	subPath := filepath.Join(t.TempDir(), "sub.jsonl")
	subLine := `{"type":"user","sessionId":"sub1","cwd":"/home/demo","timestamp":"2026-01-02T03:04:05Z","message":{"role":"user","content":"[T3 Code: the agent in T3 thread \"abc\" sent this message, not the user.]\n\nAct as the implementation sub-agent"}}`
	if err := os.WriteFile(subPath, []byte(subLine), 0600); err != nil {
		t.Fatal(err)
	}
	subRec, err := ParseTranscript(subPath)
	if err != nil || !subRec.IsSubagent {
		t.Fatalf("expected IsSubagent=true, got rec=%+v err=%v", subRec, err)
	}

	// Verify Antigravity transcript_full.jsonl extracts brain/<uuid> as SessionID
	brainLogs := filepath.Join(t.TempDir(), "brain", "conv-uuid-1234", ".system_generated", "logs")
	if err := os.MkdirAll(brainLogs, 0700); err != nil {
		t.Fatal(err)
	}
	fullPath := filepath.Join(brainLogs, "transcript_full.jsonl")
	fullLines := strings.Join([]string{
		`{"type":"SYSTEM_MESSAGE","created_at":"2026-02-01T00:00:00Z","content":"Command Working Directory: /workspace/acme-app"}`,
		`{"type":"USER_INPUT","created_at":"2026-02-01T00:00:01Z","content":"<USER_REQUEST><user_request>hello</user_request></USER_REQUEST>"}`,
		`{"type":"PLANNER_RESPONSE","created_at":"2026-02-01T00:00:02Z","content":"world"}`,
	}, "\n")
	if err := os.WriteFile(fullPath, []byte(fullLines), 0600); err != nil {
		t.Fatal(err)
	}
	fullRec, err := ParseTranscript(fullPath)
	if err != nil || fullRec.Source != "antigravity" || fullRec.SessionID != "conv-uuid-1234" || fullRec.CWD != "/workspace/acme-app" {
		t.Fatalf("unexpected transcript_full parse: %+v err=%v", fullRec, err)
	}
}
