package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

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
		_ = runHook(ctx, args)
		fmt.Println("{}")
		return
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
	root := strings.TrimSpace(vaultFlag)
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

	cwd := strings.TrimSpace(*cwdFlag)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	srv := mcp.NewServer(vault, cwd)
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

	ext := extract.NewExtractor(extract.ConfigFromEnv())
	rep, err := backfill.Run(ctx, vault, ext, backfill.Options{
		ProjectFilter:    *project,
		ExplicitFiles:    files,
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

func runHook(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	fileFlag := fs.String("file", "", "Optional transcript file path")
	if err := fs.Parse(args); err != nil {
		return err
	}

	tPath := strings.TrimSpace(*fileFlag)
	var cwdHint string
	if tPath == "" {
		raw, _ := io.ReadAll(io.LimitReader(os.Stdin, 2<<20))
		if len(raw) > 0 {
			var payload map[string]any
			if json.Unmarshal(raw, &payload) == nil {
				for _, k := range []string{"transcript_path", "transcriptPath"} {
					if v, ok := payload[k].(string); ok && strings.TrimSpace(v) != "" {
						tPath = strings.TrimSpace(v)
						break
					}
				}
				for _, k := range []string{"cwd", "workingDirectory", "workspaceRoot"} {
					if v, ok := payload[k].(string); ok && strings.TrimSpace(v) != "" {
						cwdHint = strings.TrimSpace(v)
						break
					}
				}
				if tPath == "" {
					if art, ok := payload["artifactDir"].(string); ok && art != "" {
						cand := filepath.Join(art, ".system_generated", "logs", "transcript.jsonl")
						if _, err := os.Stat(cand); err == nil {
							tPath = cand
						}
					}
				}
			}
		}
	}
	if tPath == "" {
		return nil
	}

	rec, err := ingest.ParseTranscript(tPath)
	if err != nil || extract.ShouldPreSkip(rec) || rec.IsSubagent {
		return err
	}
	if rec.CWD == "" && cwdHint != "" {
		rec.CWD = cwdHint
	}
	proj := "personal"
	if rec.CWD != "" {
		slug, _, skip := ingest.ResolveProject(rec.CWD)
		if skip {
			return nil
		}
		proj = store.SanitizeProjectSlug(slug)
	}

	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return err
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
		return nil
	}

	ext := extract.NewExtractor(extract.ConfigFromEnv())
	saved, _, _, err := backfill.IngestSingleSession(ctx, vault, ext, proj, tPath, rec)
	if err != nil {
		return err
	}
	return vault.MarkSessionIngested(sKey, rec.Source, proj, tPath, digest, saved)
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
	fmt.Fprintln(os.Stderr, `qmemory v0.1 - Local-first Markdown + SQLite FTS5 Knowledge Base

Commands:
  qmemory backfill [--project <slug>] [--limit <n>] [--file <jsonl>] [--dry-run]
  qmemory mcp      [--cwd <dir>] [--vault <dir>]
  qmemory hook     [--file <jsonl>] [--vault <dir>]
  qmemory sync     [--vault <dir>]
  qmemory search   [--cwd <dir>] [--limit <n>] [--archived] <query>
  qmemory read     [--cwd <dir>] [--history] <card-id>
  qmemory status   [--vault <dir>]`)
}
