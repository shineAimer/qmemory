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

func TestTranslateHostPath(t *testing.T) {
	for _, tt := range []struct {
		raw, want string
	}{
		{`C:\Users\demo\.codex\sessions\a.jsonl`, "/mnt/c/Users/demo/.codex/sessions/a.jsonl"},
		{`\\?\C:\Users\demo\work\repo\`, "/mnt/c/Users/demo/work/repo"},
		{`C:\`, "/mnt/c"},
		{"C:", "/mnt/c"},
		{"d:/work/a.jsonl", "/mnt/d/work/a.jsonl"},
		{`\\wsl.localhost\Ubuntu\home\demo\a.jsonl`, "/home/demo/a.jsonl"},
		{`\\?\UNC\wsl$\Ubuntu\home\demo\a.jsonl`, "/home/demo/a.jsonl"},
		{`\\?\UNC\WSL.LOCALHOST\Ubuntu\home\demo\a.jsonl`, "/home/demo/a.jsonl"},
		{`\\wsl$\Ubuntu\home\demo\a.jsonl`, "/home/demo/a.jsonl"},
		{`\\wsl.localhost\Ubuntu\home\demo\..\work\a.jsonl`, "/home/work/a.jsonl"},
		{`\\wsl.localhost\Ubuntu\..\..\etc\passwd`, ""},
		{`\\wsl.localhost\..\Ubuntu\home\demo`, ""},
		{`C:\..\..\etc\passwd`, ""},
		{"/home/demo/./work/../a.jsonl", "/home/demo/a.jsonl"},
		{`/home/demo/a\b.jsonl`, `/home/demo/a\b.jsonl`},
		{"  ", ""},
	} {
		if got := TranslateHostPath(tt.raw); got != tt.want {
			t.Errorf("TranslateHostPath(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}
}

func TestResolveProjectIgnoreDirs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("QMEMORY_CONFIG", path)
	t.Setenv("QMEMORY_IGNORE_DIRS", "")
	if _, _, skip := ResolveProject("/home/demo/build-1"); skip {
		t.Fatal("unexpected default exclusion")
	}
	clean, _ := Redact(`{"ignore_dirs":["cache", " BUILD-* ", ""]}`)
	if err := os.WriteFile(path, []byte(clean), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QMEMORY_IGNORE_DIRS", " tmpdir, ,scratch-*,")
	for _, tc := range []struct {
		path string
		skip bool
	}{
		{"/home/demo/cache/sub", true},
		{"/home/demo/build-1", true},
		{`C:\Users\demo\TMPDIR\repo`, true},
		{"/home/demo/Scratch-xyz/sub", true},
		{"/home/demo/cache2", false},
		{"/home/demo/tmpdir2", false},
		{"/home/demo/custom-scratch-1", false},
	} {
		if _, _, got := ResolveProject(tc.path); got != tc.skip {
			t.Errorf("ResolveProject(%q) skip=%v", tc.path, got)
		}
	}
}

func TestResolveProject(t *testing.T) {
	t.Setenv("QMEMORY_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("QMEMORY_IGNORE_DIRS", "")
	for _, tt := range []struct {
		path, slug, root string
		skip             bool
	}{
		{`\\wsl.localhost\Ubuntu-24.04\home\demo\demo\.worktrees\fix`, "demo", "/home/demo/demo", false},
		{`\\?\unc\wsl$\Ubuntu\home\demo\demo`, "demo", "/home/demo/demo", false},
		{`C:\Users\u\Documents\Codex\draft`, "personal", "/mnt/c/Users/u/Documents/Codex", false},
		{"/home/u/.t3/scratch/session", "personal", "/home/u/.t3/scratch", false},
		{"/home/demo", "personal", "/home/demo", false},
		{`C:\Users\demo`, "personal", "/mnt/c/Users/demo", false},
		{"/home/u/.t3/worktrees/acme-app/wt-1", "acme-app", "/home/u/.t3/worktrees/acme-app", false},
		{"/mnt/c/windows/system32", "personal", "/mnt/c/windows/system32", false},
		{"c:/windows/system32", "personal", "/mnt/c/windows/system32", false},
		{`C:\Windows\System32`, "personal", "/mnt/c/Windows/System32", false},
		{`C:\Windows`, "personal", "/mnt/c/Windows", false},
		{`C:\`, "personal", "/mnt/c", false},
		{`D:\Users\demo`, "personal", "/mnt/d/Users/demo", false},
		{`\\?\C:\Users\demo\work\alpha`, "alpha", "/mnt/c/Users/demo/work/alpha", false},
		{`C:\Users\demo\AppData\Local\Programs\Codex`, "personal", "/mnt/c/Users/demo/AppData/Local/Programs/Codex", false},
		{`D:\Program Files\Codex`, "personal", "/mnt/d/Program Files/Codex", false},
		{`C:\Program Files\WindowsApps\Codex`, "personal", "/mnt/c/Program Files/WindowsApps/Codex", false},
		{"d:/WindowsApps/Codex", "personal", "/mnt/d/WindowsApps/Codex", false},
		{"d:/work/system32", "system32", "/mnt/d/work/system32", false},
		{"/tmp/example", "", "/tmp/example", true},
		{`\\wsl.localhost\Ubuntu\`, "", "/", true},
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

func TestIsScratchPath(t *testing.T) {
	for _, tt := range []struct {
		raw  string
		want bool
	}{
		{"/home/demo/.t3/scratch/2026-12-17-x-orca-abc", true},
		{"/home/demo/.t3/scratch", true},
		{`\\wsl.localhost\Ubuntu-24.04\home\demo\.t3\scratch\session-1`, true},
		{`C:\Users\demo\.t3\scratch\session-2`, true},
		{"/home/demo/projects/acme-app", false},
		{"/home/demo/.t3/worktrees/qmemory/wt-1", false},
		{"", false},
	} {
		if got := IsScratchPath(tt.raw); got != tt.want {
			t.Errorf("IsScratchPath(%q) = %t, want %t", tt.raw, got, tt.want)
		}
	}
}

func TestParseTranscriptSubagentSource(t *testing.T) {
	for _, tt := range []struct {
		name, source string
		want         bool
	}{
		{"guardian", `{"subagent":"guardian"}`, true},
		{"spawn", `{"subagent":{"thread_spawn":{"depth":1}}}`, true},
		{"missing", `{}`, false},
		{"plain", `"cli"`, false},
		{"null", `{"subagent":null}`, false},
		{"empty string", `{"subagent":" "}`, false},
		{"empty object", `{"subagent":{}}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout-demo.jsonl")
			line := `{"type":"session_meta","payload":{"source":` + tt.source + `}}`
			if err := os.WriteFile(path, []byte(line+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			record, err := ParseTranscript(path)
			if err != nil {
				t.Fatal(err)
			}
			if record.IsSubagent != tt.want {
				t.Errorf("IsSubagent = %t, want %t", record.IsSubagent, tt.want)
			}
		})
	}
}

func TestParseTranscriptClaudeSubagentPaths(t *testing.T) {
	base := t.TempDir()
	line := `{"type":"user","sessionId":"s1","cwd":"/home/demo/projects/acme-app","message":{"role":"user","content":"hello"}}` + "\n"
	cases := []struct {
		rel  string
		want bool
	}{
		{"main-session.jsonl", false},
		{"agent-1234.jsonl", true},
		{filepath.Join("parent-session", "subagents", "child-1.jsonl"), true},
	}
	for _, tc := range cases {
		full := filepath.Join(base, tc.rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		rec, err := ParseTranscript(full)
		if err != nil {
			t.Fatalf("ParseTranscript(%q): %v", tc.rel, err)
		}
		if rec.IsSubagent != tc.want {
			t.Errorf("ParseTranscript(%q).IsSubagent = %t, want %t", tc.rel, rec.IsSubagent, tc.want)
		}
	}
}
