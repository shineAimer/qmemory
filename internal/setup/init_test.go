package setup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitDryRunApplyAndIdempotency(t *testing.T) {
	home := t.TempDir()
	for _, sub := range []string{".claude", ".codex", ".cursor"} {
		if err := os.MkdirAll(filepath.Join(home, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Seed existing settings to ensure preservation and backup creation
	claudeCfg := filepath.Join(home, ".claude", "settings.json")
	if err := os.WriteFile(claudeCfg, []byte(`{"theme":"dark","mcpServers":{"other":{"command":"echo"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	codexCfg := filepath.Join(home, ".codex", "config.toml")
	if err := os.WriteFile(codexCfg, []byte("model = \"gpt-6.3-astra\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run must not mutate files
	dry, err := Run(Options{HomeDir: home, BinaryPath: "/usr/local/bin/qmemory", Apply: false})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if len(dry.Results) != 3 {
		t.Fatalf("expected 3 client results, got %d", len(dry.Results))
	}
	for _, r := range dry.Results {
		if r.Status != "would_configure" {
			t.Fatalf("expected would_configure for %s, got %+v", r.Client, r)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".cursor", "mcp.json")); !os.IsNotExist(err) {
		t.Fatalf("dry run created cursor mcp.json")
	}

	// 2. Apply configures all 3 and backs up existing configs
	applied, err := Run(Options{HomeDir: home, BinaryPath: "/usr/local/bin/qmemory", Apply: true})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, r := range applied.Results {
		if r.Status != "configured" {
			t.Fatalf("expected configured for %s, got %+v", r.Client, r)
		}
	}

	// Verify existing Claude settings preserved
	rawClaude, err := os.ReadFile(claudeCfg)
	if err != nil {
		t.Fatal(err)
	}
	var parsedClaude map[string]any
	if err := json.Unmarshal(rawClaude, &parsedClaude); err != nil {
		t.Fatal(err)
	}
	if parsedClaude["theme"] != "dark" {
		t.Fatalf("existing claude theme lost: %+v", parsedClaude)
	}
	if _, err := os.Stat(claudeCfg + ".qmemory.bak"); err != nil {
		t.Fatalf("missing claude backup: %v", err)
	}
	rawCodex, err := os.ReadFile(codexCfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawCodex), `model = "gpt-6.3-astra"`) || !strings.Contains(string(rawCodex), `[mcp_servers.qmemory]`) {
		t.Fatalf("unexpected codex config:\n%s", string(rawCodex))
	}

	// 3. Re-running apply is strictly idempotent
	second, err := Run(Options{HomeDir: home, BinaryPath: "/usr/local/bin/qmemory", Apply: true})
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	for _, r := range second.Results {
		if r.Status != "already_configured" {
			t.Fatalf("expected already_configured for %s, got %+v", r.Client, r)
		}
	}
}

func TestInitRejectsUnsupportedClient(t *testing.T) {
	if _, err := Run(Options{HomeDir: t.TempDir(), Clients: []string{"unknown"}}); err == nil {
		t.Fatal("expected error for unsupported client")
	}
}

func TestInitRefusesOverwriteUnexpectedHookShape(t *testing.T) {
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(claudeDir, "settings.json")
	orig := `{"hooks":{"Stop":{"legacy":"keep-me"}}}`
	if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Run(Options{HomeDir: home, BinaryPath: "qmemory", Clients: []string{"claude"}, Apply: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.Results) != 1 || res.Results[0].Status != "error" {
		t.Fatalf("expected error status refusing overwrite, got %+v", res.Results)
	}
	after, _ := os.ReadFile(cfgPath)
	if string(after) != orig {
		t.Fatalf("original settings.json was mutated: %s", string(after))
	}
}
