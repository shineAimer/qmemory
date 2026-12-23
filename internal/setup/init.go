// Package setup implements safe, idempotent `qmemory init` client detection and configuration.
package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Options controls `qmemory init` behavior.
type Options struct {
	HomeDir    string
	BinaryPath string
	Clients    []string // empty or ["all"] inspects all supported clients
	Apply      bool     // false = dry-run preview (default safe mode)
}

// ClientResult reports detection and action status for one AI client.
type ClientResult struct {
	Client     string `json:"client"`
	ConfigPath string `json:"config_path"`
	Detected   bool   `json:"detected"`
	Status     string `json:"status"` // "would_configure" | "configured" | "already_configured" | "not_detected" | "error"
	BackupPath string `json:"backup_path,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

// PlanResult aggregates results across all inspected clients.
type PlanResult struct {
	Apply      bool           `json:"apply"`
	BinaryPath string         `json:"binary_path"`
	Results    []ClientResult `json:"results"`
}

var supportedClients = []string{"claude", "codex", "cursor"}

// Run inspects supported AI client configs and optionally writes MCP/Hook entries idempotently.
func Run(opts Options) (*PlanResult, error) {
	home := strings.TrimSpace(opts.HomeDir)
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve home dir: %w", err)
		}
	}
	bin := strings.TrimSpace(opts.BinaryPath)
	if bin == "" {
		bin = "qmemory"
	}

	targets, err := normalizeClients(opts.Clients)
	if err != nil {
		return nil, err
	}

	res := &PlanResult{
		Apply:      opts.Apply,
		BinaryPath: bin,
		Results:    make([]ClientResult, 0, len(targets)),
	}
	for _, client := range targets {
		switch client {
		case "claude":
			res.Results = append(res.Results, configureClaude(home, bin, opts.Apply))
		case "codex":
			res.Results = append(res.Results, configureCodex(home, bin, opts.Apply))
		case "cursor":
			res.Results = append(res.Results, configureCursor(home, bin, opts.Apply))
		}
	}
	return res, nil
}

func normalizeClients(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return append([]string(nil), supportedClients...), nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, entry := range raw {
		for _, part := range strings.Split(entry, ",") {
			name := strings.ToLower(strings.TrimSpace(part))
			if name == "" {
				continue
			}
			if name == "all" {
				return append([]string(nil), supportedClients...), nil
			}
			switch name {
			case "claude", "codex", "cursor":
				if !seen[name] {
					seen[name] = true
					out = append(out, name)
				}
			default:
				return nil, fmt.Errorf("unsupported client %q (supported: claude, codex, cursor, all)", name)
			}
		}
	}
	if len(out) == 0 {
		return append([]string(nil), supportedClients...), nil
	}
	return out, nil
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func configureClaude(home, bin string, apply bool) ClientResult {
	baseDir := filepath.Join(home, ".claude")
	cfgPath := filepath.Join(baseDir, "settings.json")
	r := ClientResult{Client: "claude", ConfigPath: cfgPath, Detected: dirExists(baseDir)}
	if !r.Detected {
		r.Status = "not_detected"
		r.Detail = "~/.claude directory not found"
		return r
	}

	doc, existed, err := readJSONObject(cfgPath)
	if err != nil {
		r.Status = "error"
		r.Detail = err.Error()
		return r
	}

	changed := false
	mcpServers, err := ensureMap(doc, "mcpServers")
	if err != nil {
		r.Status = "error"
		r.Detail = err.Error()
		return r
	}
	if _, ok := mcpServers["qmemory"]; !ok {
		mcpServers["qmemory"] = map[string]any{
			"command": bin,
			"args":    []string{"mcp"},
		}
		changed = true
	}

	hooksMap, err := ensureMap(doc, "hooks")
	if err != nil {
		r.Status = "error"
		r.Detail = err.Error()
		return r
	}
	hookCmd := shellQuoteIfNeeded(bin) + " hook --async"
	recallCmd := shellQuoteIfNeeded(bin) + " recall --hook --client claude"
	stopChanged, err := ensureCommandHook(hooksMap, "Stop", "qmemory hook", bin+" hook", hookCmd, 0, cfgPath)
	if err != nil {
		r.Status = "error"
		r.Detail = err.Error()
		return r
	}
	recallChanged, err := ensureCommandHook(hooksMap, "UserPromptSubmit", "qmemory recall", bin+" recall", recallCmd, 3, cfgPath)
	if err != nil {
		r.Status = "error"
		r.Detail = err.Error()
		return r
	}
	changed = changed || stopChanged || recallChanged

	if !changed {
		r.Status = "already_configured"
		r.Detail = "mcpServers.qmemory, Stop hook, and UserPromptSubmit recall hook already present"
		return r
	}
	if !apply {
		r.Status = "would_configure"
		r.Detail = "will add mcpServers.qmemory, Stop hook (" + hookCmd + "), and UserPromptSubmit recall hook (" + recallCmd + ")"
		return r
	}

	backup, err := writeJSONWithBackup(cfgPath, doc, existed)
	if err != nil {
		r.Status = "error"
		r.Detail = err.Error()
		return r
	}
	r.Status = "configured"
	r.BackupPath = backup
	r.Detail = "added mcpServers.qmemory, Stop hook, and UserPromptSubmit recall hook"
	return r
}

func hasCommandHook(hooksMap map[string]any, eventName, needle, altNeedle string) bool {
	raw, ok := hooksMap[eventName]
	if !ok {
		return false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return false
	}
	s := string(b)
	return strings.Contains(s, needle) || (altNeedle != "" && strings.Contains(s, altNeedle))
}

func ensureCommandHook(hooksMap map[string]any, eventName, needle, altNeedle, cmd string, timeoutSec int, cfgPath string) (bool, error) {
	if hasCommandHook(hooksMap, eventName, needle, altNeedle) {
		return false, nil
	}
	var list []any
	if raw, exists := hooksMap[eventName]; exists && raw != nil {
		existing, ok := raw.([]any)
		if !ok {
			return false, fmt.Errorf("unexpected non-array hooks.%s in %s; refusing to overwrite", eventName, cfgPath)
		}
		list = existing
	}
	entry := map[string]any{
		"type":    "command",
		"command": cmd,
	}
	if timeoutSec > 0 {
		entry["timeout"] = timeoutSec
	}
	list = append(list, map[string]any{
		"hooks": []any{entry},
	})
	hooksMap[eventName] = list
	return true, nil
}

func configureCursor(home, bin string, apply bool) ClientResult {
	baseDir := filepath.Join(home, ".cursor")
	cfgPath := filepath.Join(baseDir, "mcp.json")
	r := ClientResult{Client: "cursor", ConfigPath: cfgPath, Detected: dirExists(baseDir)}
	if !r.Detected {
		r.Status = "not_detected"
		r.Detail = "~/.cursor directory not found"
		return r
	}

	doc, existed, err := readJSONObject(cfgPath)
	if err != nil {
		r.Status = "error"
		r.Detail = err.Error()
		return r
	}
	mcpServers, err := ensureMap(doc, "mcpServers")
	if err != nil {
		r.Status = "error"
		r.Detail = err.Error()
		return r
	}
	if _, ok := mcpServers["qmemory"]; ok {
		r.Status = "already_configured"
		r.Detail = "mcpServers.qmemory already present"
		return r
	}
	mcpServers["qmemory"] = map[string]any{
		"command": bin,
		"args":    []string{"mcp"},
	}
	if !apply {
		r.Status = "would_configure"
		r.Detail = "will add mcpServers.qmemory"
		return r
	}
	backup, err := writeJSONWithBackup(cfgPath, doc, existed)
	if err != nil {
		r.Status = "error"
		r.Detail = err.Error()
		return r
	}
	r.Status = "configured"
	r.BackupPath = backup
	r.Detail = "added mcpServers.qmemory"
	return r
}

func configureCodex(home, bin string, apply bool) ClientResult {
	baseDir := filepath.Join(home, ".codex")
	cfgPath := filepath.Join(baseDir, "config.toml")
	hooksPath := filepath.Join(baseDir, "hooks.json")
	r := ClientResult{Client: "codex", ConfigPath: cfgPath, Detected: dirExists(baseDir)}
	if !r.Detected {
		r.Status = "not_detected"
		r.Detail = "~/.codex directory not found"
		return r
	}

	rawBytes, err := os.ReadFile(cfgPath)
	existed := true
	if errors.Is(err, os.ErrNotExist) {
		existed = false
		rawBytes = nil
	} else if err != nil {
		r.Status = "error"
		r.Detail = err.Error()
		return r
	}
	content := string(rawBytes)
	needMCP := !strings.Contains(content, "[mcp_servers.qmemory]")

	hooksDoc, hooksExisted, err := readJSONObject(hooksPath)
	if err != nil {
		r.Status = "error"
		r.Detail = err.Error()
		return r
	}
	hooksMap, err := ensureMap(hooksDoc, "hooks")
	if err != nil {
		r.Status = "error"
		r.Detail = err.Error()
		return r
	}
	hookCmd := shellQuoteIfNeeded(bin) + " hook --async"
	recallCmd := shellQuoteIfNeeded(bin) + " recall --hook --client codex"
	needStop, err := ensureCommandHook(hooksMap, "Stop", "qmemory hook", bin+" hook", hookCmd, 5, hooksPath)
	if err != nil {
		r.Status = "error"
		r.Detail = err.Error()
		return r
	}
	needRecall, err := ensureCommandHook(hooksMap, "UserPromptSubmit", "qmemory recall", bin+" recall", recallCmd, 3, hooksPath)
	if err != nil {
		r.Status = "error"
		r.Detail = err.Error()
		return r
	}
	needHook := needStop || needRecall

	if !needMCP && !needHook {
		r.Status = "already_configured"
		r.Detail = "[mcp_servers.qmemory], Stop hook, and UserPromptSubmit recall hook already present"
		return r
	}
	var actions []string
	if needMCP {
		actions = append(actions, "[mcp_servers.qmemory] in config.toml")
	}
	if needStop {
		actions = append(actions, "Stop hook in hooks.json ("+hookCmd+")")
	}
	if needRecall {
		actions = append(actions, "UserPromptSubmit recall hook in hooks.json ("+recallCmd+")")
	}
	if !apply {
		r.Status = "would_configure"
		r.Detail = "will add " + strings.Join(actions, " and ")
		return r
	}

	var backups []string
	if needMCP {
		if existed {
			backup := cfgPath + ".qmemory.bak"
			if bErr := writeAtomic(backup, rawBytes, 0o600); bErr != nil {
				r.Status = "error"
				r.Detail = "backup failed: " + bErr.Error()
				return r
			}
			backups = append(backups, backup)
		}
		block := fmt.Sprintf("\n[mcp_servers.qmemory]\ncommand = %q\nargs = [\"mcp\", \"--client\", \"codex\"]\n", bin)
		if strings.TrimSpace(content) == "" {
			block = strings.TrimLeft(block, "\n")
		} else if !strings.HasSuffix(content, "\n") {
			block = "\n" + block
		}
		if wErr := writeAtomic(cfgPath, []byte(content+block), 0o600); wErr != nil {
			r.Status = "error"
			r.Detail = wErr.Error()
			return r
		}
	}
	if needHook {
		hBackup, wErr := writeJSONWithBackup(hooksPath, hooksDoc, hooksExisted)
		if wErr != nil {
			r.Status = "error"
			r.Detail = wErr.Error()
			return r
		}
		if hBackup != "" {
			backups = append(backups, hBackup)
		}
	}
	r.Status = "configured"
	r.BackupPath = strings.Join(backups, ", ")
	r.Detail = "configured " + strings.Join(actions, " and ")
	return r
}

func readJSONObject(path string) (map[string]any, bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(string(raw)) == "" {
		return map[string]any{}, true, nil
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, true, fmt.Errorf("invalid json in %s: %w", path, err)
	}
	if doc == nil {
		doc = map[string]any{}
	}
	return doc, true, nil
}

func ensureMap(parent map[string]any, key string) (map[string]any, error) {
	raw, exists := parent[key]
	if !exists || raw == nil {
		m := map[string]any{}
		parent[key] = m
		return m, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected non-object %q field; refusing to overwrite", key)
	}
	return m, nil
}

func writeJSONWithBackup(path string, doc map[string]any, existed bool) (string, error) {
	var backup string
	if existed {
		orig, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		backup = path + ".qmemory.bak"
		if err := writeAtomic(backup, orig, 0o600); err != nil {
			return "", fmt.Errorf("backup failed: %w", err)
		}
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return backup, err
	}
	b = append(b, '\n')
	if err := writeAtomic(path, b, 0o600); err != nil {
		return backup, err
	}
	return backup, nil
}

func writeAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".qmemory-init-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func shellQuoteIfNeeded(s string) string {
	if !strings.ContainsAny(s, " \t'\"\\") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
