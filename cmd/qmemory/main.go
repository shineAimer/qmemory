package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"qmemory/internal/backfill"
	"qmemory/internal/extract"
	"qmemory/internal/ingest"
	"qmemory/internal/mcp"
	"qmemory/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "mcp":
		err = runMCP(args)
	case "backfill":
		err = runBackfill(ctx, args)
	case "hook":
		// Stop hooks must never fail or block the host AI client
		isWorker, hookErr := runHook(ctx, args)
		if !isWorker {
			fmt.Println("{}")
		}
		_ = hookErr
		return
	case "index":
		err = runIndex(args)
	case "sync":
		err = runSync(args)
	case "search":
		err = runSearch(args)
	case "read":
		err = runRead(args)
	case "status":
		err = runStatus(args)
	case "help", "-h", "--help":
		printUsage()
		return
	default:
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "qmemory %s error: %v\n", cmd, err)
		os.Exit(1)
	}
}

func openDefaultVault(vaultFlag string) (*store.Vault, error) {
	root := ingest.TranslateHostPath(vaultFlag)
	if root == "" {
		var err error
		root, err = store.DefaultVaultRoot()
		if err != nil {
			return nil, err
		}
	}
	return store.OpenVault(root)
}

func resolveWorkingScope(cwdFlag string) (string, []string) {
	cwd := strings.TrimSpace(cwdFlag)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	proj := "personal"
	if slug, _, skip := ingest.ResolveProject(cwd); !skip && slug != "" {
		proj = store.SanitizeProjectSlug(slug)
	}
	scope := []string{proj}
	if proj != "personal" {
		scope = append(scope, "personal")
	}
	return cwd, scope
}

func runMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory (defaults to QMEMORY_HOME or ~/.local/share/qmemory/vault)")
	cwdFlag := fs.String("cwd", "", "Working directory to lock project scope (defaults to process CWD)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return err
	}
	defer vault.Close()

	explicitCWD := strings.TrimSpace(*cwdFlag) != ""
	cwd := strings.TrimSpace(*cwdFlag)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	srv := mcp.NewServer(vault, cwd)
	if explicitCWD {
		srv.DisableInitNarrowing()
	}
	return srv.ServeStdio(os.Stdin, os.Stdout)
}

type multiStringFlag []string

func (m *multiStringFlag) String() string { return strings.Join(*m, ",") }
func (m *multiStringFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func runBackfill(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("backfill", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	project := fs.String("project", "", "Only process sessions belonging to this project slug")
	limit := fs.Int("limit", 0, "Maximum number of sessions to distill via LLM (0 = all matching)")
	dryRun := fs.Bool("dry-run", false, "Only scan, normalize, and print project breakdown without calling LLM")
	includeSub := fs.Bool("include-subagents", false, "Also ingest delegated subagent child sessions")
	var files multiStringFlag
	fs.Var(&files, "file", "Explicit transcript JSONL path (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return err
	}
	defer vault.Close()

	var normalizedFiles []string
	for _, f := range files {
		if tf := ingest.TranslateHostPath(f); tf != "" {
			normalizedFiles = append(normalizedFiles, tf)
		}
	}

	ext := extract.NewExtractor(extract.ConfigFromEnv())
	rep, err := backfill.Run(ctx, vault, ext, backfill.Options{
		ProjectFilter:    *project,
		ExplicitFiles:    normalizedFiles,
		Limit:            *limit,
		DryRun:           *dryRun,
		IncludeSubagents: *includeSub,
		Out:              os.Stdout,
	})
	if err != nil {
		return err
	}
	out, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(out))
	return nil
}

func parseHookPayload(raw []byte) (tPath string, cwdHint string, skip bool) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return "", "", true
	}
	var payload map[string]any
	if json.Unmarshal(raw, &payload) != nil {
		return "", "", true
	}
	// Skip mid-turn pauses (Antigravity fullyIdle=false or 0) or explicit child subagents
	switch idle := payload["fullyIdle"].(type) {
	case bool:
		if !idle {
			return "", "", true
		}
	case float64:
		if idle == 0 {
			return "", "", true
		}
	}
	for _, parentKey := range []string{"parentConversationId", "parent_thread_id", "parentThreadId"} {
		if v, ok := payload[parentKey].(string); ok && strings.TrimSpace(v) != "" {
			return "", "", true
		}
	}

	for _, k := range []string{"transcript_path", "transcriptPath"} {
		if v, ok := payload[k].(string); ok && strings.TrimSpace(v) != "" {
			tPath = ingest.TranslateHostPath(v)
			break
		}
	}
	for _, k := range []string{"cwd", "workingDirectory", "workspaceRoot"} {
		if v, ok := payload[k].(string); ok && strings.TrimSpace(v) != "" {
			cwdHint = ingest.TranslateHostPath(v)
			break
		}
	}
	if tPath == "" {
		if art, ok := payload["artifactDir"].(string); ok && strings.TrimSpace(art) != "" {
			cand := filepath.Join(ingest.TranslateHostPath(art), ".system_generated", "logs", "transcript.jsonl")
			if _, err := os.Stat(cand); err == nil {
				tPath = cand
			}
		}
	}
	// Fallback: lookup by session_id / conversationId in ~/.codex/sessions or ~/.claude/projects
	if tPath == "" {
		var sid string
		for _, k := range []string{"session_id", "sessionId", "conversationId"} {
			if v, ok := payload[k].(string); ok && strings.TrimSpace(v) != "" {
				sid = strings.TrimSpace(v)
				break
			}
		}
		if sid != "" {
			tPath = locateTranscriptBySessionID(sid)
		}
	}
	return tPath, cwdHint, tPath == ""
}

func isSkippedWindowsProfile(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "public", "default", "default user", "all users":
		return true
	default:
		return false
	}
}

func locateTranscriptBySessionID(sid string) string {
	var roots []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		roots = append(roots,
			filepath.Join(home, ".codex", "sessions"),
			filepath.Join(home, ".claude", "projects"),
		)
	}
	if winUser := strings.TrimSpace(os.Getenv("USERNAME")); winUser != "" && !strings.ContainsAny(winUser, `/\..`) && !isSkippedWindowsProfile(winUser) {
		base := filepath.Join("/mnt/c/Users", winUser)
		if st, err := os.Stat(base); err == nil && st.IsDir() {
			roots = append(roots,
				filepath.Join(base, ".codex", "sessions"),
				filepath.Join(base, ".claude", "projects"),
			)
			return locateTranscriptInRoots(sid, roots)
		}
	}
	if winUsers, err := os.ReadDir("/mnt/c/Users"); err == nil {
		for _, u := range winUsers {
			if !u.IsDir() || isSkippedWindowsProfile(u.Name()) {
				continue
			}
			base := filepath.Join("/mnt/c/Users", u.Name())
			roots = append(roots,
				filepath.Join(base, ".codex", "sessions"),
				filepath.Join(base, ".claude", "projects"),
			)
		}
	}
	return locateTranscriptInRoots(sid, roots)
}

func locateTranscriptInRoots(sid string, roots []string) string {
	sid = strings.TrimSpace(sid)
	if len(sid) < 8 || strings.ContainsAny(sid, `/\..`) {
		return ""
	}
	exactFile := sid + ".jsonl"
	rolloutSuffix := "-" + sid + ".jsonl"
	for _, root := range roots {
		var found string
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			name := d.Name()
			if name == exactFile || (strings.HasPrefix(name, "rollout-") && strings.HasSuffix(name, rolloutSuffix)) {
				found = p
				return fs.SkipAll
			}
			return nil
		})
		if found != "" {
			return found
		}
	}
	return ""
}

func appendHookLog(vaultRoot, msg string) {
	if vaultRoot == "" {
		return
	}
	logPath := filepath.Join(filepath.Dir(vaultRoot), "hook.log")
	cleanMsg, _ := ingest.Redact(strings.ReplaceAll(msg, "\n", " "))
	line := fmt.Sprintf("%s %s\n", time.Now().UTC().Format(time.RFC3339), cleanMsg)
	if st, err := os.Stat(logPath); err == nil && st.Size() > (512<<10) {
		_ = os.WriteFile(logPath, []byte(line), 0o600)
		return
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line)
}

func runHook(ctx context.Context, args []string) (isWorker bool, err error) {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	fileFlag := fs.String("file", "", "Optional transcript file path")
	cwdFlag := fs.String("cwd", "", "Optional working directory hint")
	asyncFlag := fs.Bool("async", false, "Detach background worker immediately (<20ms) so Stop hooks never block")
	workerFlag := fs.Bool("worker", false, "Internal detached background worker mode")
	if err := fs.Parse(args); err != nil {
		return false, err
	}

	tPath := ingest.TranslateHostPath(*fileFlag)
	cwdHint := ingest.TranslateHostPath(*cwdFlag)
	if tPath == "" && !*workerFlag {
		raw, _ := io.ReadAll(io.LimitReader(os.Stdin, 2<<20))
		var skip bool
		tPath, cwdHint, skip = parseHookPayload(raw)
		if skip {
			return false, nil
		}
	}
	if tPath == "" {
		return *workerFlag, nil
	}

	if *asyncFlag && !*workerFlag {
		exe, exeErr := os.Executable()
		if exeErr != nil {
			return false, exeErr
		}
		childArgs := []string{"hook", "--worker", "--file", tPath}
		if cwdHint != "" {
			childArgs = append(childArgs, "--cwd", cwdHint)
		}
		if strings.TrimSpace(*vaultDir) != "" {
			childArgs = append(childArgs, "--vault", strings.TrimSpace(*vaultDir))
		}
		cmd := exec.Command(exe, childArgs...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.Stdin = nil
		cmd.Stdout = nil
		cmd.Stderr = nil
		if startErr := cmd.Start(); startErr != nil {
			return false, startErr
		}
		_ = cmd.Process.Release()
		return false, nil
	}

	rec, err := ingest.ParseTranscript(tPath)
	if err != nil || extract.ShouldPreSkip(rec) || rec.IsSubagent {
		return *workerFlag, err
	}
	if rec.CWD == "" && cwdHint != "" {
		rec.CWD = cwdHint
	}
	proj := "personal"
	if rec.CWD != "" {
		slug, _, skip := ingest.ResolveProject(rec.CWD)
		if skip {
			return *workerFlag, nil
		}
		proj = store.SanitizeProjectSlug(slug)
	}

	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return *workerFlag, err
	}
	defer vault.Close()

	h := sha256.New()
	_, _ = io.WriteString(h, proj+"\n")
	for _, t := range rec.Turns {
		_, _ = io.WriteString(h, t.UserText+"\n"+t.FinalAnswer+"\n")
	}
	digest := hex.EncodeToString(h.Sum(nil))
	sKey := fmt.Sprintf("%s:%s", rec.Source, rec.SessionID)
	if already, err := vault.IsSessionIngested(sKey, digest); err == nil && already {
		return *workerFlag, nil
	}

	ext := extract.NewExtractor(extract.ConfigFromEnv())
	saved, _, _, err := backfill.IngestSingleSession(ctx, vault, ext, proj, tPath, rec)
	if err != nil {
		appendHookLog(vault.Root(), fmt.Sprintf("hook_error session=%s project=%s err=%v", sKey, proj, err))
		return *workerFlag, err
	}
	markErr := vault.MarkSessionIngested(sKey, rec.Source, proj, tPath, digest, saved)
	appendHookLog(vault.Root(), fmt.Sprintf("hook_ok session=%s project=%s cards_saved=%d", sKey, proj, saved))
	return *workerFlag, markErr
}

func runIndex(args []string) error {
	fs := flag.NewFlagSet("index", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	cwdFlag := fs.String("cwd", "", "Working directory scope")
	if err := fs.Parse(args); err != nil {
		return err
	}
	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return err
	}
	defer vault.Close()

	_, scope := resolveWorkingScope(*cwdFlag)
	if len(scope) == 0 {
		return nil
	}
	idx, err := vault.ReadProjectIndex(scope[0])
	if err != nil {
		return err
	}
	if idx != "" {
		fmt.Println(idx)
	}
	return nil
}

func runSync(args []string) error {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	rebuild := fs.Bool("rebuild", false, "Force full FTS5 re-index from Markdown files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return err
	}
	defer vault.Close()
	var changed int
	if *rebuild {
		changed, err = vault.RebuildIndex()
	} else {
		changed, err = vault.Sync()
	}
	if err != nil {
		return err
	}
	fmt.Printf("Synced vault %s (%d files indexed/updated)\n", vault.Root(), changed)
	return nil
}

func runSearch(args []string) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	cwdFlag := fs.String("cwd", "", "Working directory scope")
	limit := fs.Int("limit", 8, "Max results")
	archived := fs.Bool("archived", false, "Include superseded historical cards")
	if err := fs.Parse(args); err != nil {
		return err
	}
	query := strings.Join(fs.Args(), " ")

	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return err
	}
	defer vault.Close()

	_, scope := resolveWorkingScope(*cwdFlag)
	res, err := vault.Search(scope, query, *limit, *archived)
	if err != nil {
		return err
	}
	out, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(out))
	return nil
}

func runRead(args []string) error {
	fs := flag.NewFlagSet("read", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	cwdFlag := fs.String("cwd", "", "Working directory scope")
	history := fs.Bool("history", false, "Include superseded history chain")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: qmemory read [--cwd <dir>] [--history] <card-id>")
	}
	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return err
	}
	defer vault.Close()

	_, scope := resolveWorkingScope(*cwdFlag)
	res, err := vault.ReadCard(scope, fs.Arg(0), *history)
	if err != nil {
		return err
	}
	fmt.Println(res.Markdown)
	for i, prev := range res.History {
		fmt.Printf("\n--- [历史旧版 #%d] ---\n%s", i+1, prev)
	}
	return nil
}

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return err
	}
	defer vault.Close()

	stats, sessions, err := vault.Stats()
	if err != nil {
		return err
	}
	out, _ := json.MarshalIndent(map[string]any{
		"vault_root":        vault.Root(),
		"ingested_sessions": sessions,
		"projects":          stats,
	}, "", "  ")
	fmt.Println(string(out))
	return nil
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `qmemory v0.2 - Local-first Markdown + SQLite FTS5 Knowledge Base

Commands:
  qmemory backfill [--project <slug>] [--limit <n>] [--file <jsonl>] [--dry-run]
  qmemory mcp      [--cwd <dir>] [--vault <dir>]
  qmemory hook     [--async] [--file <jsonl>] [--cwd <dir>] [--vault <dir>]
  qmemory index    [--cwd <dir>] [--vault <dir>]
  qmemory sync     [--rebuild] [--vault <dir>]
  qmemory search   [--cwd <dir>] [--limit <n>] [--archived] <query>
  qmemory read     [--cwd <dir>] [--history] <card-id>
  qmemory status   [--vault <dir>]`)
}
