package backfill

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"qmemory/internal/extract"
	"qmemory/internal/ingest"
	"qmemory/internal/store"
)

// Options configures historical conversation discovery and distillation.
type Options struct {
	ProjectFilter    string   // Optional: only process sessions matching this sanitized project slug
	ExplicitFiles    []string // Optional: process specific JSONL transcript paths instead of auto-discovery
	Limit            int      // Max LLM-processed sessions (0 = unlimited)
	DryRun           bool     // Discover, normalize, and classify without calling LLM or mutating vault
	IncludeSubagents bool     // Also ingest delegated child/subagent sessions (default false)
	Out              io.Writer
}

// Report summarizes a backfill run.
type Report struct {
	ScannedFiles      int            `json:"scanned_files"`
	SkippedSandbox    int            `json:"skipped_sandbox"`
	SkippedSubagent   int            `json:"skipped_subagent"`
	SkippedEmpty      int            `json:"skipped_empty"`
	SkippedAlreadyIn  int            `json:"skipped_already_ingested"`
	SkippedDuplicate  int            `json:"skipped_duplicate"`
	MatchedProject    map[string]int `json:"matched_by_project"`
	ProcessedSessions int            `json:"processed_sessions"`
	CardsSaved        int            `json:"cards_saved"`
	CardsSuperseded   int            `json:"cards_superseded"`
	QuotesDropped     int            `json:"quotes_dropped"`
	Errors            int            `json:"errors"`
}

type candidateSession struct {
	path        string
	project     string
	sessionKey  string
	contentHash string
	rec         *ingest.SessionRecord
}

// ClientForTranscriptPath derives a normalized client telemetry label from source and transcript path.
func ClientForTranscriptPath(source, path string) string {
	src := strings.ToLower(strings.TrimSpace(source))
	if src == "codex" {
		norm := strings.ToLower(ingest.TranslateHostPath(path))
		if len(norm) >= len("/mnt/c/users/") && strings.HasPrefix(norm, "/mnt/") &&
			norm[5] >= 'a' && norm[5] <= 'z' && norm[6] == '/' && strings.HasPrefix(norm[7:], "users/") {
			return "codex-win"
		}
		return "codex-wsl"
	}
	if src == "claude" {
		return "claude-code"
	}
	if src != "" {
		return src
	}
	return "unknown"
}

// ParseSources validates and normalizes a comma-separated transcript source list
// ("codex", "claude", "antigravity", or "all"). Empty input returns ["all"].
func ParseSources(raw string) ([]string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return []string{"all"}, nil
	}
	parts := strings.Split(trimmed, ",")
	seen := make(map[string]bool, len(parts))
	out := make([]string, 0, len(parts))
	hasAll := false
	for _, part := range parts {
		tok := strings.TrimSpace(part)
		if tok == "" {
			continue
		}
		switch tok {
		case "codex", "claude", "antigravity":
			if !seen[tok] {
				seen[tok] = true
				out = append(out, tok)
			}
		case "all":
			hasAll = true
		default:
			return nil, fmt.Errorf("unsupported --source %q (supported: codex, claude, antigravity, all, or comma-separated)", tok)
		}
	}
	if hasAll {
		return []string{"all"}, nil
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("unsupported --source %q (supported: codex, claude, antigravity, all, or comma-separated)", raw)
	}
	return out, nil
}

// DiscoverDefaultPaths finds historical Codex (WSL + Windows), Antigravity, and Claude JSONL transcripts.
func DiscoverDefaultPaths() []string {
	return DiscoverPathsBySource("all")
}

// DiscoverPathsBySource finds transcript JSONL files for one or more comma-separated sources
// ("codex", "claude", "antigravity") or "all".
func DiscoverPathsBySource(source string) []string {
	sources, err := ParseSources(source)
	if err != nil {
		return nil
	}
	wantCodex, wantClaude, wantAgy := false, false, false
	for _, s := range sources {
		switch s {
		case "all":
			wantCodex, wantClaude, wantAgy = true, true, true
		case "codex":
			wantCodex = true
		case "claude":
			wantClaude = true
		case "antigravity":
			wantAgy = true
		}
	}

	home, _ := os.UserHomeDir()
	type scanRoot struct {
		dir    string
		filter func(path string, name string) bool
	}
	var roots []scanRoot

	isRollout := func(_ string, name string) bool {
		return strings.HasPrefix(name, "rollout-") && strings.HasSuffix(name, ".jsonl")
	}
	isClaude := func(_ string, name string) bool {
		return strings.HasSuffix(name, ".jsonl")
	}
	isAgy := func(_ string, name string) bool {
		return name == "transcript.jsonl"
	}

	if home != "" {
		if wantCodex {
			roots = append(roots,
				scanRoot{filepath.Join(home, ".codex", "sessions"), isRollout},
				scanRoot{filepath.Join(home, ".codex", "archived_sessions"), isRollout},
			)
		}
		if wantClaude {
			roots = append(roots,
				scanRoot{filepath.Join(home, ".claude", "projects"), isClaude},
			)
		}
		if wantAgy {
			roots = append(roots,
				scanRoot{filepath.Join(home, ".t3", "userdata", "providers", "antigravity"), isAgy},
				scanRoot{filepath.Join(home, ".gemini"), isAgy},
			)
		}
	}

	// Windows mounted user profiles (/mnt/c/Users/*/.codex), skipping shared/system profiles
	if wantCodex {
		if winUsers, err := os.ReadDir("/mnt/c/Users"); err == nil {
			for _, u := range winUsers {
				if !u.IsDir() {
					continue
				}
				switch strings.ToLower(u.Name()) {
				case "public", "default", "default user", "all users":
					continue
				}
				base := filepath.Join("/mnt/c/Users", u.Name())
				roots = append(roots,
					scanRoot{filepath.Join(base, ".codex", "sessions"), isRollout},
					scanRoot{filepath.Join(base, ".codex", "archived_sessions"), isRollout},
				)
			}
		}
	}

	var paths []string
	seen := make(map[string]bool)
	for _, r := range roots {
		if _, err := os.Stat(r.dir); err != nil {
			continue
		}
		_ = filepath.WalkDir(r.dir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			if r.filter(p, d.Name()) && !seen[p] {
				seen[p] = true
				paths = append(paths, p)
			}
			return nil
		})
	}
	return paths
}

// Run executes discovery, normalization, chronological sorting, and 4-question distillation.
func Run(ctx context.Context, vault *store.Vault, ext *extract.Extractor, opts Options) (*Report, error) {
	rep := &Report{
		MatchedProject: make(map[string]int),
	}
	logf := func(format string, args ...any) {
		if opts.Out != nil {
			_, _ = fmt.Fprintf(opts.Out, format+"\n", args...)
		}
	}

	paths := opts.ExplicitFiles
	if len(paths) == 0 {
		paths = DiscoverDefaultPaths()
	}
	rep.ScannedFiles = len(paths)

	filterSlug := ""
	if strings.TrimSpace(opts.ProjectFilter) != "" {
		filterSlug = store.SanitizeProjectSlug(opts.ProjectFilter)
	}

	var candidates []candidateSession
	seenContentHash := make(map[string]bool)

	for _, p := range paths {
		if filterSlug != "" && fastSkipByFirstLineCWD(p, filterSlug) {
			continue
		}
		rec, err := ingest.ParseTranscript(p)
		if err != nil {
			rep.Errors++
			continue
		}
		if extract.ShouldPreSkip(rec) {
			rep.SkippedEmpty++
			continue
		}
		if rec.IsSubagent && !opts.IncludeSubagents {
			rep.SkippedSubagent++
			continue
		}
		// Skip Guardian internal auto-review micro-sessions
		if len(rec.Turns) == 1 && strings.Contains(rec.Turns[0].UserText, "Guardian") && len([]rune(rec.Turns[0].FinalAnswer)) < 120 {
			rep.SkippedEmpty++
			continue
		}

		project := "personal"
		if strings.TrimSpace(rec.CWD) != "" {
			slug, _, skip := ingest.ResolveProject(rec.CWD)
			if skip {
				rep.SkippedSandbox++
				continue
			}
			project = store.SanitizeProjectSlug(slug)
		}

		if filterSlug != "" && project != filterSlug {
			continue
		}

		// Compute content hash over redacted turns for deduplication across parent/child or archived copies
		h := SessionDigest(project, rec)
		if seenContentHash[h] {
			rep.SkippedDuplicate++
			continue
		}
		seenContentHash[h] = true

		if rec.StartedAt.IsZero() {
			if st, statErr := os.Stat(p); statErr == nil {
				rec.StartedAt = st.ModTime().UTC()
			}
		}

		sKey := fmt.Sprintf("%s:%s", rec.Source, rec.SessionID)
		if !opts.DryRun {
			already, err := vault.IsSessionIngested(sKey, h)
			if err == nil && already {
				rep.SkippedAlreadyIn++
				continue
			}
		}

		rep.MatchedProject[project]++
		candidates = append(candidates, candidateSession{
			path:        p,
			project:     project,
			sessionKey:  sKey,
			contentHash: h,
			rec:         rec,
		})
	}

	// Strictly sort chronologically (oldest -> newest) so newer decisions naturally supersede older ones!
	sort.SliceStable(candidates, func(i, j int) bool {
		if !candidates[i].rec.StartedAt.Equal(candidates[j].rec.StartedAt) {
			return candidates[i].rec.StartedAt.Before(candidates[j].rec.StartedAt)
		}
		return candidates[i].sessionKey < candidates[j].sessionKey
	})

	if opts.DryRun {
		logf("[dry-run] 扫描=%d 有效待处理=%d 沙盒跳过=%d 子任务跳过=%d 空/琐碎跳过=%d 重复跳过=%d",
			rep.ScannedFiles, len(candidates), rep.SkippedSandbox, rep.SkippedSubagent, rep.SkippedEmpty, rep.SkippedDuplicate)
		return rep, nil
	}

	for _, cand := range candidates {
		if opts.Limit > 0 && rep.ProcessedSessions >= opts.Limit {
			break
		}
		if err := ctx.Err(); err != nil {
			return rep, err
		}

		created, superseded, dropped, err := IngestSingleSession(ctx, vault, ext, cand.project, cand.path, cand.rec)
		if err != nil {
			rep.Errors++
			logf("[warn] 提炼失败 %s (%s): %v", cand.sessionKey, cand.project, err)
			continue
		}
		_ = vault.MarkSessionIngestedTurns(cand.sessionKey, cand.rec.Source, cand.project, cand.path, cand.contentHash, created, len(cand.rec.Turns))
		rep.ProcessedSessions++
		rep.CardsSaved += created
		rep.CardsSuperseded += superseded
		rep.QuotesDropped += dropped
		logf("[%d] %s | %s (%s) -> 产出 %d 张卡 (替代旧卡 %d)",
			rep.ProcessedSessions,
			cand.rec.StartedAt.UTC().Format("2006-01-02 15:04"),
			cand.project,
			cand.sessionKey,
			created,
			superseded,
		)
	}

	return rep, nil
}

// IngestStats breaks down card mutations from a single distilled session.
type IngestStats struct {
	Created       int
	Refined       int
	Superseded    int
	Unchanged     int
	QuotesDropped int
}

// PrepareIncrementalSession slices only newly appended turns past lastTurnCount
// so long multi-turn threads do not re-distill already processed history.
// It returns skip=true when the new delta contains no durable decision/fix signal.
func PrepareIncrementalSession(rec *ingest.SessionRecord, lastTurnCount int) (*ingest.SessionRecord, bool) {
	if rec == nil || len(rec.Turns) == 0 {
		return nil, true
	}
	if lastTurnCount <= 0 || lastTurnCount > len(rec.Turns) {
		return rec, extract.ShouldPreSkip(rec)
	}
	startIdx := lastTurnCount
	if startIdx == len(rec.Turns) {
		// Same turn count with changed digest means the final turn was updated in place.
		startIdx = len(rec.Turns) - 1
	}
	newTurns := rec.Turns[startIdx:]
	if shouldSkipDeltaTurns(newTurns) {
		return nil, true
	}

	delta := *rec
	if len(newTurns) == 1 && len([]rune(strings.TrimSpace(newTurns[0].UserText))) < 40 && startIdx > 0 {
		// Preserve 1 immediately preceding turn so brief confirmations (e.g. "按方案二改")
		// keep their referent without re-sending the entire historical tail.
		delta.Turns = append([]ingest.Turn(nil), rec.Turns[startIdx-1:startIdx+1]...)
	} else {
		delta.Turns = append([]ingest.Turn(nil), newTurns...)
	}
	return &delta, false
}

var deltaSignalKeywords = []string{
	"决定", "拍板", "规则", "规范", "红线", "禁止", "不要", "不能", "别用", "不得",
	"改", "错", "升", "降", "删", "换", "用", "按", "记", "验证", "确认", "同意",
	"停", "关", "开", "只", "仅", "不", "别", "否",
	"必须", "根因", "修复", "方案", "以后", "默认", "优先", "推翻",
	"覆盖", "替代", "坑", "报错", "失败", "超时", "权限", "隔离", "锁定", "脱敏",
	"error", "fail", "bug", "fix", "rule", "never", "must", "instead", "avoid",
	"no", "not", "use", "change", "drop", "stop", "keep", "enable", "disable", "verify", "confirm",
}

func hasDeltaNumeral(s string) bool {
	for _, r := range s {
		if r >= '0' && r <= '9' {
			return true
		}
		switch r {
		case '零', '〇', '一', '二', '两', '三', '四', '五', '六', '七', '八', '九', '十', '百', '千', '万', '亿':
			return true
		}
	}
	return false
}

func shouldSkipDeltaTurns(turns []ingest.Turn) bool {
	if len(turns) == 0 {
		return true
	}
	totalRunes := 0
	hasFiles := false
	var combined strings.Builder
	for _, t := range turns {
		u := strings.TrimSpace(t.UserText)
		a := strings.TrimSpace(t.FinalAnswer)
		totalRunes += len([]rune(u)) + len([]rune(a))
		if len(t.TouchedFiles) > 0 {
			hasFiles = true
		}
		combined.WriteString(strings.ToLower(u))
		combined.WriteByte(' ')
		combined.WriteString(strings.ToLower(a))
		combined.WriteByte(' ')
	}
	if totalRunes == 0 {
		return true
	}
	if hasFiles {
		return false
	}
	text := combined.String()
	if hasDeltaNumeral(text) {
		return false
	}
	for _, kw := range deltaSignalKeywords {
		if strings.Contains(text, kw) {
			return false
		}
	}
	return totalRunes < 24
}

// IngestSingleSession runs 4-question distillation on one parsed SessionRecord and writes resulting Markdown cards.
func IngestSingleSession(ctx context.Context, vault *store.Vault, ext *extract.Extractor, project, filePath string, rec *ingest.SessionRecord) (saved int, superseded int, dropped int, err error) {
	st, err := IngestSingleSessionDetailed(ctx, vault, ext, project, filePath, rec)
	return st.Created + st.Refined + st.Superseded, st.Superseded, st.QuotesDropped, err
}

// IngestSingleSessionDetailed runs 4-question distillation using rec.StartedAt (historical replay mode).
func IngestSingleSessionDetailed(ctx context.Context, vault *store.Vault, ext *extract.Extractor, project, filePath string, rec *ingest.SessionRecord) (IngestStats, error) {
	return IngestSingleSessionAt(ctx, vault, ext, project, filePath, rec, time.Time{})
}

// IngestSingleSessionAt runs 4-question distillation and stamps cards with `eventTime` when non-zero
// (used by live Stop hooks so multi-day threads stamp today's real date instead of session start date).
func IngestSingleSessionAt(ctx context.Context, vault *store.Vault, ext *extract.Extractor, project, filePath string, rec *ingest.SessionRecord, eventTime time.Time) (IngestStats, error) {
	var stats IngestStats
	existing, err := vault.ActiveCards(project)
	if err != nil {
		return stats, err
	}

	res, err := ext.Extract(ctx, project, rec, existing)
	if err != nil {
		return stats, err
	}
	stats.QuotesDropped = res.DroppedQuote

	ts := eventTime.UTC()
	if ts.IsZero() {
		ts = rec.StartedAt
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
	}

	if res.Brief != "" {
		_ = vault.AppendRecentBrief(project, store.RecentBrief{
			SessionID: rec.SessionID,
			Source:    rec.Source,
			Timestamp: ts.UTC().Format(time.RFC3339),
			Summary:   res.Brief,
		})
	}

	if res.Action != "save" || len(res.Items) == 0 {
		return stats, nil
	}

	sourceTag := fmt.Sprintf("%s:%s", rec.Source, shortenID(rec.SessionID))
	for _, it := range res.Items {
		if isProtectedProfileKey(it.TopicKey) {
			continue
		}
		targetProj := project
		if strings.EqualFold(it.Scope, "personal") {
			targetProj = "personal"
		}
		isSupersede := strings.EqualFold(strings.TrimSpace(it.Mode), "supersede")
		card := store.Card{
			Project:    targetProj,
			TopicKey:   it.TopicKey,
			Type:       store.NormalizeCardType(it.Type),
			Maturity:   store.NormalizeMaturity(it.Maturity),
			Title:      it.Title,
			ValidFrom:  ts.UTC().Format("2006-01-02"),
			Tags:       it.Tags,
			Sources:    []string{sourceTag},
			Conclusion: it.Conclusion,
			Reason:     it.Reason,
			Excluded:   it.Excluded,
			Quote:      it.Quote,
		}
		if isSupersede {
			card.TargetSupersedeID = it.SupersedesID
		}
		written, upErr := vault.UpsertCard(card, isSupersede, ts)
		if upErr != nil {
			return stats, upErr
		}
		switch written.LastAction {
		case "refined":
			stats.Refined++
		case "superseded":
			stats.Superseded++
		case "unchanged":
			stats.Unchanged++
		default:
			stats.Created++
		}
	}
	return stats, nil
}

// SessionDigest preserves the content hash used by the ingested_sessions ledger.
func SessionDigest(project string, rec *ingest.SessionRecord) string {
	h := sha256.New()
	_, _ = io.WriteString(h, project+"\n")
	for _, t := range rec.Turns {
		_, _ = io.WriteString(h, strings.TrimSpace(t.UserText)+"\n---\n"+strings.TrimSpace(t.FinalAnswer)+"\n===\n")
	}
	return hex.EncodeToString(h.Sum(nil))
}

func shortenID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// isProtectedProfileKey prevents automated Hook/backfill distillation from
// creating, refining, or superseding manually curated profile/* cards.
func isProtectedProfileKey(raw string) bool {
	norm := store.NormalizeTopicKey(raw)
	return norm == "profile" || strings.HasPrefix(norm, "profile/")
}

// fastSkipByFirstLineCWD inspects only the first 4 KiB of Codex rollout files
// so `--project <slug>` avoids reading multi-megabyte unrelated files over /mnt/c.
func fastSkipByFirstLineCWD(path, wantSlug string) bool {
	if !strings.HasPrefix(filepath.Base(path), "rollout-") {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 4096)
	n, _ := f.Read(buf)
	if n <= 0 {
		return false
	}
	firstLine := string(buf[:n])
	if nl := strings.IndexByte(firstLine, '\n'); nl >= 0 {
		firstLine = firstLine[:nl]
	}
	if !strings.Contains(firstLine, `"session_meta"`) {
		return false
	}
	idx := strings.Index(firstLine, `"cwd":"`)
	if idx < 0 {
		return false
	}
	rest := firstLine[idx+len(`"cwd":"`):]
	// Find closing quote accounting for escaped backslashes/quotes
	var raw strings.Builder
	escaped := false
	foundEnd := false
	for i := 0; i < len(rest); i++ {
		ch := rest[i]
		if escaped {
			if ch == '\\' || ch == '"' || ch == '/' {
				raw.WriteByte(ch)
			} else {
				raw.WriteByte('\\')
				raw.WriteByte(ch)
			}
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			foundEnd = true
			break
		}
		raw.WriteByte(ch)
	}
	if !foundEnd || raw.Len() == 0 {
		return false
	}
	slug, _, skip := ingest.ResolveProject(raw.String())
	if skip {
		return true
	}
	return store.SanitizeProjectSlug(slug) != wantSlug
}
