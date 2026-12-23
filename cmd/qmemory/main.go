package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"qmemory/internal/backfill"
	"qmemory/internal/dashboard"
	"qmemory/internal/extract"
	"qmemory/internal/ingest"
	"qmemory/internal/mcp"
	"qmemory/internal/setup"
	"qmemory/internal/store"
	"qmemory/internal/telemetry"
	"qmemory/internal/ui"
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
	case "scan":
		err = runScan(ctx, args)
	case "hook":
		// Stop hooks must never fail or block the host AI client
		isWorker, hookErr := runHook(ctx, args)
		if !isWorker {
			fmt.Println("{}")
		}
		_ = hookErr
		return
	case "retry":
		err = runRetry(ctx, args)
	case "gc":
		err = runGC(args)
	case "move":
		err = runMove(args)
	case "ui":
		err = runUI(ctx, args)
	case "init":
		err = runInit(args)
	case "index":
		err = runIndex(args)
	case "sync":
		err = runSync(args)
	case "search":
		err = runSearch(args)
	case "recall":
		err = runRecall(args)
	case "read":
		err = runRead(args)
	case "status":
		err = runStatus(args)
	case "report", "doctor":
		err = runReport(args)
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
	clientFlag := fs.String("client", "", "Optional client label for telemetry (e.g. codex-wsl, codex-win)")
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
	if strings.TrimSpace(*clientFlag) != "" {
		srv.SetClient(*clientFlag)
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

var debounceSeq uint64

func hookDigest(proj string, rec *ingest.SessionRecord) string {
	return backfill.SessionDigest(proj, rec)
}

func sessionHashPrefix(sessionKey string) string {
	sum := sha256.Sum256([]byte(sessionKey))
	return hex.EncodeToString(sum[:8])
}

// tryLockSessionIngest acquires a non-blocking per-session flock so two workers
// arriving near the cooldown boundary cannot call the LLM concurrently for the same session.
func tryLockSessionIngest(vaultRoot, sessionKey string) (unlock func(), busy bool) {
	if strings.TrimSpace(vaultRoot) == "" {
		return func() {}, false
	}
	dir := filepath.Join(filepath.Dir(vaultRoot), "debounce")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return func() {}, false // fail-open
	}
	lockPath := filepath.Join(dir, sessionHashPrefix(sessionKey)+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}, false // fail-open
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, true
		}
		return func() {}, false // fail-open on unsupported fs
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, false
}

func withDebounceMarkerLock(dir, sessionKey string, fn func() error) error {
	lockPath := filepath.Join(dir, sessionHashPrefix(sessionKey)+".tok.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}()
	return fn()
}

// debounceHookWorker performs trailing-edge coalescing for rapid turns in the same session:
// if the session was ingested within `cooldown` (or forceWait is true because another worker
// is currently calling the LLM for this session), it writes a per-session marker and waits;
// if a newer hook overwrites the marker while sleeping, the older worker exits cleanly without
// calling the LLM while the newest worker ingests all accumulated turns once the cooldown ends.
// If the marker cannot be written (read-only dir / disk full), it fails open so the final turn is never lost.
func debounceHookWorker(ctx context.Context, vaultRoot, sessionKey string, cooldown time.Duration, lastProcessed time.Time, forceWait bool) (proceed bool, waited bool, cancelled bool) {
	if cooldown <= 0 || strings.TrimSpace(vaultRoot) == "" {
		return true, false, false
	}
	wait := cooldown
	if !forceWait {
		if lastProcessed.IsZero() {
			return true, false, false
		}
		wait = cooldown - time.Since(lastProcessed)
		if wait <= 0 {
			return true, false, false
		}
	}
	dir := filepath.Join(filepath.Dir(vaultRoot), "debounce")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return true, false, false // fail-open
	}
	markerPath := filepath.Join(dir, sessionHashPrefix(sessionKey)+".tok")
	token := fmt.Sprintf("%d-%d-%d", os.Getpid(), time.Now().UnixNano(), atomic.AddUint64(&debounceSeq, 1))

	writeErr := withDebounceMarkerLock(dir, sessionKey, func() error {
		tmp, err := os.CreateTemp(dir, ".tok-*")
		if err != nil {
			return err
		}
		tmpPath := tmp.Name()
		_, wErr := tmp.WriteString(token)
		_ = tmp.Chmod(0o600)
		_ = tmp.Close()
		if wErr != nil {
			_ = os.Remove(tmpPath)
			return wErr
		}
		if err := os.Rename(tmpPath, markerPath); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		return nil
	})
	if writeErr != nil {
		return true, false, false // fail-open
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		_ = withDebounceMarkerLock(dir, sessionKey, func() error {
			if got, rErr := os.ReadFile(markerPath); rErr == nil && string(got) == token {
				_ = os.Remove(markerPath)
			}
			return nil
		})
		return false, true, true
	case <-timer.C:
	}

	claimed := false
	checkErr := withDebounceMarkerLock(dir, sessionKey, func() error {
		got, readErr := os.ReadFile(markerPath)
		if readErr != nil || string(got) != token {
			return nil
		}
		_ = os.Remove(markerPath)
		claimed = true
		return nil
	})
	if checkErr != nil {
		return true, true, false // fail-open on transient lock error
	}
	return claimed, true, false
}

// acquireHookSessionLock coordinates per-session locking and trailing-edge cooldown waiting.
// If another worker is mid-LLM-call (busy) or the session was recently ingested within cooldown,
// it waits once via debounceHookWorker, re-parses the latest transcript (when parseFn is non-nil),
// re-checks IsSessionIngested, and acquires the lock without sleeping a second cooldown once waited.
func acquireHookSessionLock(
	ctx context.Context,
	vault *store.Vault,
	proj, sKey string,
	cooldown time.Duration,
	rec *ingest.SessionRecord,
	digest string,
	reparse func() (*ingest.SessionRecord, error),
) (unlock func(), latestRec *ingest.SessionRecord, latestDigest string, action string) {
	latestRec = rec
	latestDigest = digest
	waitedOnce := false

	for attempt := 0; attempt < 3; attempt++ {
		unlockFn, busy := tryLockSessionIngest(vault.Root(), sKey)
		var lastAt time.Time
		needWait := busy
		forceWait := busy
		if !busy {
			if !waitedOnce && cooldown > 0 {
				if ts, ok := vault.LastSessionProcessedAt(sKey); ok && time.Since(ts) < cooldown {
					needWait = true
					lastAt = ts
				}
			}
			if !needWait {
				return unlockFn, latestRec, latestDigest, "proceed"
			}
			unlockFn()
		}
		if cooldown <= 0 {
			return nil, latestRec, latestDigest, "busy"
		}
		proceed, waited, cancelled := debounceHookWorker(ctx, vault.Root(), sKey, cooldown, lastAt, forceWait)
		if cancelled {
			return nil, latestRec, latestDigest, "cancelled"
		}
		if !proceed {
			return nil, latestRec, latestDigest, "debounced"
		}
		if waited {
			waitedOnce = true
			if reparse != nil {
				if fresh, rErr := reparse(); rErr == nil && !extract.ShouldPreSkip(fresh) {
					latestRec = fresh
					latestDigest = hookDigest(proj, latestRec)
				}
			}
			if already, aErr := vault.IsSessionIngested(sKey, latestDigest); aErr == nil && already {
				return nil, latestRec, latestDigest, "already"
			}
		}
	}
	return nil, latestRec, latestDigest, "busy"
}

func runHook(ctx context.Context, args []string) (isWorker bool, err error) {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	fileFlag := fs.String("file", "", "Optional transcript file path")
	cwdFlag := fs.String("cwd", "", "Optional working directory hint")
	asyncFlag := fs.Bool("async", false, "Detach background worker immediately (<20ms) so Stop hooks never block")
	workerFlag := fs.Bool("worker", false, "Internal detached background worker mode")
	debounceFlag := fs.Duration("debounce", -1, "Per-session trailing-edge cooldown in worker mode (defaults to 90s for --worker, 0 otherwise)")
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
	if cwdHint != "" && ingest.IsScratchPath(cwdHint) {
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
		if *debounceFlag >= 0 {
			childArgs = append(childArgs, "--debounce", debounceFlag.String())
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
	if ingest.IsScratchPath(rec.CWD) {
		return *workerFlag, nil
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

	digest := hookDigest(proj, rec)
	sKey := fmt.Sprintf("%s:%s", rec.Source, rec.SessionID)
	if already, err := vault.IsSessionIngested(sKey, digest); err == nil && already {
		return *workerFlag, nil
	}

	cooldown := *debounceFlag
	if cooldown < 0 {
		if *workerFlag {
			cooldown = 90 * time.Second
		} else {
			cooldown = 0
		}
	}

	reparse := func() (*ingest.SessionRecord, error) {
		fresh, rErr := ingest.ParseTranscript(tPath)
		if rErr != nil {
			return nil, rErr
		}
		if fresh.CWD == "" && cwdHint != "" {
			fresh.CWD = cwdHint
		}
		return fresh, nil
	}
	clientLabel := backfill.ClientForTranscriptPath(rec.Source, tPath)
	unlockSession, latestRec, latestDigest, lockAction := acquireHookSessionLock(ctx, vault, proj, sKey, cooldown, rec, digest, reparse)
	if lockAction != "proceed" || unlockSession == nil {
		switch lockAction {
		case "debounced":
			_ = telemetry.Append(vault.Root(), telemetry.Event{
				Kind:       "hook",
				Client:     clientLabel,
				Project:    proj,
				SessionKey: sKey,
				Action:     "debounced",
			})
		case "busy":
			_ = vault.RecordFailedHook(store.FailedHook{
				SessionKey:     sKey,
				Project:        proj,
				TranscriptPath: tPath,
				CWDHint:        cwdHint,
				LastError:      "session lock busy after retries; queued for retry",
			})
			appendHookLog(vault.Root(), fmt.Sprintf("hook_queued session=%s project=%s reason=lock_busy", sKey, proj))
			_ = telemetry.Append(vault.Root(), telemetry.Event{
				Kind:       "hook",
				Client:     clientLabel,
				Project:    proj,
				SessionKey: sKey,
				Action:     "queued",
			})
		}
		return *workerFlag, nil
	}
	defer unlockSession()
	rec = latestRec
	digest = latestDigest
	if ingest.IsScratchPath(rec.CWD) || rec.IsSubagent {
		return *workerFlag, nil
	}
	if already, aErr := vault.IsSessionIngested(sKey, digest); aErr == nil && already {
		_ = vault.ClearFailedHook(sKey)
		return *workerFlag, nil
	}

	lastTurns, _ := vault.LastSessionTurnCount(sKey)
	deltaRec, skipDelta := backfill.PrepareIncrementalSession(rec, lastTurns)
	if skipDelta {
		if markErr := vault.MarkSessionIngestedTurns(sKey, rec.Source, proj, tPath, digest, 0, len(rec.Turns)); markErr == nil {
			_ = vault.ClearFailedHook(sKey)
		}
		_ = telemetry.Append(vault.Root(), telemetry.Event{
			Kind:       "hook",
			Client:     clientLabel,
			Project:    proj,
			SessionKey: sKey,
			Action:     "skipped",
		})
		return *workerFlag, nil
	}

	llmStart := time.Now()
	ext := extract.NewExtractor(extract.ConfigFromEnv())
	st, err := backfill.IngestSingleSessionAt(ctx, vault, ext, proj, tPath, deltaRec, llmStart.UTC())
	durMS := time.Since(llmStart).Milliseconds()
	if err != nil {
		_ = vault.RecordFailedHook(store.FailedHook{
			SessionKey:     sKey,
			Project:        proj,
			TranscriptPath: tPath,
			CWDHint:        cwdHint,
			LastError:      err.Error(),
		})
		appendHookLog(vault.Root(), fmt.Sprintf("hook_error session=%s project=%s err=%v", sKey, proj, err))
		_ = telemetry.Append(vault.Root(), telemetry.Event{
			Kind:       "hook",
			Client:     clientLabel,
			Project:    proj,
			SessionKey: sKey,
			Action:     "error",
			DurationMS: durMS,
			Error:      err.Error(),
		})
		return *workerFlag, err
	}
	totalMut := st.Created + st.Refined + st.Superseded
	action := "skipped"
	if totalMut > 0 {
		action = "saved"
	}
	markErr := vault.MarkSessionIngestedTurns(sKey, rec.Source, proj, tPath, digest, totalMut, len(rec.Turns))
	if markErr == nil {
		_ = vault.ClearFailedHook(sKey)
	} else {
		_ = vault.RecordFailedHook(store.FailedHook{
			SessionKey:     sKey,
			Project:        proj,
			TranscriptPath: tPath,
			CWDHint:        cwdHint,
			LastError:      "mark ingested: " + markErr.Error(),
		})
	}
	appendHookLog(vault.Root(), fmt.Sprintf("hook_ok session=%s project=%s created=%d refined=%d superseded=%d unchanged=%d dropped=%d", sKey, proj, st.Created, st.Refined, st.Superseded, st.Unchanged, st.QuotesDropped))
	_ = telemetry.Append(vault.Root(), telemetry.Event{
		Kind:          "hook",
		Client:        clientLabel,
		Project:       proj,
		SessionKey:    sKey,
		Action:        action,
		Created:       st.Created,
		Refined:       st.Refined,
		Superseded:    st.Superseded,
		QuotesDropped: st.QuotesDropped,
		DurationMS:    durMS,
	})
	return *workerFlag, markErr
}

type scanReport struct {
	Source         string         `json:"source"`
	ScannedFiles   int            `json:"scanned_files"`
	SkippedOld     int            `json:"skipped_old"`
	SkippedActive  int            `json:"skipped_active"`
	SkippedSub     int            `json:"skipped_subagent"`
	SkippedSandbox int            `json:"skipped_sandbox"`
	SkippedEmpty   int            `json:"skipped_empty"`
	SkippedAlready int            `json:"skipped_already_ingested"`
	SkippedBusy    int            `json:"skipped_busy"`
	Matched        int            `json:"matched"`
	Processed      int            `json:"processed"`
	Created        int            `json:"created"`
	Refined        int            `json:"refined"`
	Superseded     int            `json:"superseded"`
	QuotesDropped  int            `json:"quotes_dropped"`
	Errors         int            `json:"errors"`
	DryRun         bool           `json:"dry_run,omitempty"`
	ByClient       map[string]int `json:"by_client,omitempty"`
	ByProject      map[string]int `json:"by_project,omitempty"`
}

func runScan(ctx context.Context, args []string) error {
	return runScanTo(ctx, args, os.Stdout)
}

func runScanTo(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	source := fs.String("source", "codex", "Transcript source to scan: codex|claude|antigravity|all")
	since := fs.Duration("since", 24*time.Hour, "Only inspect transcript files modified within this window (0 = no upper age limit)")
	minAge := fs.Duration("min-age", 45*time.Second, "Skip files modified more recently than this quiet window so active turns finish writing")
	projectFilter := fs.String("project", "", "Optional project slug filter")
	limit := fs.Int("limit", 0, "Maximum sessions to distill per run (0 = unlimited)")
	dryRun := fs.Bool("dry-run", false, "Discover and classify without calling LLM or mutating vault")
	var files multiStringFlag
	fs.Var(&files, "file", "Explicit transcript JSONL path (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	src := strings.ToLower(strings.TrimSpace(*source))
	switch src {
	case "", "codex", "claude", "antigravity", "all":
		if src == "" {
			src = "codex"
		}
	default:
		return fmt.Errorf("unsupported --source %q (supported: codex, claude, antigravity, all)", src)
	}

	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return err
	}
	defer vault.Close()

	var paths []string
	if len(files) > 0 {
		for _, f := range files {
			if tf := ingest.TranslateHostPath(f); tf != "" {
				paths = append(paths, tf)
			}
		}
	} else {
		paths = backfill.DiscoverPathsBySource(src)
	}

	filterSlug := ""
	if strings.TrimSpace(*projectFilter) != "" {
		filterSlug = store.SanitizeProjectSlug(*projectFilter)
	}

	type scanCandidate struct {
		path   string
		proj   string
		client string
		sKey   string
		digest string
		rec    *ingest.SessionRecord
	}

	rep := scanReport{
		Source:       src,
		ScannedFiles: len(paths),
		DryRun:       *dryRun,
		ByClient:     make(map[string]int),
		ByProject:    make(map[string]int),
	}
	now := time.Now().UTC()
	var cands []scanCandidate
	seenDigest := make(map[string]bool)

	for _, p := range paths {
		st, statErr := os.Stat(p)
		if statErr != nil || !st.Mode().IsRegular() {
			continue
		}
		age := now.Sub(st.ModTime().UTC())
		if *since > 0 && age > *since {
			rep.SkippedOld++
			continue
		}
		if *minAge > 0 && age < *minAge {
			rep.SkippedActive++
			continue
		}

		rec, parseErr := ingest.ParseTranscript(p)
		if parseErr != nil {
			rep.Errors++
			continue
		}
		if rec.IsSubagent {
			rep.SkippedSub++
			continue
		}
		if extract.ShouldPreSkip(rec) {
			rep.SkippedEmpty++
			continue
		}
		if ingest.IsScratchPath(rec.CWD) {
			rep.SkippedSandbox++
			continue
		}
		proj := "personal"
		if strings.TrimSpace(rec.CWD) != "" {
			slug, _, skip := ingest.ResolveProject(rec.CWD)
			if skip {
				rep.SkippedSandbox++
				continue
			}
			proj = store.SanitizeProjectSlug(slug)
		}
		if filterSlug != "" && proj != filterSlug {
			continue
		}
		if rec.StartedAt.IsZero() {
			rec.StartedAt = st.ModTime().UTC()
		}

		sKey := fmt.Sprintf("%s:%s", rec.Source, rec.SessionID)
		digest := hookDigest(proj, rec)
		if seenDigest[digest] {
			rep.SkippedAlready++
			continue
		}
		seenDigest[digest] = true

		if already, aErr := vault.IsSessionIngested(sKey, digest); aErr == nil && already {
			rep.SkippedAlready++
			continue
		}

		client := backfill.ClientForTranscriptPath(rec.Source, p)
		cands = append(cands, scanCandidate{
			path:   p,
			proj:   proj,
			client: client,
			sKey:   sKey,
			digest: digest,
			rec:    rec,
		})
	}

	sort.SliceStable(cands, func(i, j int) bool {
		if !cands[i].rec.StartedAt.Equal(cands[j].rec.StartedAt) {
			return cands[i].rec.StartedAt.Before(cands[j].rec.StartedAt)
		}
		return cands[i].sKey < cands[j].sKey
	})

	rep.Matched = len(cands)
	if *dryRun {
		for _, c := range cands {
			rep.ByClient[c.client]++
			rep.ByProject[c.proj]++
		}
		b, _ := json.MarshalIndent(rep, "", "  ")
		_, err = fmt.Fprintln(out, string(b))
		return err
	}

	ext := extract.NewExtractor(extract.ConfigFromEnv())
	for _, c := range cands {
		if *limit > 0 && rep.Processed >= *limit {
			break
		}
		if ctx.Err() != nil {
			break
		}
		unlock, busy := tryLockSessionIngest(vault.Root(), c.sKey)
		if busy || unlock == nil {
			rep.SkippedBusy++
			continue
		}
		if already, aErr := vault.IsSessionIngested(c.sKey, c.digest); aErr == nil && already {
			unlock()
			rep.SkippedAlready++
			continue
		}
		lastTurns, _ := vault.LastSessionTurnCount(c.sKey)
		deltaRec, skipDelta := backfill.PrepareIncrementalSession(c.rec, lastTurns)
		if skipDelta {
			if markErr := vault.MarkSessionIngestedTurns(c.sKey, c.rec.Source, c.proj, c.path, c.digest, 0, len(c.rec.Turns)); markErr == nil {
				_ = vault.ClearFailedHook(c.sKey)
			}
			unlock()
			_ = telemetry.Append(vault.Root(), telemetry.Event{
				Kind:       "hook",
				Client:     c.client,
				Project:    c.proj,
				SessionKey: c.sKey,
				Action:     "skipped",
			})
			rep.SkippedEmpty++
			continue
		}

		llmStart := time.Now()
		st, ingestErr := backfill.IngestSingleSessionAt(ctx, vault, ext, c.proj, c.path, deltaRec, llmStart.UTC())
		durMS := time.Since(llmStart).Milliseconds()
		if ingestErr != nil {
			unlock()
			_ = vault.RecordFailedHook(store.FailedHook{
				SessionKey:     c.sKey,
				Project:        c.proj,
				TranscriptPath: c.path,
				CWDHint:        c.rec.CWD,
				LastError:      ingestErr.Error(),
			})
			appendHookLog(vault.Root(), fmt.Sprintf("scan_error client=%s session=%s project=%s err=%v", c.client, c.sKey, c.proj, ingestErr))
			_ = telemetry.Append(vault.Root(), telemetry.Event{
				Kind:       "hook",
				Client:     c.client,
				Project:    c.proj,
				SessionKey: c.sKey,
				Action:     "error",
				DurationMS: durMS,
				Error:      ingestErr.Error(),
			})
			rep.Errors++
			continue
		}

		totalMut := st.Created + st.Refined + st.Superseded
		if markErr := vault.MarkSessionIngestedTurns(c.sKey, c.rec.Source, c.proj, c.path, c.digest, totalMut, len(c.rec.Turns)); markErr != nil {
			unlock()
			_ = vault.RecordFailedHook(store.FailedHook{
				SessionKey:     c.sKey,
				Project:        c.proj,
				TranscriptPath: c.path,
				CWDHint:        c.rec.CWD,
				LastError:      "mark ingested: " + markErr.Error(),
			})
			rep.Errors++
			continue
		}
		unlock()

		_ = vault.ClearFailedHook(c.sKey)
		action := "skipped"
		if totalMut > 0 {
			action = "saved"
		}
		appendHookLog(vault.Root(), fmt.Sprintf("scan_ok client=%s session=%s project=%s created=%d refined=%d superseded=%d dropped=%d", c.client, c.sKey, c.proj, st.Created, st.Refined, st.Superseded, st.QuotesDropped))
		_ = telemetry.Append(vault.Root(), telemetry.Event{
			Kind:          "hook",
			Client:        c.client,
			Project:       c.proj,
			SessionKey:    c.sKey,
			Action:        action,
			Created:       st.Created,
			Refined:       st.Refined,
			Superseded:    st.Superseded,
			QuotesDropped: st.QuotesDropped,
			DurationMS:    durMS,
		})
		rep.Processed++
		rep.Created += st.Created
		rep.Refined += st.Refined
		rep.Superseded += st.Superseded
		rep.QuotesDropped += st.QuotesDropped
		rep.ByClient[c.client]++
		rep.ByProject[c.proj]++
	}

	b, _ := json.MarshalIndent(rep, "", "  ")
	_, err = fmt.Fprintln(out, string(b))
	return err
}

type retryReport struct {
	Queued          int                `json:"queued"`
	Succeeded       int                `json:"succeeded"`
	Failed          int                `json:"failed"`
	AlreadyIngested int                `json:"already_ingested"`
	Pruned          int                `json:"pruned"`
	SkippedBusy     int                `json:"skipped_busy"`
	Created         int                `json:"created"`
	Refined         int                `json:"refined"`
	Superseded      int                `json:"superseded"`
	DryRun          bool               `json:"dry_run,omitempty"`
	Items           []store.FailedHook `json:"items,omitempty"`
}

func runRetry(ctx context.Context, args []string) error {
	return runRetryTo(ctx, args, os.Stdout)
}

func runRetryTo(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("retry", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	project := fs.String("project", "", "Only retry failed hooks for this project slug")
	limit := fs.Int("limit", 20, "Maximum number of queued sessions to replay")
	dryRun := fs.Bool("dry-run", false, "List queued failed hooks without calling LLM")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *limit <= 0 {
		*limit = 20
	}

	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return err
	}
	defer vault.Close()

	items, err := vault.ListFailedHooks(*project, *limit)
	if err != nil {
		return err
	}
	rep := retryReport{
		Queued: len(items),
		DryRun: *dryRun,
	}
	if *dryRun {
		rep.Items = items
		b, _ := json.MarshalIndent(rep, "", "  ")
		_, err = fmt.Fprintln(out, string(b))
		return err
	}

	ext := extract.NewExtractor(extract.ConfigFromEnv())
	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		tPath := ingest.TranslateHostPath(item.TranscriptPath)
		if tPath == "" {
			_ = vault.ClearFailedHook(item.SessionKey)
			rep.Pruned++
			continue
		}
		if _, statErr := os.Stat(tPath); errors.Is(statErr, os.ErrNotExist) {
			_ = vault.ClearFailedHook(item.SessionKey)
			rep.Pruned++
			continue
		}
		rec, parseErr := ingest.ParseTranscript(tPath)
		if parseErr != nil {
			_ = vault.RecordFailedHook(store.FailedHook{
				SessionKey:     item.SessionKey,
				Project:        item.Project,
				TranscriptPath: tPath,
				CWDHint:        item.CWDHint,
				LastError:      "parse transcript: " + parseErr.Error(),
			})
			rep.Failed++
			continue
		}
		if rec.CWD == "" && item.CWDHint != "" {
			rec.CWD = item.CWDHint
		}
		if extract.ShouldPreSkip(rec) || rec.IsSubagent || ingest.IsScratchPath(rec.CWD) {
			_ = vault.ClearFailedHook(item.SessionKey)
			rep.Pruned++
			continue
		}
		proj := item.Project
		if rec.CWD != "" {
			slug, _, skip := ingest.ResolveProject(rec.CWD)
			if skip {
				_ = vault.ClearFailedHook(item.SessionKey)
				rep.Pruned++
				continue
			}
			if slug != "" {
				proj = store.SanitizeProjectSlug(slug)
			}
		}
		if proj == "" {
			proj = "personal"
		}
		sKey := fmt.Sprintf("%s:%s", rec.Source, rec.SessionID)
		digest := hookDigest(proj, rec)

		unlock, busy := tryLockSessionIngest(vault.Root(), sKey)
		if busy || unlock == nil {
			rep.SkippedBusy++
			continue
		}

		already, aErr := vault.IsSessionIngested(sKey, digest)
		if aErr == nil && already {
			unlock()
			_ = vault.ClearFailedHook(item.SessionKey)
			if sKey != item.SessionKey {
				_ = vault.ClearFailedHook(sKey)
			}
			rep.AlreadyIngested++
			continue
		}

		clientLabel := backfill.ClientForTranscriptPath(rec.Source, tPath)
		lastTurns, _ := vault.LastSessionTurnCount(sKey)
		deltaRec, skipDelta := backfill.PrepareIncrementalSession(rec, lastTurns)
		if skipDelta {
			if markErr := vault.MarkSessionIngestedTurns(sKey, rec.Source, proj, tPath, digest, 0, len(rec.Turns)); markErr == nil {
				_ = vault.ClearFailedHook(item.SessionKey)
				if sKey != item.SessionKey {
					_ = vault.ClearFailedHook(sKey)
				}
			}
			unlock()
			rep.AlreadyIngested++
			continue
		}
		llmStart := time.Now()
		st, ingestErr := backfill.IngestSingleSessionAt(ctx, vault, ext, proj, tPath, deltaRec, llmStart.UTC())
		durMS := time.Since(llmStart).Milliseconds()
		if ingestErr != nil {
			unlock()
			_ = vault.RecordFailedHook(store.FailedHook{
				SessionKey:     item.SessionKey,
				Project:        proj,
				TranscriptPath: tPath,
				CWDHint:        item.CWDHint,
				LastError:      ingestErr.Error(),
			})
			appendHookLog(vault.Root(), fmt.Sprintf("retry_error session=%s project=%s err=%v", sKey, proj, ingestErr))
			_ = telemetry.Append(vault.Root(), telemetry.Event{
				Kind:       "hook",
				Client:     clientLabel,
				Project:    proj,
				SessionKey: sKey,
				Action:     "error",
				DurationMS: durMS,
				Error:      ingestErr.Error(),
			})
			rep.Failed++
			continue
		}

		totalMut := st.Created + st.Refined + st.Superseded
		if markErr := vault.MarkSessionIngestedTurns(sKey, rec.Source, proj, tPath, digest, totalMut, len(rec.Turns)); markErr != nil {
			unlock()
			_ = vault.RecordFailedHook(store.FailedHook{
				SessionKey:     item.SessionKey,
				Project:        proj,
				TranscriptPath: tPath,
				CWDHint:        item.CWDHint,
				LastError:      markErr.Error(),
			})
			rep.Failed++
			continue
		}
		unlock()

		_ = vault.ClearFailedHook(item.SessionKey)
		if sKey != item.SessionKey {
			_ = vault.ClearFailedHook(sKey)
		}
		action := "skipped"
		if totalMut > 0 {
			action = "saved"
		}
		appendHookLog(vault.Root(), fmt.Sprintf("retry_ok session=%s project=%s created=%d refined=%d superseded=%d dropped=%d", sKey, proj, st.Created, st.Refined, st.Superseded, st.QuotesDropped))
		_ = telemetry.Append(vault.Root(), telemetry.Event{
			Kind:          "hook",
			Client:        clientLabel,
			Project:       proj,
			SessionKey:    sKey,
			Action:        action,
			Created:       st.Created,
			Refined:       st.Refined,
			Superseded:    st.Superseded,
			QuotesDropped: st.QuotesDropped,
			DurationMS:    durMS,
		})
		rep.Succeeded++
		rep.Created += st.Created
		rep.Refined += st.Refined
		rep.Superseded += st.Superseded
	}

	b, _ := json.MarshalIndent(rep, "", "  ")
	_, err = fmt.Fprintln(out, string(b))
	return err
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

func parseRecallHookPayload(raw []byte) (prompt string, cwd string) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return "", ""
	}
	var payload map[string]any
	if json.Unmarshal(raw, &payload) != nil {
		return "", ""
	}
	for _, k := range []string{"prompt", "user_prompt", "userPrompt", "message", "input"} {
		if v, ok := payload[k].(string); ok && strings.TrimSpace(v) != "" {
			prompt = v
			break
		}
	}
	for _, k := range []string{"cwd", "workingDirectory", "workspaceRoot"} {
		if v, ok := payload[k].(string); ok && strings.TrimSpace(v) != "" {
			cwd = ingest.TranslateHostPath(v)
			break
		}
	}
	return prompt, cwd
}

func runRecall(args []string) error {
	return runRecallTo(args, os.Stdin, os.Stdout)
}

func runRecallTo(args []string, in io.Reader, out io.Writer) error {
	start := time.Now()
	fs := flag.NewFlagSet("recall", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	cwdFlag := fs.String("cwd", "", "Working directory scope")
	clientFlag := fs.String("client", "", "Optional client label for telemetry (e.g. claude, codex)")
	hookMode := fs.Bool("hook", false, "UserPromptSubmit hook mode: read prompt JSON from stdin and emit hookSpecificOutput JSON")
	limit := fs.Int("limit", 3, "Max recommended cards (1-5)")
	maxRunes := fs.Int("max-runes", 520, "Max runes of formatted recommendation context")
	jsonOut := fs.Bool("json", false, "Output structured RecallResponse JSON (CLI mode)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	prompt := strings.TrimSpace(strings.Join(fs.Args(), " "))
	cwd := strings.TrimSpace(*cwdFlag)
	if *hookMode {
		raw, _ := io.ReadAll(io.LimitReader(in, 512<<10))
		hp, hcwd := parseRecallHookPayload(raw)
		if prompt == "" {
			prompt = strings.TrimSpace(hp)
		}
		if cwd == "" {
			cwd = hcwd
		}
		if prompt == "" {
			_, _ = fmt.Fprintln(out, "{}")
			return nil
		}
	}

	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		if *hookMode {
			_, _ = fmt.Fprintln(out, "{}")
			return nil
		}
		return err
	}
	defer vault.Close()

	_, scope := resolveWorkingScope(cwd)
	res, err := vault.RecommendForPrompt(scope, prompt, *limit)
	if err != nil {
		if *hookMode {
			_, _ = fmt.Fprintln(out, "{}")
			return nil
		}
		return err
	}

	ctxText := store.FormatRecallContext(res, *maxRunes)
	_ = telemetry.Append(vault.Root(), telemetry.Event{
		Kind:       "recall",
		Client:     strings.TrimSpace(*clientFlag),
		Project:    scope[0],
		Query:      prompt,
		Hits:       len(res.Hits),
		Hit:        len(res.Hits) > 0,
		IndexBytes: len(ctxText),
		DurationMS: time.Since(start).Milliseconds(),
	})

	if *hookMode {
		if ctxText == "" {
			_, _ = fmt.Fprintln(out, "{}")
			return nil
		}
		b, _ := json.Marshal(map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     "UserPromptSubmit",
				"additionalContext": ctxText,
			},
		})
		_, err = fmt.Fprintln(out, string(b))
		return err
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(res, "", "  ")
		_, err = fmt.Fprintln(out, string(b))
		return err
	}
	if ctxText != "" {
		_, err = fmt.Fprintln(out, ctxText)
	}
	return err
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

type ruleDriftItem struct {
	Project     string `json:"project"`
	CardID      string `json:"card_id"`
	Title       string `json:"title"`
	CardUpdated string `json:"card_updated"`
	AgentsMtime string `json:"agents_md_mtime"`
}

type fullReport struct {
	VaultRoot     string             `json:"vault_root"`
	EventsLogPath string             `json:"events_log_path"`
	Telemetry     telemetry.Summary  `json:"telemetry"`
	Health        *store.HealthReport `json:"health"`
	AgentsDrift   []ruleDriftItem    `json:"agents_md_drift,omitempty"`
}

func detectAgentsMDDrift(cwdFlag string, rules []store.Card) []ruleDriftItem {
	cwd := ingest.TranslateHostPath(cwdFlag)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	slug, canonRoot, skip := ingest.ResolveProject(cwd)
	if skip || slug == "" || slug == "personal" || canonRoot == "" {
		return nil
	}
	return detectAgentsMDDriftAt(store.SanitizeProjectSlug(slug), canonRoot, rules)
}

func detectAgentsMDDriftAt(proj, canonRoot string, rules []store.Card) []ruleDriftItem {
	st, err := os.Stat(filepath.Join(canonRoot, "AGENTS.md"))
	if err != nil || st.IsDir() {
		return nil
	}
	agentsMod := st.ModTime().UTC()
	var drift []ruleDriftItem
	for _, r := range rules {
		if r.Project != proj {
			continue
		}
		if cardTS, pErr := time.Parse(time.RFC3339, strings.TrimSpace(r.UpdatedAt)); pErr == nil && cardTS.Before(agentsMod) {
			drift = append(drift, ruleDriftItem{
				Project:     proj,
				CardID:      r.ID,
				Title:       r.Title,
				CardUpdated: cardTS.UTC().Format("2006-01-02 15:04Z"),
				AgentsMtime: agentsMod.UTC().Format("2006-01-02 15:04Z"),
			})
		}
	}
	return drift
}

func runReport(args []string) error {
	return runReportTo(args, os.Stdout)
}

func runReportTo(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	cwdFlag := fs.String("cwd", "", "Optional project working directory for AGENTS.md freshness check")
	days := fs.Int("days", 7, "Telemetry aggregation window in days")
	staleDays := fs.Int("stale-days", 14, "Flag discussed cards older than this many days")
	jsonOut := fs.Bool("json", false, "Output structured JSON instead of human-readable summary")
	htmlOut := fs.Bool("html", false, "Output self-contained offline HTML dashboard")
	outFile := fs.String("out", "", "Optional output file path (used with --html or --json)")
	fixLinks := fs.Bool("fix-links", false, "Repair self-referential supersedes links (supersedes == id) before reporting")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *days <= 0 {
		*days = 7
	}
	if *staleDays <= 0 {
		*staleDays = 14
	}

	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return err
	}
	defer vault.Close()

	now := time.Now().UTC()
	var fixedLinks []string
	if *fixLinks {
		fixedLinks, err = vault.FixSelfSupersededLinks("", now)
		if err != nil {
			return err
		}
	}
	since := now.Add(-time.Duration(*days) * 24 * time.Hour)
	evs, err := telemetry.ReadWindow(vault.Root(), since)
	if err != nil {
		return err
	}
	sum := telemetry.Summarize(evs, *days)
	hr, err := vault.HealthCheck(*staleDays, now)
	if err != nil {
		return err
	}
	drift := detectAgentsMDDrift(*cwdFlag, hr.ActiveRules)

	rep := fullReport{
		VaultRoot:     vault.Root(),
		EventsLogPath: telemetry.LogPath(vault.Root()),
		Telemetry:     sum,
		Health:        hr,
		AgentsDrift:   drift,
	}
	if *htmlOut {
		cards, snapErr := vault.ListCardsSnapshot("")
		if snapErr != nil {
			return snapErr
		}
		targetOut := out
		if p := strings.TrimSpace(*outFile); p != "" {
			f, fErr := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if fErr != nil {
				return fErr
			}
			defer f.Close()
			targetOut = f
		}
		return dashboard.RenderHTML(targetOut, dashboard.Input{
			GeneratedAt: now,
			VaultRoot:   vault.Root(),
			Days:        *days,
			StaleDays:   *staleDays,
			Cards:       cards,
			Telemetry:   sum,
			Health:      hr,
		})
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(rep, "", "  ")
		if p := strings.TrimSpace(*outFile); p != "" {
			return os.WriteFile(p, append(b, '\n'), 0o600)
		}
		_, err = fmt.Fprintln(out, string(b))
		return err
	}

	totalActive, totalSup := 0, 0
	for _, p := range hr.Projects {
		totalActive += p.Active
		totalSup += p.Superseded
	}
	fmt.Fprintf(out, "=== QMemory 使用与健康体检报告（近 %d 天）===\n\n", *days)
	fmt.Fprintf(out, "[知识库总览]\n")
	fmt.Fprintf(out, "  Vault 路径：%s\n", rep.VaultRoot)
	fmt.Fprintf(out, "  事件日志：%s\n", rep.EventsLogPath)
	fmt.Fprintf(out, "  已处理会话：%d | 活跃卡片：%d | 历史归档：%d | 本次同步修复：%d\n\n",
		hr.TotalSessions, totalActive, totalSup, hr.SyncedDrift)

	fmt.Fprintf(out, "[MCP 使用与命中率]\n")
	fmt.Fprintf(out, "  握手注入：%d 次（带路标 %d / %.1f%%）| 检索：%d 次（命中 %d / 命中率 %.1f%%）| 读取：%d 次（成功 %d / %.1f%%）| 写入：%d 次 | 平均耗时：%.1f ms\n",
		sum.MCP.Handshakes, sum.MCP.HandshakeHits, sum.MCP.HandshakeRate*100,
		sum.MCP.Searches, sum.MCP.Hits, sum.MCP.HitRate*100,
		sum.MCP.Reads, sum.MCP.ReadHits, sum.MCP.ReadRate*100,
		sum.MCP.Writes, sum.MCP.AvgMS)
	if len(sum.TopReadCards) > 0 {
		var parts []string
		for _, c := range sum.TopReadCards {
			parts = append(parts, fmt.Sprintf("%s(%d)", c.Value, c.Count))
		}
		fmt.Fprintf(out, "  高频被读卡片：%s\n", strings.Join(parts, ", "))
	}
	if len(sum.TopZeroHitQueries) > 0 {
		var parts []string
		for _, q := range sum.TopZeroHitQueries {
			parts = append(parts, fmt.Sprintf("%q(%d)", q.Value, q.Count))
		}
		fmt.Fprintf(out, "  高频 0 命中查询：%s\n", strings.Join(parts, ", "))
	}
	fmt.Fprintln(out)

	fmt.Fprintf(out, "[后台自动沉淀（Stop Hook）]\n")
	fmt.Fprintf(out, "  新建：%d | 原地更新：%d | 替代旧卡：%d | 防抖合并：%d | 跳过：%d | 报错：%d | 丢弃幻觉引文：%d | 均耗：%.0f ms\n",
		sum.Hook.Created, sum.Hook.Refined, sum.Hook.Superseded, sum.Hook.Debounced, sum.Hook.Skipped, sum.Hook.Errors, sum.Hook.QuotesDropped, sum.Hook.AvgMS)
	if sum.Recall.Prompts > 0 {
		fmt.Fprintf(out, "\n[主动任务召回（UserPromptSubmit / recall）]\n")
		fmt.Fprintf(out, "  触发：%d 次 | 命中：%d 次（命中率 %.1f%%）| 累计注入：%d 字节 | 平均耗时：%.1f ms\n",
			sum.Recall.Prompts, sum.Recall.Hits, sum.Recall.HitRate*100, sum.Recall.InjectedBytes, sum.Recall.AvgMS)
	}
	fmt.Fprintln(out)

	if len(sum.ByClient) > 0 {
		fmt.Fprintf(out, "[分客户端活跃度]\n")
		cNames := make([]string, 0, len(sum.ByClient))
		for k := range sum.ByClient {
			cNames = append(cNames, k)
		}
		sort.Strings(cNames)
		for _, name := range cNames {
			cs := sum.ByClient[name]
			fmt.Fprintf(out, "  - %s: MCP(握手=%d 检=%d[%.0f%%] 读=%d 写=%d) | Hook(新=%d 更=%d 替=%d 防抖=%d 错=%d)\n",
				name, cs.MCP.Handshakes, cs.MCP.Searches, cs.MCP.HitRate*100, cs.MCP.Reads, cs.MCP.Writes,
				cs.Hook.Created, cs.Hook.Refined, cs.Hook.Superseded, cs.Hook.Debounced, cs.Hook.Errors)
		}
		fmt.Fprintln(out)
	}

	if len(sum.ByProject) > 0 {
		fmt.Fprintf(out, "[分项目活跃度]\n")
		names := make([]string, 0, len(sum.ByProject))
		for k := range sum.ByProject {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			ps := sum.ByProject[name]
			fmt.Fprintf(out, "  - %s: MCP(握手=%d 检=%d[%.0f%%] 读=%d 写=%d) | Hook(新=%d 更=%d 替=%d 防抖=%d 错=%d)\n",
				name, ps.MCP.Handshakes, ps.MCP.Searches, ps.MCP.HitRate*100, ps.MCP.Reads, ps.MCP.Writes,
				ps.Hook.Created, ps.Hook.Refined, ps.Hook.Superseded, ps.Hook.Debounced, ps.Hook.Errors)
		}
		fmt.Fprintln(out)
	}

	fmt.Fprintf(out, "[健康体检与告警]\n")
	if *fixLinks {
		if len(fixedLinks) == 0 {
			fmt.Fprintf(out, "  - 本次断链自愈：无需修复\n")
		} else {
			fmt.Fprintf(out, "  - 本次断链自愈（%d 张）：%s\n", len(fixedLinks), strings.Join(fixedLinks, ", "))
		}
	}
	if hr.FailedHooks == 0 {
		fmt.Fprintf(out, "  - 待重放失败会话：无\n")
	} else {
		fmt.Fprintf(out, "  - 待重放失败会话：%d 条（运行 qmemory retry 补跑）\n", hr.FailedHooks)
	}
	if len(sum.RecentErrors) == 0 {
		fmt.Fprintf(out, "  - 近期报错：无\n")
	} else {
		fmt.Fprintf(out, "  - 近期报错（%d 条）：\n", len(sum.RecentErrors))
		for _, e := range sum.RecentErrors {
			fmt.Fprintf(out, "      * %s [%s/%s] %s\n", e.TS.Format("01-02 15:04"), e.Kind, e.Project, e.Error)
		}
	}
	if len(hr.DuplicateIDs) == 0 {
		fmt.Fprintf(out, "  - 重复卡片 ID：无\n")
	} else {
		fmt.Fprintf(out, "  - 重复卡片 ID（需清理冗余文件，%d 组）：\n", len(hr.DuplicateIDs))
		for _, d := range hr.DuplicateIDs {
			fmt.Fprintf(out, "      * %s\n", d)
		}
	}
	if len(hr.DuplicateTitles) == 0 {
		fmt.Fprintf(out, "  - 重复标题卡：无\n")
	} else {
		fmt.Fprintf(out, "  - 重复标题卡：%s\n", strings.Join(hr.DuplicateTitles, "; "))
	}
	if len(hr.StaleDiscussed) == 0 {
		fmt.Fprintf(out, "  - 超 %d 天未确认草稿（discussed）：无\n", *staleDays)
	} else {
		fmt.Fprintf(out, "  - 超 %d 天未确认草稿（%d 张）：\n", *staleDays, len(hr.StaleDiscussed))
		limit := len(hr.StaleDiscussed)
		if limit > 10 {
			limit = 10
		}
		for _, c := range hr.StaleDiscussed[:limit] {
			fmt.Fprintf(out, "      * [%s] (%s) %s (更新于 %s)\n", c.ID, c.Project, c.Title, c.UpdatedAt[:min(10, len(c.UpdatedAt))])
		}
	}
	if len(drift) > 0 {
		fmt.Fprintf(out, "  - 规则卡早于当前目录 AGENTS.md（建议核对是否过期，%d 张）：\n", len(drift))
		for _, d := range drift {
			fmt.Fprintf(out, "      * [%s] %s (卡=%s < AGENTS.md=%s)\n", d.CardID, d.Title, d.CardUpdated, d.AgentsMtime)
		}
	}
	return nil
}

func runGC(args []string) error {
	return runGCTo(args, os.Stdout)
}

func runGCTo(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	project := fs.String("project", "", "Filter GC plan by project slug")
	staleDays := fs.Int("stale-days", 14, "Flag discussed cards older than this many days")
	promoteID := fs.String("promote", "", "Explicitly promote card ID out of discussed draft")
	maturity := fs.String("maturity", "confirmed", "Target maturity for --promote (confirmed|implemented|verified)")
	quarantineID := fs.String("quarantine", "", "Explicitly move card ID to reversible quarantine/ directory")
	jsonOut := fs.Bool("json", false, "Output structured JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*promoteID) != "" && strings.TrimSpace(*quarantineID) != "" {
		return errors.New("--promote and --quarantine cannot be combined")
	}

	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return err
	}
	defer vault.Close()
	now := time.Now().UTC()

	if id := strings.TrimSpace(*promoteID); id != "" {
		card, pErr := vault.PromoteCard(id, store.CardMaturity(strings.TrimSpace(*maturity)), now)
		if pErr != nil {
			return pErr
		}
		if *jsonOut {
			b, _ := json.MarshalIndent(card, "", "  ")
			_, err = fmt.Fprintln(out, string(b))
			return err
		}
		_, err = fmt.Fprintf(out, "Promoted [%s] (%s) -> maturity=%s\n", card.ID, card.Project, card.Maturity)
		return err
	}

	if id := strings.TrimSpace(*quarantineID); id != "" {
		qPath, qErr := vault.QuarantineCard(id, now)
		if qErr != nil {
			return qErr
		}
		if *jsonOut {
			b, _ := json.MarshalIndent(map[string]string{"id": id, "quarantined_path": qPath}, "", "  ")
			_, err = fmt.Fprintln(out, string(b))
			return err
		}
		_, err = fmt.Fprintf(out, "Quarantined [%s] -> %s\n", id, qPath)
		return err
	}

	plan, err := vault.PlanGC(strings.TrimSpace(*project), *staleDays, now)
	if err != nil {
		return err
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(plan, "", "  ")
		_, err = fmt.Fprintln(out, string(b))
		return err
	}
	fmt.Fprintf(out, "=== QMemory 卡片治理计划（默认只读预览，超期阈值 %d 天）===\n\n", plan.StaleDays)
	fmt.Fprintf(out, "[超期未确认草稿] (%d 张)\n", len(plan.StaleDiscussed))
	if len(plan.StaleDiscussed) == 0 {
		fmt.Fprintln(out, "  无")
	} else {
		for _, c := range plan.StaleDiscussed {
			fmt.Fprintf(out, "  - [%s] (%s) %s (更新于 %s)\n    确认晋升: qmemory gc --promote %s --maturity confirmed\n    可逆隔离: qmemory gc --quarantine %s\n",
				c.ID, c.Project, c.Title, c.UpdatedAt[:min(10, len(c.UpdatedAt))], c.ID, c.ID)
		}
	}
	if len(plan.ProgressNoise) > 0 {
		fmt.Fprintf(out, "\n[疑似进度流水账卡] (%d 张，可按需可逆隔离以保持 L1 信噪比)\n", len(plan.ProgressNoise))
		for _, c := range plan.ProgressNoise {
			fmt.Fprintf(out, "  - [%s] (%s) %s (更新于 %s)\n    可逆隔离: qmemory gc --quarantine %s\n",
				c.ID, c.Project, c.Title, c.UpdatedAt[:min(10, len(c.UpdatedAt))], c.ID)
		}
	}
	if len(plan.UnparsedDates) > 0 {
		fmt.Fprintf(out, "\n[日期无法解析的草稿] (%d 张，请人工核对)\n", len(plan.UnparsedDates))
		for _, c := range plan.UnparsedDates {
			fmt.Fprintf(out, "  - [%s] (%s) %s (updated_at=%q)\n", c.ID, c.Project, c.Title, c.UpdatedAt)
		}
	}
	if len(plan.BrokenLinks) > 0 {
		fmt.Fprintf(out, "\n[历史替代断链提示] (%d 张)\n", len(plan.BrokenLinks))
		for _, c := range plan.BrokenLinks {
			fmt.Fprintf(out, "  - [%s] (%s) %s (supersedes=%s)\n", c.ID, c.Project, c.Title, c.Supersedes)
		}
	}
	return nil
}

func runMove(args []string) error {
	return runMoveTo(args, os.Stdout)
}

func runMoveTo(args []string, out io.Writer) error {
	// Allow `<card-id> --to <project>` as well as `--to <project> <card-id>`.
	var flagsOnly, positionals []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			flagsOnly = append(flagsOnly, a)
			if !strings.Contains(a, "=") && a != "--json" && a != "-json" && i+1 < len(args) {
				flagsOnly = append(flagsOnly, args[i+1])
				i++
			}
		} else {
			positionals = append(positionals, a)
		}
	}
	fs := flag.NewFlagSet("move", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	toProject := fs.String("to", "", "Target project slug")
	jsonOut := fs.Bool("json", false, "Output structured JSON")
	if err := fs.Parse(flagsOnly); err != nil {
		return err
	}
	positionals = append(positionals, fs.Args()...)
	if len(positionals) != 1 || strings.TrimSpace(*toProject) == "" {
		return errors.New("usage: qmemory move <card-id> --to <project> [--json] [--vault <dir>]")
	}

	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return err
	}
	defer vault.Close()

	card, err := vault.MoveCard(strings.TrimSpace(positionals[0]), strings.TrimSpace(*toProject), time.Now().UTC())
	if err != nil {
		return err
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(card, "", "  ")
		_, err = fmt.Fprintln(out, string(b))
		return err
	}
	_, err = fmt.Fprintf(out, "Moved [%s] -> project=%s (%s)\n", card.ID, card.Project, card.FilePath)
	return err
}

func runUI(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	vaultDir := fs.String("vault", "", "Vault directory")
	addr := fs.String("addr", "127.0.0.1:8787", "Loopback listen address (e.g. 127.0.0.1:8787 or 127.0.0.1:0)")
	days := fs.Int("days", 7, "Telemetry aggregation window in days")
	staleDays := fs.Int("stale-days", 14, "Flag discussed cards older than this many days")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := ui.ValidateListenAddr(*addr); err != nil {
		return err
	}
	vault, err := openDefaultVault(*vaultDir)
	if err != nil {
		return err
	}
	defer vault.Close()

	srv, err := ui.NewServer(ui.Options{
		Vault:     vault,
		Days:      *days,
		StaleDays: *staleDays,
		RenderPage: func(w io.Writer, in dashboard.Input, csrfToken string) error {
			in.Interactive = true
			in.CSRFToken = csrfToken
			return dashboard.RenderHTML(w, in)
		},
	})
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	defer ln.Close()

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	fmt.Fprintf(os.Stdout, "QMemory interactive UI listening on http://%s (loopback only, press Ctrl+C to stop)\n", ln.Addr().String())
	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func runInit(args []string) error {
	return runInitTo(args, os.Stdout)
}

func runInitTo(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	apply := fs.Bool("apply", false, "Write detected client configs (with .qmemory.bak backup); defaults to read-only dry-run")
	clientFlag := fs.String("client", "all", "Comma-separated clients to inspect/configure (all|claude|codex|cursor)")
	binFlag := fs.String("bin", "", "Explicit qmemory binary path to write into client configs")
	homeFlag := fs.String("home", "", "Optional home directory override (defaults to user home)")
	jsonOut := fs.Bool("json", false, "Output structured JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	bin := strings.TrimSpace(*binFlag)
	if bin == "" {
		if exe, err := os.Executable(); err == nil && exe != "" {
			bin = exe
		} else {
			bin = "qmemory"
		}
	}

	res, err := setup.Run(setup.Options{
		HomeDir:    strings.TrimSpace(*homeFlag),
		BinaryPath: bin,
		Clients:    []string{*clientFlag},
		Apply:      *apply,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(res, "", "  ")
		_, err = fmt.Fprintln(out, string(b))
		return err
	}
	mode := "只读预览（加 --apply 才会写入并自动备份）"
	if res.Apply {
		mode = "已执行写入"
	}
	fmt.Fprintf(out, "=== QMemory 客户端一键接入（%s）===\n", mode)
	fmt.Fprintf(out, "  Binary: %s\n\n", res.BinaryPath)
	for _, r := range res.Results {
		fmt.Fprintf(out, "  - %-8s [%s] %s\n", r.Client, r.Status, r.ConfigPath)
		if r.Detail != "" {
			fmt.Fprintf(out, "             %s\n", r.Detail)
		}
		if r.BackupPath != "" {
			fmt.Fprintf(out, "             backup: %s\n", r.BackupPath)
		}
	}
	return nil
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `qmemory v0.8 - Local-first Markdown + SQLite FTS5 Knowledge Base

Commands:
  qmemory init     [--client all|claude|codex|cursor] [--apply] [--bin <path>] [--json]
  qmemory ui       [--addr 127.0.0.1:8787] [--days 7] [--stale-days 14] [--vault <dir>]
  qmemory backfill [--project <slug>] [--limit <n>] [--file <jsonl>] [--dry-run]
  qmemory scan     [--source codex|claude|antigravity|all] [--since 24h] [--min-age 45s] [--project <slug>] [--limit <n>] [--dry-run] [--vault <dir>]
  qmemory retry    [--project <slug>] [--limit <n>] [--dry-run] [--vault <dir>]
  qmemory gc       [--project <slug>] [--stale-days 14] [--promote <id> --maturity confirmed | --quarantine <id>] [--json] [--vault <dir>]
  qmemory move     <card-id> --to <project> [--json] [--vault <dir>]
  qmemory mcp      [--cwd <dir>] [--client <name>] [--vault <dir>]
  qmemory hook     [--async] [--debounce 90s] [--file <jsonl>] [--cwd <dir>] [--vault <dir>]
  qmemory index    [--cwd <dir>] [--vault <dir>]
  qmemory sync     [--rebuild] [--vault <dir>]
  qmemory search   [--cwd <dir>] [--limit <n>] [--archived] <query>
  qmemory recall   [--hook] [--cwd <dir>] [--client <name>] [--limit 3] [--max-runes 520] [--json] [--vault <dir>] [prompt...]
  qmemory read     [--cwd <dir>] [--history] <card-id>
  qmemory status   [--vault <dir>]
  qmemory report   [--days 7] [--stale-days 14] [--cwd <dir>] [--fix-links] [--json | --html] [--out <file>] [--vault <dir>]`)
}
