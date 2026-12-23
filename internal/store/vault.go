package store

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"qmemory/internal/ingest"

	_ "github.com/mattn/go-sqlite3"
)

var (
	ErrNotFound     = errors.New("card not found in authorized scope")
	ErrAccessDenied = errors.New("project scope access denied")
)

// SearchHit is an L2 progressive-disclosure result (~60 tokens per hit).
type SearchHit struct {
	ID         string       `json:"id"`
	Project    string       `json:"project"`
	TopicKey   string       `json:"topic_key"`
	Type       CardType     `json:"type"`
	Status     CardStatus   `json:"status"`
	Maturity   CardMaturity `json:"maturity"`
	Title      string       `json:"title"`
	Heading    string       `json:"heading,omitempty"`
	Snippet    string       `json:"snippet"`
	UpdatedAt  string       `json:"updated_at"`
	Score      float64      `json:"score"`
	Superseded string       `json:"superseded_by,omitempty"`
}

// RecentBrief captures a 1-line recent session summary to bridge extraction lag.
type RecentBrief struct {
	SessionID string `json:"session_id"`
	Source    string `json:"source"`
	Timestamp string `json:"timestamp"`
	Summary   string `json:"summary"`
}

// SearchResponse bundles L2 card hits with recent session activity briefs.
type SearchResponse struct {
	Scope          []string      `json:"scope"`
	Query          string        `json:"query"`
	Hits           []SearchHit   `json:"hits"`
	RecentActivity []RecentBrief `json:"recent_activity,omitempty"`
}

// ReadResult bundles an L3 full Markdown card and optional superseded history chain.
type ReadResult struct {
	ID       string   `json:"id"`
	Project  string   `json:"project"`
	Status   string   `json:"status"`
	FilePath string   `json:"file_path"`
	Markdown string   `json:"markdown"`
	History  []string `json:"history,omitempty"`
}

// ProjectStat summarizes cards per project for `qmemory status`.
type ProjectStat struct {
	Project    string `json:"project"`
	Active     int    `json:"active"`
	Superseded int    `json:"superseded"`
}

// Vault manages plain-text Markdown knowledge files and the derived SQLite FTS5 index.
type Vault struct {
	mu       sync.Mutex
	root     string
	dbPath   string
	db       *sql.DB
	lockFile *os.File
}

// DefaultVaultRoot returns ~/.local/share/qmemory/vault unless QMEMORY_HOME is set.
func DefaultVaultRoot() (string, error) {
	if env := strings.TrimSpace(os.Getenv("QMEMORY_HOME")); env != "" {
		return filepath.Abs(env)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "qmemory", "vault"), nil
}

// OpenVault initializes or opens a Markdown + SQLite FTS5 vault at root.
func OpenVault(root string) (*Vault, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(absRoot, "personal", "cards"), 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(absRoot, "personal", "archive"), 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(absRoot, "projects"), 0o700); err != nil {
		return nil, err
	}
	if realRoot, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = realRoot
	}

	lockPath := filepath.Join(absRoot, ".vault.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open vault lock: %w", err)
	}

	dbPath := filepath.Join(absRoot, "index.sqlite")
	dsn := fmt.Sprintf("file:%s?_busy_timeout=5000&_journal_mode=WAL&_foreign_keys=on&_txlock=immediate", filepath.ToSlash(dbPath))
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		_ = lf.Close()
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	v := &Vault{
		root:     absRoot,
		dbPath:   dbPath,
		db:       db,
		lockFile: lf,
	}
	if err := v.initSchema(); err != nil {
		_ = db.Close()
		_ = lf.Close()
		return nil, err
	}
	return v, nil
}

func (v *Vault) Root() string { return v.root }

func (v *Vault) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	var firstErr error
	if v.db != nil {
		if err := v.db.Close(); err != nil {
			firstErr = err
		}
	}
	if v.lockFile != nil {
		if err := v.lockFile.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (v *Vault) lockProcess() error {
	if v.lockFile == nil {
		return nil
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := syscall.Flock(int(v.lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("vault lock busy timeout (5s)")
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func (v *Vault) unlockProcess() {
	if v.lockFile != nil {
		_ = syscall.Flock(int(v.lockFile.Fd()), syscall.LOCK_UN)
	}
}

func (v *Vault) initSchema() error {
	schema := `
CREATE TABLE IF NOT EXISTS cards (
	id TEXT PRIMARY KEY,
	project TEXT NOT NULL,
	topic_key TEXT NOT NULL,
	type TEXT NOT NULL,
	status TEXT NOT NULL,
	maturity TEXT NOT NULL,
	title TEXT NOT NULL,
	summary TEXT NOT NULL,
	valid_from TEXT NOT NULL DEFAULT '',
	valid_until TEXT NOT NULL DEFAULT '',
	supersedes TEXT NOT NULL DEFAULT '',
	superseded_by TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	rel_path TEXT NOT NULL UNIQUE,
	mtime_ns INTEGER NOT NULL,
	file_size INTEGER NOT NULL,
	sha256 TEXT NOT NULL,
	pinned INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_cards_project_status ON cards(project, status);
CREATE INDEX IF NOT EXISTS idx_cards_project_topic ON cards(project, topic_key, status);

CREATE TABLE IF NOT EXISTS chunks (
	chunk_id INTEGER PRIMARY KEY AUTOINCREMENT,
	card_id TEXT NOT NULL REFERENCES cards(id) ON DELETE CASCADE,
	project TEXT NOT NULL,
	status TEXT NOT NULL,
	heading TEXT NOT NULL,
	content TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_chunks_card ON chunks(card_id);

CREATE TABLE IF NOT EXISTS index_meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS ingested_sessions (
	session_key TEXT PRIMARY KEY,
	source TEXT NOT NULL,
	project TEXT NOT NULL,
	file_path TEXT NOT NULL,
	content_hash TEXT NOT NULL,
	cards_created INTEGER NOT NULL DEFAULT 0,
	last_turn_count INTEGER NOT NULL DEFAULT 0,
	processed_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS failed_hooks (
	session_key TEXT PRIMARY KEY,
	project TEXT NOT NULL,
	transcript_path TEXT NOT NULL,
	cwd_hint TEXT NOT NULL DEFAULT '',
	last_error TEXT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 1,
	updated_at TEXT NOT NULL
);
`
	if _, err := v.db.Exec(schema); err != nil {
		return fmt.Errorf("init sqlite schema (ensure built with -tags sqlite_fts5): %w", err)
	}
	if _, err := v.db.Exec(`ALTER TABLE ingested_sessions ADD COLUMN last_turn_count INTEGER NOT NULL DEFAULT 0`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column name: last_turn_count") {
		return fmt.Errorf("migrate ingested_sessions: %w", err)
	}
	if _, err := v.db.Exec(`ALTER TABLE cards ADD COLUMN pinned INTEGER NOT NULL DEFAULT 0`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column name: pinned") {
		return fmt.Errorf("migrate cards pinned: %w", err)
	}
	current, err := tokenizerCurrent(v.db)
	if err != nil {
		return err
	}
	if !current {
		// Recheck after acquiring the file lock in case another opener migrated first.
		_, err = v.syncLocked()
	}
	return err
}

func tokenizerCurrent(db interface{ QueryRow(string, ...any) *sql.Row }) (bool, error) {
	var version string
	err := db.QueryRow(`SELECT value FROM index_meta WHERE key='tokenizer_version'`).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return version == tokenizerVersion, err
}

// SanitizeProjectSlug enforces safe lowercase directory names and blocks traversal.
func SanitizeProjectSlug(slug string) string {
	s := strings.ToLower(strings.TrimSpace(slug))
	s = strings.ReplaceAll(s, "\\", "-")
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, "..", "")
	s = nonSlugRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-.")
	if s == "" {
		return "personal"
	}
	return s
}

func (v *Vault) projectBaseDir(project string) string {
	p := SanitizeProjectSlug(project)
	if p == "personal" {
		return filepath.Join(v.root, "personal")
	}
	return filepath.Join(v.root, "projects", p)
}

// Sync reconciles all Markdown files on disk with index.sqlite (human edits, manual additions, deletions)
// and refreshes INDEX.md for any touched project.
func (v *Vault) Sync() (changed int, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.syncLocked()
}

// RebuildIndex clears derived card/chunk FTS tables (preserving ingested_sessions ledger)
// and re-indexes all Markdown files from disk.
func (v *Vault) RebuildIndex() (int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.lockProcess(); err != nil {
		return 0, err
	}
	defer v.unlockProcess()
	return v.syncIndexNoFlock(true)
}

type diskCardMeta struct {
	absPath string
	relPath string
	project string
	inArch  bool
	mtimeNS int64
	size    int64
}

func (v *Vault) syncLocked() (int, error) {
	if err := v.lockProcess(); err != nil {
		return 0, err
	}
	defer v.unlockProcess()
	return v.syncNoFlock()
}

func (v *Vault) syncNoFlock() (int, error) {
	return v.syncIndexNoFlock(false)
}

// syncProjectsNoFlock reconciles only the selected projects under both locks.
func (v *Vault) syncProjectsNoFlock(projects ...string) (int, error) {
	if len(projects) == 0 {
		return 0, nil
	}
	return v.syncIndexNoFlock(false, sanitizeScope(projects)...)
}

func (v *Vault) collectDiskCardsLocked(projects ...string) ([]diskCardMeta, map[string]bool, error) {
	var found []diskCardMeta
	touchedProjects := make(map[string]bool)

	collectProject := func(project, baseDir string) error {
		// A previous sync may have committed SQLite before writing the snapshot.
		st, err := os.Lstat(filepath.Join(baseDir, "INDEX.md"))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		// Remember empty projects too. A rebuild discards the old card rows
		// before the normal deletion pass can flag their stale snapshots.
		touchedProjects[project] = touchedProjects[project] || err != nil || !st.Mode().IsRegular()
		for _, sub := range []struct {
			name string
			arch bool
		}{
			{"cards", false},
			{"archive", true},
		} {
			dir := filepath.Join(baseDir, sub.name)
			if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
				continue
			}
			err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if d.Type()&fs.ModeSymlink != 0 {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if d.IsDir() || !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
					return nil
				}
				info, err := os.Lstat(path)
				if err != nil || !info.Mode().IsRegular() {
					return nil
				}
				rel, err := filepath.Rel(v.root, path)
				if err != nil || strings.HasPrefix(rel, "..") {
					return nil
				}
				found = append(found, diskCardMeta{
					absPath: path,
					relPath: filepath.ToSlash(rel),
					project: project,
					inArch:  sub.arch,
					mtimeNS: info.ModTime().UnixNano(),
					size:    info.Size(),
				})
				return nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	}

	scoped := len(projects) > 0
	if scoped {
		for _, project := range projects {
			dir := v.projectBaseDir(project)
			if st, err := os.Lstat(dir); err == nil && !st.IsDir() {
				return nil, nil, ErrAccessDenied
			} else if err != nil && !os.IsNotExist(err) {
				return nil, nil, err
			}
			if err := collectProject(project, dir); err != nil {
				return nil, nil, err
			}
		}
	} else {
		if err := collectProject("personal", filepath.Join(v.root, "personal")); err != nil {
			return nil, nil, err
		}
		projRoot := filepath.Join(v.root, "projects")
		entries, err := os.ReadDir(projRoot)
		if err != nil && !os.IsNotExist(err) {
			return nil, nil, err
		}
		for _, e := range entries {
			if e.IsDir() && e.Type()&fs.ModeSymlink == 0 {
				pSlug := SanitizeProjectSlug(e.Name())
				if err := collectProject(pSlug, filepath.Join(projRoot, e.Name())); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	return found, touchedProjects, nil
}

func (v *Vault) writeTouchedIndexesLocked(touchedProjects map[string]bool, force bool) error {
	var firstErr error
	for proj, changed := range touchedProjects {
		if !changed && !force {
			continue
		}
		if err := v.writeProjectIndexLocked(proj); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("write INDEX.md for %s: %w", proj, err)
		}
	}
	return firstErr
}

func (v *Vault) syncIndexNoFlock(forceRebuild bool, projects ...string) (int, error) {
	changed, touchedProjects, rebuild, err := v.syncDBNoFlock(forceRebuild, projects...)
	if err != nil {
		return 0, err
	}
	return changed, v.writeTouchedIndexesLocked(touchedProjects, rebuild)
}

func (v *Vault) syncDBNoFlock(forceRebuild bool, projects ...string) (int, map[string]bool, bool, error) {
	found, touchedProjects, err := v.collectDiskCardsLocked(projects...)
	if err != nil {
		return 0, nil, false, err
	}
	scoped := len(projects) > 0

	// Open immediate write transaction BEFORE reading existing snapshot to eliminate cross-process TOCTOU window
	tx, err := v.db.Begin()
	if err != nil {
		return 0, nil, false, err
	}
	defer tx.Rollback()
	current, err := tokenizerCurrent(tx)
	if err != nil {
		return 0, nil, false, err
	}
	rebuild := forceRebuild || !current
	if scoped && rebuild {
		// A global tokenizer migration requires a complete disk snapshot.
		return 0, nil, false, errors.New("tokenizer changed: run a full sync before writing")
	}
	if rebuild {
		// Change the tokenizer, derived rows and version atomically. Neither
		// ingestion ledger participates in this transaction's writes.
		if _, err := tx.Exec(`
DROP TABLE IF EXISTS chunks_fts;
DELETE FROM chunks;
DELETE FROM cards;
CREATE VIRTUAL TABLE chunks_fts USING fts5(
	title_tokens, body_tokens, tokenize="unicode61 tokenchars '_-.'"
);`); err != nil {
			return 0, nil, false, fmt.Errorf("rebuild index (ensure built with -tags sqlite_fts5): %w", err)
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO index_meta(key,value) VALUES ('tokenizer_version',?)`, tokenizerVersion); err != nil {
			return 0, nil, false, err
		}
	}

	type dbMeta struct {
		id      string
		project string
		mtimeNS int64
		size    int64
		sha256  string
	}
	existing := make(map[string]dbMeta)
	query := `SELECT id, project, rel_path, mtime_ns, file_size, sha256 FROM cards`
	var args []any
	if scoped {
		query += " WHERE project IN (" + strings.TrimSuffix(strings.Repeat("?,", len(projects)), ",") + ")"
		for _, project := range projects {
			args = append(args, project)
		}
	}
	rows, err := tx.Query(query, args...)
	if err != nil {
		return 0, nil, false, err
	}
	for rows.Next() {
		var rel string
		var m dbMeta
		if err := rows.Scan(&m.id, &m.project, &rel, &m.mtimeNS, &m.size, &m.sha256); err != nil {
			_ = rows.Close()
			return 0, nil, false, err
		}
		existing[rel] = m
	}
	if err := rows.Err(); err != nil {
		return 0, nil, false, err
	}

	// Release IDs of vanished paths before inserting replacements in this
	// transaction. A move can change projects, and scoped inserts must still
	// reject IDs owned by any other live card.
	seenRel := make(map[string]bool, len(found))
	for _, f := range found {
		seenRel[f.relPath] = true
	}
	changed := 0
	for rel, ex := range existing {
		if !seenRel[rel] {
			if err := deleteCardByIDTx(tx, ex.id); err != nil {
				return 0, nil, false, err
			}
			touchedProjects[ex.project] = true
			changed++
		}
	}

	for _, f := range found {
		if ex, ok := existing[f.relPath]; ok && ex.mtimeNS == f.mtimeNS && ex.size == f.size {
			continue
		}
		rawBytes, readErr := os.ReadFile(f.absPath)
		if readErr != nil {
			return 0, nil, false, readErr
		}
		sum := sha256.Sum256(rawBytes)
		hashHex := hex.EncodeToString(sum[:])

		if ex, ok := existing[f.relPath]; ok && ex.sha256 == hashHex {
			if _, execErr := tx.Exec(`UPDATE cards SET mtime_ns = ?, file_size = ? WHERE rel_path = ?`, f.mtimeNS, f.size, f.relPath); execErr != nil {
				return 0, nil, false, execErr
			}
			continue
		}

		fallbackID := strings.TrimSuffix(filepath.Base(f.absPath), filepath.Ext(f.absPath))
		clean, _ := ingest.Redact(string(rawBytes))
		card := ParseCardMarkdown(clean, fallbackID, f.project)
		card.Project = f.project
		if f.inArch {
			card.Status = StatusSuperseded
		}
		if card.UpdatedAt == "" {
			card.UpdatedAt = time.Unix(0, f.mtimeNS).UTC().Format(time.RFC3339)
		}

		indexed, upsertErr := indexCardTx(tx, card, f.relPath, f.inArch, f.mtimeNS, f.size, hashHex, scoped, seenRel)
		if upsertErr != nil {
			return 0, nil, false, upsertErr
		}
		if indexed {
			touchedProjects[f.project] = true
			changed++
		}
	}

	if err = tx.Commit(); err != nil {
		return 0, nil, false, err
	}
	return changed, touchedProjects, rebuild, nil
}

func deleteCardByIDTx(tx *sql.Tx, cardID string) error {
	rows, err := tx.Query(`SELECT chunk_id FROM chunks WHERE card_id = ?`, cardID)
	if err != nil {
		return err
	}
	var chunkIDs []int64
	for rows.Next() {
		var cid int64
		if err := rows.Scan(&cid); err != nil {
			_ = rows.Close()
			return err
		}
		chunkIDs = append(chunkIDs, cid)
	}
	_ = rows.Close()

	for _, cid := range chunkIDs {
		if _, err := tx.Exec(`DELETE FROM chunks_fts WHERE rowid = ?`, cid); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM chunks WHERE card_id = ?`, cardID); err != nil {
		return err
	}
	_, err = tx.Exec(`DELETE FROM cards WHERE id = ?`, cardID)
	return err
}

func isArchiveRelPath(project, rel string) bool {
	if project == "personal" {
		return strings.HasPrefix(rel, "personal/archive/")
	}
	return strings.HasPrefix(rel, "projects/"+project+"/archive/")
}

func indexCardTx(tx *sql.Tx, c *Card, relPath string, inArch bool, mtimeNS, size int64, sha string, scoped bool, seenRel map[string]bool) (bool, error) {
	// Check if another path already owns c.ID before mutating any row.
	var ownerProject, ownerRel string
	ownerErr := tx.QueryRow(`SELECT project, rel_path FROM cards WHERE id = ? AND rel_path <> ?`, c.ID, relPath).Scan(&ownerProject, &ownerRel)
	if ownerErr != nil && !errors.Is(ownerErr, sql.ErrNoRows) {
		return false, ownerErr
	}
	if ownerErr == nil {
		ownerInArch := isArchiveRelPath(ownerProject, ownerRel)
		if scoped {
			if ownerProject != c.Project {
				return false, fmt.Errorf("duplicate card ID %q at %s conflicts with %s (project %s)", c.ID, relPath, ownerRel, ownerProject)
			}
			if inArch && !ownerInArch {
				// Keep the active cards/ file indexed rather than letting a duplicate archive shadow evict it.
				return false, nil
			}
			if !inArch && ownerInArch {
				if err := deleteCardByIDTx(tx, c.ID); err != nil {
					return false, err
				}
			} else {
				return false, fmt.Errorf("duplicate card ID %q at %s conflicts with %s (project %s)", c.ID, relPath, ownerRel, ownerProject)
			}
		} else if seenRel[ownerRel] {
			// Full sync with two live files sharing an ID: active cards/ beats archive/,
			// otherwise keep the existing owner deterministically so repeated syncs do not flip-flop.
			if !inArch && ownerInArch {
				if err := deleteCardByIDTx(tx, c.ID); err != nil {
					return false, err
				}
			} else {
				return false, nil
			}
		} else {
			if err := deleteCardByIDTx(tx, c.ID); err != nil {
				return false, err
			}
		}
	}

	// Clean any old row at the same rel_path (e.g., in-place edit or frontmatter ID change).
	var oldIDs []string
	rows, err := tx.Query(`SELECT id FROM cards WHERE rel_path = ?`, relPath)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			oldIDs = append(oldIDs, id)
		}
	}
	_ = rows.Close()
	for _, id := range oldIDs {
		if err := deleteCardByIDTx(tx, id); err != nil {
			return false, err
		}
	}

	pinnedInt := 0
	if c.Pinned || HasPinnedTag(c.Tags) {
		pinnedInt = 1
	}
	_, err = tx.Exec(`
INSERT INTO cards (
	id, project, topic_key, type, status, maturity, title, summary,
	valid_from, valid_until, supersedes, superseded_by, updated_at,
	rel_path, mtime_ns, file_size, sha256, pinned
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.Project, c.TopicKey, string(c.Type), string(c.Status), string(c.Maturity),
		c.Title, c.SummaryLine(), c.ValidFrom, c.ValidUntil, c.Supersedes, c.SupersededBy,
		c.UpdatedAt, relPath, mtimeNS, size, sha, pinnedInt,
	)
	if err != nil {
		return false, err
	}

	titleTokens := TokenizeForFTS(c.Title + " " + c.TopicKey + " " + strings.Join(c.Tags, " ") + " " + c.ID)
	chunks := SplitMarkdownChunks(c.Title, c.RawBody)
	if len(chunks) == 0 {
		chunks = []HeadingChunk{{Heading: c.Title, Content: c.SummaryLine()}}
	}
	for _, ch := range chunks {
		res, err := tx.Exec(`INSERT INTO chunks (card_id, project, status, heading, content) VALUES (?, ?, ?, ?, ?)`,
			c.ID, c.Project, string(c.Status), ch.Heading, ch.Content)
		if err != nil {
			return false, err
		}
		rowid, err := res.LastInsertId()
		if err != nil {
			return false, err
		}
		bodyTokens := TokenizeForFTS(ch.Heading + " " + ch.Content)
		if _, err := tx.Exec(`INSERT INTO chunks_fts (rowid, title_tokens, body_tokens) VALUES (?, ?, ?)`,
			rowid, titleTokens, bodyTokens); err != nil {
			return false, err
		}
	}
	return true, nil
}

// ActiveCards returns active cards for a single project ordered by updated_at desc.
func (v *Vault) ActiveCards(project string) ([]Card, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.activeCardsLocked(SanitizeProjectSlug(project))
}

func (v *Vault) activeCardsLocked(project string) ([]Card, error) {
	return v.listCardsLocked(project, true)
}

// ListCardsSnapshot reads indexed metadata without syncing or opening Markdown
// files. An empty project selects all projects, including personal.
func (v *Vault) ListCardsSnapshot(project string) ([]Card, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.listCardsLocked(project, false)
}

func (v *Vault) listCardsLocked(project string, activeOnly bool) ([]Card, error) {
	query := `SELECT id, project, topic_key, type, status, maturity, title, summary,
 valid_from, valid_until, supersedes, superseded_by, updated_at, rel_path, pinned
FROM cards WHERE 1=1`
	var args []any
	if strings.TrimSpace(project) != "" {
		query += " AND project = ?"
		args = append(args, SanitizeProjectSlug(project))
	}
	if activeOnly {
		query += " AND status = 'active'"
	}
	rows, err := v.db.Query(query+" ORDER BY project, updated_at DESC, id ASC", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Card
	for rows.Next() {
		var c Card
		var rel string
		var pinnedInt int
		if err := rows.Scan(&c.ID, &c.Project, &c.TopicKey, &c.Type, &c.Status, &c.Maturity, &c.Title, &c.Conclusion, &c.ValidFrom, &c.ValidUntil, &c.Supersedes, &c.SupersededBy, &c.UpdatedAt, &rel, &pinnedInt); err != nil {
			return nil, err
		}
		c.Pinned = pinnedInt != 0
		if !activeOnly {
			c.Summary = c.Conclusion
		}
		c.FilePath = filepath.Join(v.root, filepath.FromSlash(rel))
		out = append(out, c)
	}
	return out, rows.Err()
}

// GCPlan lists candidates for manual review. It never deletes cards.
type GCPlan struct {
	StaleDays      int    `json:"stale_days"`
	StaleDiscussed []Card `json:"stale_discussed,omitempty"`
	UnparsedDates  []Card `json:"unparsed_dates,omitempty"`
	ProgressNoise  []Card `json:"progress_noise,omitempty"`
	BrokenLinks    []Card `json:"broken_links,omitempty"`
}

// PlanGC checks both directions of history links within each project, including
// archived cards. Only active drafts can be flagged as stale.
func (v *Vault) PlanGC(project string, staleDays int, now time.Time) (*GCPlan, error) {
	if staleDays <= 0 {
		staleDays = 14
	}
	if now.IsZero() {
		now = time.Now()
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, err := v.syncLocked(); err != nil {
		return nil, err
	}
	cards, err := v.listCardsLocked(project, false)
	if err != nil {
		return nil, err
	}
	projects := make(map[string]string, len(cards))
	for _, c := range cards {
		projects[c.ID] = c.Project
	}
	plan := &GCPlan{StaleDays: staleDays}
	cutoff := now.UTC().AddDate(0, 0, -staleDays)
	for _, c := range cards {
		for _, id := range []string{c.Supersedes, c.SupersededBy} {
			if id != "" && (id == c.ID || projects[id] != c.Project) {
				plan.BrokenLinks = append(plan.BrokenLinks, c)
				break
			}
		}
		if c.Status != StatusActive {
			continue
		}
		// Snapshots omit Excluded. Read only candidates, keeping the plan
		// metadata-only even when the original contains sensitive notes.
		if IsProgressNoiseTitle(c.Type, c.Title, "") {
			rel, err := filepath.Rel(v.root, c.FilePath)
			if err != nil {
				return nil, err
			}
			path, err := v.safeJoinLocked(rel)
			if err != nil {
				return nil, err
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			clean, _ := ingest.Redact(string(raw))
			full := ParseCardMarkdown(clean, c.ID, c.Project)
			if IsProgressNoiseTitle(full.Type, full.Title, full.Excluded) {
				plan.ProgressNoise = append(plan.ProgressNoise, c)
			}
		}
		if c.Maturity != MaturityDiscussed {
			continue
		}
		updated, err := time.Parse(time.RFC3339, strings.TrimSpace(c.UpdatedAt))
		if err != nil {
			plan.UnparsedDates = append(plan.UnparsedDates, c)
		} else if updated.Before(cutoff) {
			plan.StaleDiscussed = append(plan.StaleDiscussed, c)
		}
	}
	return plan, nil
}

// cardForUpdateLocked requires both locks. Include manual edits made since the
// last sync and verify that the file still describes the requested card.
func (v *Vault) cardForUpdateLocked(id string) (*Card, string, error) {
	if id == "" {
		return nil, "", ErrNotFound
	}
	var project, rel string
	err := v.db.QueryRow(`SELECT project FROM cards WHERE id=?`, id).Scan(&project)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	if _, err := v.syncProjectsNoFlock(project); err != nil {
		return nil, "", err
	}
	var status CardStatus
	err = v.db.QueryRow(`SELECT rel_path, status FROM cards WHERE id=? AND project=?`, id, project).Scan(&rel, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	path, err := v.safeJoinLocked(rel)
	if err != nil {
		return nil, "", err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	fallback := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	card := ParseCardMarkdown(string(raw), fallback, project)
	if card.ID != id {
		return nil, "", ErrNotFound
	}
	card.Project, card.FilePath, card.Status = project, path, status
	return card, string(raw), nil
}

// PromoteCard updates only the selected active card's frontmatter.
func (v *Vault) PromoteCard(cardID string, targetMaturity CardMaturity, now time.Time) (*Card, error) {
	switch targetMaturity {
	case MaturityConfirmed, MaturityImplemented, MaturityVerified:
	default:
		return nil, fmt.Errorf("invalid promotion target %q", targetMaturity)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.lockProcess(); err != nil {
		return nil, err
	}
	defer v.unlockProcess()
	card, raw, err := v.cardForUpdateLocked(cardID)
	if err != nil {
		return nil, err
	}
	if card.Status != StatusActive {
		return nil, errors.New("cannot promote a superseded card")
	}
	if maturityRank(targetMaturity) < maturityRank(card.Maturity) {
		return nil, errors.New("cannot downgrade card maturity")
	}
	if now.IsZero() {
		now = time.Now()
	}
	updated := now.UTC().Format(time.RFC3339)
	md, _ := ingest.Redact(editedMarkdown(raw, "maturity", string(targetMaturity), updated))
	if err := writeFileAtomic(card.FilePath, []byte(md), 0600); err != nil {
		return nil, err
	}
	if _, err := v.syncProjectsNoFlock(card.Project); err != nil {
		return nil, err
	}
	result := ParseCardMarkdown(md, cardID, card.Project)
	result.Project, result.FilePath, result.LastAction = card.Project, card.FilePath, "promoted"
	return result, nil
}

// MoveCard relocates one active card by exact ID while preserving manual edits.
func (v *Vault) MoveCard(cardID, targetProject string, now time.Time) (*Card, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.lockProcess(); err != nil {
		return nil, err
	}
	defer v.unlockProcess()

	card, raw, err := v.cardForUpdateLocked(cardID)
	if err != nil {
		return nil, err
	}
	if card.Status != StatusActive {
		return nil, errors.New("cannot move a superseded card")
	}
	if isProfileTopic(card.TopicKey) {
		return nil, errors.New("cannot move a profile card")
	}
	target := SanitizeProjectSlug(targetProject)
	if target != strings.ToLower(strings.TrimSpace(targetProject)) {
		return nil, errors.New("invalid target project")
	}
	if target == card.Project {
		return nil, errors.New("card is already in the target project")
	}

	// safeJoinLocked verifies existing source files. For a new destination,
	// create one directory at a time and reject symlinks at every level.
	base := v.projectBaseDir(target)
	dir := filepath.Join(base, "cards")
	for _, path := range []string{filepath.Dir(base), base, dir} {
		if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
			return nil, err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, ErrAccessDenied
		}
	}
	dest := filepath.Join(dir, filepath.Base(card.FilePath))
	if _, err := os.Lstat(dest); err == nil {
		return nil, os.ErrExist
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	// Detect a manually added duplicate ID under a different filename first.
	if _, err := v.syncProjectsNoFlock(target); err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	md, _ := ingest.Redact(editedMarkdown(raw, "project", target, now.UTC().Format(time.RFC3339)))
	if err := writeFileAtomic(dest, []byte(md), 0600); err != nil {
		return nil, err
	}
	if err := os.Remove(card.FilePath); err != nil {
		return nil, errors.Join(err, os.Remove(dest))
	}
	_, postTouched, rebuild, err := v.syncDBNoFlock(false, card.Project, target)
	if err != nil {
		if restoreErr := writeFileAtomic(card.FilePath, []byte(raw), 0600); restoreErr == nil {
			_ = os.Remove(dest)
		}
		return nil, err
	}
	if err := v.writeTouchedIndexesLocked(postTouched, rebuild); err != nil {
		return nil, err
	}
	result := ParseCardMarkdown(md, cardID, target)
	result.FilePath, result.LastAction = dest, "moved"
	return result, nil
}

// FixSelfSupersededLinks clears self-references in active and archived cards.
// An empty project includes all projects.
func (v *Vault) FixSelfSupersededLinks(project string, now time.Time) (fixed []string, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.lockProcess(); err != nil {
		return nil, err
	}
	defer v.unlockProcess()

	if strings.TrimSpace(project) == "" {
		_, err = v.syncNoFlock()
	} else {
		_, err = v.syncProjectsNoFlock(project)
	}
	if err != nil {
		return nil, err
	}
	cards, err := v.listCardsLocked(project, false)
	if err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	updated := now.UTC().Format(time.RFC3339)
	var touched []string
	// Reconcile completed writes even if a later card cannot be repaired.
	defer func() {
		if len(touched) > 0 {
			_, syncErr := v.syncProjectsNoFlock(touched...)
			err = errors.Join(err, syncErr)
		}
	}()
	for _, c := range cards {
		if c.ID == "" || (c.Supersedes != c.ID && c.SupersededBy != c.ID) {
			continue
		}
		rel, err := filepath.Rel(v.root, c.FilePath)
		if err != nil {
			return fixed, err
		}
		path, err := v.safeJoinLocked(rel)
		if err != nil {
			return fixed, err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return fixed, err
		}
		fallback := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		card := ParseCardMarkdown(string(raw), fallback, c.Project)
		if card.ID != c.ID || (card.Supersedes != c.ID && card.SupersededBy != c.ID) {
			return fixed, ErrNotFound
		}
		md := string(raw)
		if card.Supersedes == c.ID {
			md = editedMarkdown(md, "supersedes", "", updated)
		}
		if card.SupersededBy == c.ID {
			md = editedMarkdown(md, "superseded_by", "", updated)
		}
		md, _ = ingest.Redact(md)
		if err := writeFileAtomic(path, []byte(md), 0600); err != nil {
			return fixed, err
		}
		fixed = append(fixed, c.ID)
		touched = append(touched, c.Project)
	}
	sort.Strings(fixed)
	return fixed, nil
}

// QuarantineCard moves the Markdown outside the indexed directories without
// overwriting an earlier quarantine or breaking an active history reference.
func (v *Vault) QuarantineCard(cardID string, now time.Time) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.lockProcess(); err != nil {
		return "", err
	}
	defer v.unlockProcess()
	card, raw, err := v.cardForUpdateLocked(cardID)
	if err != nil {
		return "", err
	}
	var ref string
	err = v.db.QueryRow(`SELECT id FROM cards WHERE status='active' AND id<>? AND supersedes=? LIMIT 1`, cardID, cardID).Scan(&ref)
	if err == nil {
		return "", fmt.Errorf("card is referenced by active card %s via supersedes", ref)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	dir := filepath.Join(v.projectBaseDir(card.Project), "quarantine")
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", ErrAccessDenied
	}
	if now.IsZero() {
		now = time.Now()
	}
	dest := filepath.Join(dir, now.UTC().Format("20060102T150405.000000000Z-")+filepath.Base(card.FilePath))
	if _, err := os.Lstat(dest); err == nil {
		return "", os.ErrExist
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if clean, hits := ingest.Redact(raw); hits > 0 {
		if err := writeFileAtomic(dest, []byte(clean), 0600); err != nil {
			return "", err
		}
		if err := os.Remove(card.FilePath); err != nil {
			return dest, err
		}
	} else if err := os.Rename(card.FilePath, dest); err != nil {
		return "", err
	}
	_, err = v.syncProjectsNoFlock(card.Project)
	return dest, err
}

func normalizeTitleForMatch(title string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsPunct(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, strings.TrimSpace(title))
}

func isProfileTopic(topicKey string) bool {
	return topicKey == "profile" || strings.HasPrefix(topicKey, "profile/")
}

func isNearDuplicateTitle(normA, normB string) bool {
	return nearDuplicateTitleScore(normA, normB) > 0
}

// nearDuplicateTitleScore averages Jaccard and normalized LCS for qualifying pairs.
func nearDuplicateTitleScore(normA, normB string) float64 {
	a, b := []rune(normA), []rune(normB)
	if len(a) < 8 || len(b) < 8 {
		return 0
	}
	isNumeral := func(r rune) bool {
		if unicode.IsDigit(r) {
			return true
		}
		switch r {
		case '零', '〇', '一', '二', '两', '三', '四', '五', '六', '七', '八', '九', '十', '百', '千', '万', '亿':
			return true
		}
		return false
	}
	numeralRuns := func(title string) string {
		return strings.Join(strings.FieldsFunc(title, func(r rune) bool {
			return !isNumeral(r)
		}), " ")
	}
	if numeralRuns(normA) != numeralRuns(normB) {
		return 0
	}

	bigrams := func(title []rune) map[[2]rune]struct{} {
		pairs := make(map[[2]rune]struct{}, len(title)-1)
		for i := 1; i < len(title); i++ {
			pairs[[2]rune{title[i-1], title[i]}] = struct{}{}
		}
		return pairs
	}
	pairsA, pairsB := bigrams(a), bigrams(b)
	common := 0
	for pair := range pairsA {
		if _, ok := pairsB[pair]; ok {
			common++
		}
	}
	jaccard := float64(common) / float64(len(pairsA)+len(pairsB)-common)
	if jaccard < 0.54 {
		return 0
	}

	row := make([]int, len(b)+1)
	for _, ra := range a {
		diagonal := 0
		for j, rb := range b {
			above := row[j+1]
			if ra == rb {
				row[j+1] = diagonal + 1
			} else {
				row[j+1] = max(above, row[j])
			}
			diagonal = above
		}
	}
	lcs := float64(row[len(b)]) / float64(max(len(a), len(b)))
	if lcs < 0.72 {
		return 0
	}
	return (jaccard + lcs) / 2
}

// Keep numeric boundaries and polarity/negation tokens before stripping punctuation.
var cardNumberPattern = regexp.MustCompile(`[+−-]?\p{Nd}+(?:[.,]\p{Nd}+)*|[零〇一二两三四五六七八九十百千万亿]+`)
var cardPolarityPattern = regexp.MustCompile(`(?i)[不没无非禁别勿未否]|\b(?:not|no|never|cannot|can't|don't|doesn't|didn't|won't|disable|disabled|without|forbid|forbidden|prohibit|prohibited)\b`)

func sameCardText(incoming, existing string, allowSimilar bool) bool {
	if !slices.Equal(cardNumberPattern.FindAllString(incoming, -1), cardNumberPattern.FindAllString(existing, -1)) {
		return false
	}
	if !slices.Equal(cardPolarityPattern.FindAllString(strings.ToLower(incoming), -1), cardPolarityPattern.FindAllString(strings.ToLower(existing), -1)) {
		return false
	}
	a, b := normalizeTitleForMatch(incoming), normalizeTitleForMatch(existing)
	if a == b {
		return true
	}
	if !allowSimilar {
		return false
	}
	lenA, lenB := utf8.RuneCountInString(a), utf8.RuneCountInString(b)
	return (max(lenA, lenB)-min(lenA, lenB))*100 <= max(lenA, lenB)*15 &&
		nearDuplicateTitleScore(a, b) >= 0.88
}

func hasNewCardDetail(incoming, existing string) bool {
	return strings.TrimSpace(incoming) != "" && !sameCardText(incoming, existing, false)
}

// UpsertCard prefers an explicit active supersede target in the same project.
// Otherwise it matches an active card by project and topic key, then by
// exact or near-duplicate normalized title with the same type. It refines a
// match in place or archives it and creates a successor, depending on supersede.
func (v *Vault) UpsertCard(in Card, supersede bool, now time.Time) (*Card, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.lockProcess(); err != nil {
		return nil, err
	}
	defer v.unlockProcess()

	if now.IsZero() {
		now = time.Now().UTC()
	}
	in.Project = SanitizeProjectSlug(in.Project)
	in.Type = NormalizeCardType(string(in.Type))
	in.TopicKey = NormalizeTopicKey(in.TopicKey)
	if in.TopicKey == "general" && strings.TrimSpace(in.Title) != "" {
		in.TopicKey = NormalizeTopicKey(string(in.Type) + "/" + in.Title)
	}
	in.Maturity = NormalizeMaturity(string(in.Maturity))
	in.Status = StatusActive
	in.UpdatedAt = now.UTC().Format(time.RFC3339)
	if in.ValidFrom == "" {
		in.ValidFrom = now.UTC().Format("2006-01-02")
	}

	baseDir := v.projectBaseDir(in.Project)
	cardsDir := filepath.Join(baseDir, "cards")
	archDir := filepath.Join(baseDir, "archive")
	if err := os.MkdirAll(cardsDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(archDir, 0o700); err != nil {
		return nil, err
	}

	// Reconcile the target project's DB index BEFORE mutating any Markdown files on disk
	// so manual edits are reflected in matching/dedup and pre-existing ID conflicts fail
	// cleanly without leaving orphan files or prematurely archived cards.
	preChanged, preTouched, preRebuild, err := v.syncDBNoFlock(false, in.Project)
	if err != nil {
		return nil, err
	}
	flushedPreIndex := false
	defer func() {
		if preChanged > 0 && !flushedPreIndex {
			_ = v.writeTouchedIndexesLocked(preTouched, false)
		}
	}()

	var existID, existRel, oldAbs string
	targetID := strings.TrimSpace(in.TargetSupersedeID)
	in.TargetSupersedeID = ""
	err = sql.ErrNoRows
	if supersede && targetID != "" && !isProfileTopic(in.TopicKey) {
		err = v.db.QueryRow(`SELECT id, rel_path FROM cards
			WHERE project = ? AND id = ? AND status = 'active'
			AND topic_key <> 'profile' AND topic_key NOT LIKE 'profile/%'`,
			in.Project, targetID).Scan(&existID, &existRel)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = v.db.QueryRow(`SELECT id, rel_path FROM cards WHERE project = ? AND topic_key = ? AND status = 'active' LIMIT 1`,
			in.Project, in.TopicKey).Scan(&existID, &existRel)
	}
	switch {
	case err == nil:
		oldAbs = filepath.Join(v.root, filepath.FromSlash(existRel))
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	default:
		title := normalizeTitleForMatch(in.Title)
		if utf8.RuneCountInString(title) >= 4 && !isProfileTopic(in.TopicKey) {
			cards, err := v.activeCardsLocked(in.Project)
			if err != nil {
				return nil, err
			}
			var best Card
			bestScore := 0.0
			for _, card := range cards {
				if card.Type != in.Type || isProfileTopic(card.TopicKey) {
					continue
				}
				candidate := normalizeTitleForMatch(card.Title)
				if candidate == title {
					best = card
					break
				}
				// Candidates are ordered newest first, so equal scores keep the first.
				if score := nearDuplicateTitleScore(title, candidate); score > bestScore {
					best, bestScore = card, score
				}
			}
			if best.ID != "" {
				existID, oldAbs, in.TopicKey = best.ID, best.FilePath, best.TopicKey
			}
		}
	}
	hasExisting := oldAbs != ""

	if hasExisting && !supersede {
		oldRaw, readErr := os.ReadFile(oldAbs)
		if readErr == nil {
			oldCard := ParseCardMarkdown(string(oldRaw), existID, in.Project)
			if oldCard.Type == in.Type && maturityRank(in.Maturity) <= maturityRank(oldCard.Maturity) &&
				(!HasPinnedTag(in.Tags) || oldCard.Pinned) &&
				sameCardText(in.Title, oldCard.Title, true) && sameCardText(in.Conclusion, oldCard.Conclusion, true) &&
				!hasNewCardDetail(in.Reason, oldCard.Reason) && !hasNewCardDetail(in.Excluded, oldCard.Excluded) &&
				(strings.TrimSpace(in.ExtraBody) == "" || strings.TrimSpace(in.ExtraBody) == oldCard.ExtraBody) {
				flushedPreIndex = true
				if err := v.writeTouchedIndexesLocked(preTouched, preRebuild); err != nil {
					return nil, err
				}
				oldCard.FilePath = oldAbs
				oldCard.LastAction = "unchanged"
				return oldCard, nil
			}
			in.ID = oldCard.ID
			if oldCard.ValidFrom != "" {
				in.ValidFrom = oldCard.ValidFrom
			}
			in.Supersedes = oldCard.Supersedes
			in.Tags = mergeStrings(oldCard.Tags, in.Tags)
			in.Sources = mergeStrings(oldCard.Sources, in.Sources)
			if maturityRank(oldCard.Maturity) > maturityRank(in.Maturity) {
				in.Maturity = oldCard.Maturity
			}
			if strings.TrimSpace(in.Excluded) == "" {
				in.Excluded = oldCard.Excluded
			}
			if strings.TrimSpace(in.Quote) == "" {
				in.Quote = oldCard.Quote
			}
			// Preserve human-added custom Markdown sections/notes across refine updates!
			if strings.TrimSpace(in.ExtraBody) == "" {
				in.ExtraBody = oldCard.ExtraBody
			} else if strings.TrimSpace(oldCard.ExtraBody) != "" && !strings.Contains(in.ExtraBody, oldCard.ExtraBody) {
				in.ExtraBody = oldCard.ExtraBody + "\n\n" + in.ExtraBody
			}
		} else {
			in.ID = existID
		}
		md, _ := ingest.Redact(FormatCardMarkdown(&in))
		in.RawBody = ParseCardMarkdown(md, in.ID, in.Project).RawBody
		targetAbs := oldAbs
		if err := writeFileAtomic(targetAbs, []byte(md), 0o600); err != nil {
			return nil, err
		}
		_, postTouched, rebuild, err := v.syncDBNoFlock(false, in.Project)
		if err != nil {
			if readErr == nil {
				_ = writeFileAtomic(targetAbs, oldRaw, 0o600)
			}
			return nil, err
		}
		for proj, ch := range preTouched {
			postTouched[proj] = postTouched[proj] || ch
		}
		flushedPreIndex = true
		if err := v.writeTouchedIndexesLocked(postTouched, rebuild); err != nil {
			return nil, err
		}
		in.FilePath = targetAbs
		in.LastAction = "refined"
		return &in, nil
	}

	// IDs are global. Detect collisions before archiving or writing files.
	// Multiple items from the same session may share an event timestamp.
	generateID := in.ID == "" || in.ID == existID
	for stamp := now; ; stamp = stamp.Add(time.Nanosecond) {
		if generateID {
			in.ID = GenerateCardID(in.Type, in.Project, in.TopicKey, stamp)
		}
		var taken bool
		if err := v.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM cards WHERE id=?)`, in.ID).Scan(&taken); err != nil {
			return nil, err
		}
		if !taken {
			break
		}
		if !generateID {
			return nil, errors.New("card ID already in use")
		}
	}

	action := "created"
	var archivedOldRaw []byte
	var archivedPath string
	if hasExisting && supersede {
		action = "superseded"
		oldRaw, err := os.ReadFile(oldAbs)
		if err != nil {
			return nil, err
		}
		oldCard := ParseCardMarkdown(string(oldRaw), existID, in.Project)
		if oldCard.ID != existID || oldCard.Status != StatusActive || (isProfileTopic(oldCard.TopicKey) && !isProfileTopic(in.TopicKey)) {
			return nil, ErrNotFound
		}
		oldCard.Status = StatusSuperseded
		oldCard.SupersededBy = in.ID
		oldCard.ValidUntil = now.UTC().Format("2006-01-02")
		oldCard.UpdatedAt = now.UTC().Format(time.RFC3339)
		// Keep original RawBody untouched so zero historical nuance is lost!
		oldCard.Conclusion = ""
		archMD, _ := ingest.Redact(FormatCardMarkdown(oldCard))
		archPath := filepath.Join(archDir, filepath.Base(oldAbs))
		if err := writeFileAtomic(archPath, []byte(archMD), 0o600); err != nil {
			return nil, err
		}
		if err := os.Remove(oldAbs); err != nil {
			_ = os.Remove(archPath)
			return nil, err
		}
		archivedOldRaw = oldRaw
		archivedPath = archPath
		in.Supersedes = existID
	}

	md, _ := ingest.Redact(FormatCardMarkdown(&in))
	in.RawBody = ParseCardMarkdown(md, in.ID, in.Project).RawBody
	targetAbs := filepath.Join(cardsDir, SafeFilename(in.ID, in.TopicKey))
	if err := writeFileAtomic(targetAbs, []byte(md), 0o600); err != nil {
		if archivedPath != "" {
			if restoreErr := writeFileAtomic(oldAbs, archivedOldRaw, 0o600); restoreErr == nil {
				_ = os.Remove(archivedPath)
			}
		}
		return nil, err
	}
	_, postTouched, rebuild, err := v.syncDBNoFlock(false, in.Project)
	if err != nil {
		_ = os.Remove(targetAbs)
		if archivedPath != "" {
			if restoreErr := writeFileAtomic(oldAbs, archivedOldRaw, 0o600); restoreErr == nil {
				_ = os.Remove(archivedPath)
			}
		}
		return nil, err
	}
	for proj, ch := range preTouched {
		postTouched[proj] = postTouched[proj] || ch
	}
	flushedPreIndex = true
	if err := v.writeTouchedIndexesLocked(postTouched, rebuild); err != nil {
		return nil, err
	}
	in.FilePath = targetAbs
	in.LastAction = action
	return &in, nil
}

// writeProjectIndexLocked generates a compact `< 500 token` L1 INDEX.md for a project.
func (v *Vault) writeProjectIndexLocked(project string) error {
	cards, err := v.activeCardsLocked(project)
	if err != nil {
		return err
	}
	baseDir := v.projectBaseDir(project)
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return err
	}
	indexPath := filepath.Join(baseDir, "INDEX.md")

	const budget = 1450
	name, _ := ingest.Redact(project)
	header := fmt.Sprintf("# %s 知识索引 (自动维护，调用 memory_read 查看完整依据)\n\n", truncateRunes(name, 255))

	sort.Slice(cards, func(i, j int) bool {
		a, b := cards[i], cards[j]
		if a.Pinned != b.Pinned {
			return a.Pinned
		}
		if maturityRank(a.Maturity) != maturityRank(b.Maturity) {
			return maturityRank(a.Maturity) > maturityRank(b.Maturity)
		}
		if a.UpdatedAt != b.UpdatedAt {
			return a.UpdatedAt > b.UpdatedAt
		}
		return a.ID < b.ID
	})
	var redlines, others []Card
	for _, c := range cards {
		if (c.Type == TypeCorrection || c.Type == TypeRule) && len(redlines) < 6 {
			redlines = append(redlines, c)
		} else {
			others = append(others, c)
		}
	}
	ordered := append(redlines, others...)
	var lines []string
	used := utf8.RuneCountInString(header)
	for i, c := range ordered {
		title, _ := ingest.Redact(c.Title)
		var line string
		if i < len(redlines) {
			if i == 0 {
				line = "## 核心红线与纠正\n"
			}
			summary, _ := ingest.Redact(c.Conclusion)
			line += fmt.Sprintf("- [%s] %s：%s\n", c.ID, truncateRunes(title, 28), truncateRunes(summary, 55))
		} else {
			if i == len(redlines) {
				line = "## 活跃知识卡路标\n"
			}
			line += fmt.Sprintf("- [%s] (%s/%s) %s\n", c.ID, c.Type, c.Maturity, truncateRunes(title, 42))
		}
		line, _ = ingest.Redact(line)
		size := utf8.RuneCountInString(line)
		if used+size > budget {
			break
		}
		lines = append(lines, line)
		used += size
	}

	var footer string
	switch {
	case len(cards) == 0:
		footer = "## 活跃知识卡路标\n- (暂无已提炼卡片)\n"
	case len(others) == 0 && len(lines) == len(cards):
		footer = "\n## 活跃知识卡路标\n- 详见上方核心红线；更多历史通过 `memory_search` 检索\n"
		if used+utf8.RuneCountInString(footer) > budget {
			footer = ""
		}
	}

	// Make room for the entire footer. Each displaced card also belongs in
	// its topic counts, including redlines with unusually long manual IDs.
	for len(lines) < len(ordered) {
		hidden := ordered[len(lines):]
		footer = fmt.Sprintf("- …其余 %d 张卡请通过 `memory_search` 按关键词检索\n", len(hidden))
		if topics := summarizeCollapsedTopics(hidden, 8); topics != "" {
			footer = fmt.Sprintf("- …其余 %d 张卡覆盖主题：%s（涉及以上模块先调 `memory_search`）\n", len(hidden), topics)
		}
		footer, _ = ingest.Redact(footer)
		if used+utf8.RuneCountInString(footer) <= budget {
			break
		}
		last := len(lines) - 1
		used -= utf8.RuneCountInString(lines[last])
		lines = lines[:last]
	}

	if err := writeFileAtomic(indexPath, []byte(header+strings.Join(lines, "")+footer), 0o600); err != nil {
		return err
	}
	if project == "personal" {
		return v.writePersonalRedlinesLocked(baseDir, cards)
	}
	return nil
}

// writePersonalRedlinesLocked writes a compact cross-project redlines snapshot (~380 runes)
// so business-project MCP handshakes automatically surface pinned/confirmed personal rules.
func (v *Vault) writePersonalRedlinesLocked(baseDir string, sortedCards []Card) error {
	redPath := filepath.Join(baseDir, "REDLINES.md")
	const budget = 380
	const maxItems = 4
	header := "## 跨项目通用红线（personal）\n"
	used := utf8.RuneCountInString(header)
	var lines []string
	for _, c := range sortedCards {
		if len(lines) >= maxItems {
			break
		}
		if c.Type != TypeRule && c.Type != TypeCorrection {
			continue
		}
		if maturityRank(c.Maturity) < maturityRank(MaturityConfirmed) {
			continue
		}
		title, _ := ingest.Redact(c.Title)
		summary, _ := ingest.Redact(c.Conclusion)
		line := fmt.Sprintf("- [%s] %s：%s\n", c.ID, truncateRunes(title, 24), truncateRunes(summary, 42))
		line, _ = ingest.Redact(line)
		size := utf8.RuneCountInString(line)
		if used+size > budget {
			if len(lines) == 0 {
				line = truncateRunes(line, max(16, budget-used-1)) + "\n"
				lines = append(lines, line)
			}
			break
		}
		lines = append(lines, line)
		used += size
	}
	if len(lines) == 0 {
		if err := os.Remove(redPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return writeFileAtomic(redPath, []byte(header+strings.Join(lines, "")), 0o600)
}

func summarizeCollapsedTopics(hidden []Card, maxTopics int) string {
	if len(hidden) == 0 || maxTopics <= 0 {
		return ""
	}
	counts := make(map[string]int)
	for _, c := range hidden {
		if label := extractIndexTopic(c.TopicKey); label != "" {
			counts[label]++
		}
	}
	if len(counts) == 0 {
		return ""
	}
	type topicCount struct {
		name  string
		count int
	}
	items := make([]topicCount, 0, len(counts))
	for k, n := range counts {
		items = append(items, topicCount{name: k, count: n})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].count != items[j].count {
			return items[i].count > items[j].count
		}
		return items[i].name < items[j].name
	})
	if len(items) > maxTopics {
		items = items[:maxTopics]
	}
	var parts []string
	totalRunes := 0
	for _, it := range items {
		seg := fmt.Sprintf("%s(%d)", it.name, it.count)
		if totalRunes > 0 && totalRunes+len([]rune(seg))+1 > 140 {
			break
		}
		parts = append(parts, seg)
		totalRunes += len([]rune(seg)) + 1
	}
	return strings.Join(parts, "、")
}

func extractIndexTopic(rawTopicKey string) string {
	redacted, _ := ingest.Redact(rawTopicKey)
	norm := NormalizeTopicKey(redacted)
	if norm == "" {
		return ""
	}
	segs := strings.Split(norm, "/")
	seg0 := segs[0]
	if isGenericTopicSeg(seg0) {
		if len(segs) < 2 {
			return ""
		}
		seg1 := segs[1]
		if seg1 == "" || isGenericTopicSeg(seg1) || !isASCIIIdentifierSlug(seg1) {
			return ""
		}
		parts := strings.Split(seg1, "-")
		if len(parts) > 2 {
			seg1 = strings.Join(parts[:2], "-")
		}
		if len(seg1) > 18 {
			seg1 = seg1[:18]
		}
		seg1 = strings.TrimRight(seg1, "-_")
		if isGenericTopicSeg(seg1) {
			return ""
		}
		return seg1
	}
	if len([]rune(seg0)) > 20 {
		return string([]rune(seg0)[:20])
	}
	return seg0
}

func isGenericTopicSeg(seg string) bool {
	if seg == "" || strings.Contains(seg, "redacted") || looksLikeOpaqueSecretSeg(seg) {
		return true
	}
	switch seg {
	case "decision", "bugfix", "correction", "rule", "general", "other":
		return true
	default:
		return false
	}
}

func looksLikeOpaqueSecretSeg(seg string) bool {
	// Catch lowercased vendor key prefixes that survive NormalizeTopicKey (e.g. "aiza..." from "AIza...")
	for _, p := range []string{"aiza", "akia", "ghp_", "gho_", "ghu_", "ghs_", "sk-", "eyj"} {
		if strings.HasPrefix(seg, p) && len(seg) >= 12 {
			return true
		}
	}
	if len(seg) >= 24 && !strings.ContainsAny(seg, "-_") {
		hasLetter, hasDigit := false, false
		for _, r := range seg {
			if r >= 'a' && r <= 'z' {
				hasLetter = true
			} else if r >= '0' && r <= '9' {
				hasDigit = true
			}
		}
		if hasLetter && hasDigit {
			return true
		}
	}
	return false
}

func isASCIIIdentifierSlug(s string) bool {
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return s != ""
}

// Search executes an FTS5 BM25 search strictly restricted to `allowedProjects` (e.g. [cwdProject, "personal"]).
func (v *Vault) Search(allowedProjects []string, query string, limit int, includeArchived bool) (*SearchResponse, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if _, err := v.syncLocked(); err != nil {
		return nil, err
	}

	scope := sanitizeScope(allowedProjects)
	if len(scope) == 0 {
		return nil, ErrAccessDenied
	}
	if limit <= 0 {
		limit = 8
	}
	const maxHits = 25
	if limit > maxHits {
		limit = maxHits
	}

	resp := &SearchResponse{
		Scope: scope,
		Query: query,
	}

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(scope)), ",")
	var args []any

	ftsExpr := TokenizeQueryForFTS(query)
	if ftsExpr == "" {
		// Empty query: return most recently updated cards in scope
		statusClause := "AND status = 'active'"
		if includeArchived {
			statusClause = ""
		}
		sqlStr := fmt.Sprintf(`
SELECT id, project, topic_key, type, status, maturity, title, summary, updated_at, superseded_by
FROM cards
WHERE project IN (%s) %s
ORDER BY CASE WHEN project = ? THEN 0 ELSE 1 END, updated_at DESC
LIMIT ?`, placeholders, statusClause)
		for _, p := range scope {
			args = append(args, p)
		}
		args = append(args, scope[0], limit)
		rows, err := v.db.Query(sqlStr, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var h SearchHit
			var ct, st, mat string
			if err := rows.Scan(&h.ID, &h.Project, &h.TopicKey, &ct, &st, &mat, &h.Title, &h.Snippet, &h.UpdatedAt, &h.Superseded); err != nil {
				return nil, err
			}
			h.Type = CardType(ct)
			h.Status = CardStatus(st)
			h.Maturity = CardMaturity(mat)
			resp.Hits = append(resp.Hits, h)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	} else {
		statusClause := "AND c.status = 'active'"
		if includeArchived {
			statusClause = ""
		}
		sqlStr := fmt.Sprintf(`
WITH matches AS MATERIALIZED (
 SELECT c.id, ch.chunk_id, bm25(chunks_fts, 3.0, 1.0) AS rank_score
 FROM chunks_fts
 JOIN chunks ch ON ch.chunk_id = chunks_fts.rowid
 JOIN cards c ON c.id = ch.card_id
 WHERE chunks_fts MATCH ? AND c.project IN (%s) %s
), ranked AS (
 SELECT *, ROW_NUMBER() OVER (PARTITION BY id ORDER BY rank_score ASC, chunk_id ASC) AS rn
 FROM matches
)
SELECT c.id, c.project, c.topic_key, c.type, c.status, c.maturity, c.title,
       ch.heading, ch.content, c.updated_at, c.superseded_by, r.rank_score
FROM ranked r
JOIN cards c ON c.id = r.id
JOIN chunks ch ON ch.chunk_id = r.chunk_id
WHERE r.rn = 1
ORDER BY r.rank_score ASC, CASE WHEN c.project = ? THEN 0 ELSE 1 END, c.updated_at DESC, c.id ASC
LIMIT ?`, placeholders, statusClause)
		args = append(args, ftsExpr)
		for _, p := range scope {
			args = append(args, p)
		}
		// Rerank a bounded set of distinct cards even for a one-hit request.
		args = append(args, scope[0], maxHits)

		rows, err := v.db.Query(sqlStr, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		phrase := strings.ToLower(singleLine(query))
		for rows.Next() {
			var h SearchHit
			var ct, st, mat, content string
			var rawRank float64
			if err := rows.Scan(&h.ID, &h.Project, &h.TopicKey, &ct, &st, &mat, &h.Title,
				&h.Heading, &content, &h.UpdatedAt, &h.Superseded, &rawRank); err != nil {
				return nil, err
			}
			h.Type = CardType(ct)
			h.Status = CardStatus(st)
			h.Maturity = CardMaturity(mat)
			h.Snippet = truncateRunes(singleLine(content), 130)
			h.Score = -rawRank
			switch {
			case strings.EqualFold(h.ID, phrase), strings.EqualFold(h.Title, phrase):
				h.Score *= 3
			case strings.Contains(strings.ToLower(h.Title), phrase), strings.Contains(strings.ToLower(h.TopicKey), phrase):
				h.Score *= 2
			case strings.Contains(strings.ToLower(h.Heading), phrase), strings.Contains(strings.ToLower(singleLine(content)), phrase):
				h.Score *= 1.5
			}
			resp.Hits = append(resp.Hits, h)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		sort.SliceStable(resp.Hits, func(i, j int) bool { return resp.Hits[i].Score > resp.Hits[j].Score })
		if len(resp.Hits) > limit {
			resp.Hits = resp.Hits[:limit]
		}
	}

	// Attach up to 3 latest recent briefs from primary scoped project to prevent lag blind spots
	resp.RecentActivity = v.readRecentBriefsLocked(scope[0], 3)
	return resp, nil
}

// ReadCard returns L3 full Markdown content strictly scoped to `allowedProjects`.
func (v *Vault) ReadCard(allowedProjects []string, cardID string, includeHistory bool) (*ReadResult, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if _, err := v.syncLocked(); err != nil {
		return nil, err
	}

	return v.readCardLocked(allowedProjects, cardID, includeHistory)
}

// ReadCardByID is for the local administrator CLI and UI only. MCP callers
// must use ReadCard with their explicit project scope.
func (v *Vault) ReadCardByID(cardID string, includeHistory bool) (*ReadResult, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	cardID = strings.TrimSpace(cardID)
	if cardID == "" {
		return nil, ErrNotFound
	}
	if _, err := v.syncLocked(); err != nil {
		return nil, err
	}
	var project string
	err := v.db.QueryRow(`SELECT project FROM cards WHERE id=?`, cardID).Scan(&project)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	res, err := v.readCardLocked([]string{project}, cardID, includeHistory)
	if err != nil {
		return nil, err
	}
	res.redact()
	return res, nil
}

func (res *ReadResult) redact() {
	res.ID, _ = ingest.Redact(res.ID)
	res.Project, _ = ingest.Redact(res.Project)
	res.FilePath, _ = ingest.Redact(res.FilePath)
	res.Markdown, _ = ingest.Redact(res.Markdown)
	for i, md := range res.History {
		res.History[i], _ = ingest.Redact(md)
	}
}

func (v *Vault) readCardLocked(allowedProjects []string, cardID string, includeHistory bool) (*ReadResult, error) {
	scope := sanitizeScope(allowedProjects)
	if len(scope) == 0 {
		return nil, ErrAccessDenied
	}
	cardID = strings.TrimSpace(cardID)
	if cardID == "" {
		return nil, ErrNotFound
	}

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(scope)), ",")
	var args []any
	args = append(args, cardID)
	for _, p := range scope {
		args = append(args, p)
	}

	var project, status, relPath, supersedes string
	err := v.db.QueryRow(fmt.Sprintf(`
SELECT project, status, rel_path, supersedes
FROM cards
WHERE id = ? AND project IN (%s)`, placeholders), args...).Scan(&project, &status, &relPath, &supersedes)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	absPath, err := v.safeJoinLocked(relPath)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return nil, err
	}

	res := &ReadResult{
		ID:       cardID,
		Project:  project,
		Status:   status,
		FilePath: absPath,
		Markdown: string(raw),
	}

	// Traverse `supersedes` chain within same project if includeHistory is true
	if includeHistory && supersedes != "" {
		visited := map[string]bool{cardID: true}
		cur := supersedes
		for cur != "" && !visited[cur] && len(res.History) < 10 {
			visited[cur] = true
			var prevRel, prevSup string
			qErr := v.db.QueryRow(`SELECT rel_path, supersedes FROM cards WHERE id = ? AND project = ?`,
				cur, project).Scan(&prevRel, &prevSup)
			if qErr != nil {
				break
			}
			prevAbs, pErr := v.safeJoinLocked(prevRel)
			if pErr != nil {
				break
			}
			if prevRaw, rErr := os.ReadFile(prevAbs); rErr == nil {
				res.History = append(res.History, string(prevRaw))
			}
			cur = prevSup
		}
	}
	return res, nil
}

func (v *Vault) safeJoinLocked(relPath string) (string, error) {
	abs := filepath.Clean(filepath.Join(v.root, filepath.FromSlash(relPath)))
	rel, err := filepath.Rel(v.root, abs)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", ErrAccessDenied
	}
	st, err := os.Lstat(abs)
	if err != nil {
		return "", err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return "", ErrAccessDenied
	}
	realRoot, err := filepath.EvalSymlinks(v.root)
	if err != nil {
		return "", ErrAccessDenied
	}
	realAbs, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", ErrAccessDenied
	}
	realRel, err := filepath.Rel(realRoot, realAbs)
	if err != nil || strings.HasPrefix(realRel, "..") {
		return "", ErrAccessDenied
	}
	return realAbs, nil
}

// AppendRecentBrief records a 1-line recent activity item (capped to last 15 lines) to bridge extraction lag.
func (v *Vault) AppendRecentBrief(project string, brief RecentBrief) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.lockProcess(); err != nil {
		return err
	}
	defer v.unlockProcess()

	project = SanitizeProjectSlug(project)
	baseDir := v.projectBaseDir(project)
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return err
	}
	p := filepath.Join(baseDir, "recent.jsonl")
	existing := v.readRecentBriefsLocked(project, 20)
	// Deduplicate by session_id + summary
	var filtered []RecentBrief
	for _, e := range existing {
		if e.SessionID == brief.SessionID && e.Summary == brief.Summary {
			continue
		}
		filtered = append(filtered, e)
	}
	filtered = append(filtered, brief)
	if len(filtered) > 15 {
		filtered = filtered[len(filtered)-15:]
	}
	var b strings.Builder
	for _, item := range filtered {
		line, err := json.Marshal(item)
		if err == nil {
			b.Write(line)
			b.WriteByte('\n')
		}
	}
	return writeFileAtomic(p, []byte(b.String()), 0o600)
}

func (v *Vault) readRecentBriefsLocked(project string, limit int) []RecentBrief {
	p := filepath.Join(v.projectBaseDir(SanitizeProjectSlug(project)), "recent.jsonl")
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer f.Close()

	var all []RecentBrief
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var item RecentBrief
		if json.Unmarshal(sc.Bytes(), &item) == nil && item.Summary != "" {
			all = append(all, item)
		}
	}
	if len(all) > limit {
		all = all[len(all)-limit:]
	}
	// Newest first
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
		all[i], all[j] = all[j], all[i]
	}
	return all
}

// IsSessionIngested checks if a transcript with the exact contentHash was already processed.
func (v *Vault) IsSessionIngested(sessionKey, contentHash string) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var oldHash string
	err := v.db.QueryRow(`SELECT content_hash FROM ingested_sessions WHERE session_key = ?`, sessionKey).Scan(&oldHash)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return oldHash == contentHash, nil
}

// LastSessionTurnCount returns the stored turn count, or zero for an unknown session.
func (v *Vault) LastSessionTurnCount(sessionKey string) (int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var count int
	err := v.db.QueryRow(`SELECT last_turn_count FROM ingested_sessions WHERE session_key = ?`, sessionKey).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return count, err
}

// MarkSessionIngested records a processed session in the idempotent backfill ledger.
func (v *Vault) MarkSessionIngested(sessionKey, source, project, filePath, contentHash string, cardsCreated int) error {
	return v.MarkSessionIngestedTurns(sessionKey, source, project, filePath, contentHash, cardsCreated, 0)
}

// MarkSessionIngestedTurns records a processed session and its turn count.
func (v *Vault) MarkSessionIngestedTurns(sessionKey, source, project, filePath, contentHash string, cardsCreated, lastTurnCount int) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.lockProcess(); err != nil {
		return err
	}
	defer v.unlockProcess()
	_, err := v.db.Exec(`
INSERT INTO ingested_sessions (session_key, source, project, file_path, content_hash, cards_created, last_turn_count, processed_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(session_key) DO UPDATE SET
	content_hash = excluded.content_hash,
	cards_created = cards_created + excluded.cards_created,
	last_turn_count = CASE WHEN excluded.last_turn_count > 0 THEN excluded.last_turn_count ELSE last_turn_count END,
	processed_at = excluded.processed_at`,
		sessionKey, source, SanitizeProjectSlug(project), filePath, contentHash, cardsCreated, lastTurnCount, time.Now().UTC().Format(time.RFC3339))
	return err
}

// LastSessionProcessedAt returns the last UTC timestamp when sessionKey was ingested.
func (v *Vault) LastSessionProcessedAt(sessionKey string) (time.Time, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var ts string
	if err := v.db.QueryRow(`SELECT processed_at FROM ingested_sessions WHERE session_key = ?`, sessionKey).Scan(&ts); err != nil {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(ts))
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

// FailedHook records the latest failed extraction for a session.
type FailedHook struct {
	SessionKey     string `json:"session_key"`
	Project        string `json:"project"`
	TranscriptPath string `json:"transcript_path"`
	CWDHint        string `json:"cwd_hint"`
	LastError      string `json:"last_error"`
	Attempts       int    `json:"attempts"`
	UpdatedAt      string `json:"updated_at"`
}

// RecordFailedHook increments the counter atomically across vault handles.
// Local filesystem paths (TranscriptPath/CWDHint) are preserved verbatim like
// ingested_sessions.file_path so `qmemory retry` can reopen them even when a
// workspace folder name resembles a key prefix (e.g. "sk-toolkit").
func (v *Vault) RecordFailedHook(fh FailedHook) error {
	fh.SessionKey, _ = ingest.Redact(fh.SessionKey)
	fh.Project, _ = ingest.Redact(fh.Project)
	fh.TranscriptPath = strings.TrimSpace(fh.TranscriptPath)
	fh.CWDHint = strings.TrimSpace(fh.CWDHint)
	fh.LastError, _ = ingest.Redact(fh.LastError)

	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.lockProcess(); err != nil {
		return err
	}
	defer v.unlockProcess()
	// Fixed-width UTC fractions preserve chronological order in SQLite TEXT.
	_, err := v.db.Exec(`
INSERT INTO failed_hooks (session_key, project, transcript_path, cwd_hint, last_error, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(session_key) DO UPDATE SET
	project = excluded.project,
	transcript_path = excluded.transcript_path,
	cwd_hint = excluded.cwd_hint,
	last_error = excluded.last_error,
	attempts = failed_hooks.attempts + 1,
	updated_at = excluded.updated_at`,
		fh.SessionKey, fh.Project, fh.TranscriptPath, fh.CWDHint, fh.LastError,
		time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z"))
	return err
}

// ListFailedHooks returns newest failures first. An empty project selects all
// projects, and a nonpositive limit returns all matching sessions.
func (v *Vault) ListFailedHooks(project string, limit int) ([]FailedHook, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	project, _ = ingest.Redact(project)
	if limit <= 0 {
		limit = -1
	}
	rows, err := v.db.Query(`
SELECT session_key, project, transcript_path, cwd_hint, last_error, attempts, updated_at
FROM failed_hooks WHERE ? = '' OR project = ?
ORDER BY updated_at DESC, session_key ASC LIMIT ?`, project, project, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hooks := []FailedHook{}
	for rows.Next() {
		var fh FailedHook
		if err := rows.Scan(&fh.SessionKey, &fh.Project, &fh.TranscriptPath, &fh.CWDHint, &fh.LastError, &fh.Attempts, &fh.UpdatedAt); err != nil {
			return nil, err
		}
		hooks = append(hooks, fh)
	}
	return hooks, rows.Err()
}

func (v *Vault) ClearFailedHook(sessionKey string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.lockProcess(); err != nil {
		return err
	}
	defer v.unlockProcess()
	sessionKey, _ = ingest.Redact(sessionKey)
	_, err := v.db.Exec(`DELETE FROM failed_hooks WHERE session_key = ?`, sessionKey)
	return err
}

func (v *Vault) CountFailedHooks() (int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.countFailedHooksLocked()
}

func (v *Vault) countFailedHooksLocked() (int, error) {
	var n int
	err := v.db.QueryRow(`SELECT COUNT(*) FROM failed_hooks`).Scan(&n)
	return n, err
}

// HealthReport summarizes vault hygiene findings for `qmemory report`.
type HealthReport struct {
	SyncedDrift     int           `json:"synced_drift"`
	StaleDiscussed  []Card        `json:"stale_discussed,omitempty"`
	DuplicateIDs    []string      `json:"duplicate_ids,omitempty"`
	DuplicateTitles []string      `json:"duplicate_titles,omitempty"`
	ActiveRules     []Card        `json:"active_rules,omitempty"`
	Projects        []ProjectStat `json:"projects,omitempty"`
	TotalSessions   int           `json:"total_sessions"`
	FailedHooks     int           `json:"failed_hooks"`
}

func (v *Vault) findDuplicateCardIDsLocked() ([]string, error) {
	found, _, err := v.collectDiskCardsLocked()
	if err != nil {
		return nil, err
	}
	type indexedMeta struct {
		id      string
		mtimeNS int64
		size    int64
	}
	indexedByRel := make(map[string]indexedMeta)
	rows, err := v.db.Query(`SELECT rel_path, id, mtime_ns, file_size FROM cards`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var rel string
		var m indexedMeta
		if err := rows.Scan(&rel, &m.id, &m.mtimeNS, &m.size); err != nil {
			_ = rows.Close()
			return nil, err
		}
		indexedByRel[rel] = m
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	byID := make(map[string][]string, len(found))
	for _, f := range found {
		var id string
		if m, ok := indexedByRel[f.relPath]; ok && m.mtimeNS == f.mtimeNS && m.size == f.size {
			id = m.id
		} else {
			raw, readErr := os.ReadFile(f.absPath)
			if readErr != nil {
				continue
			}
			fallbackID := strings.TrimSuffix(filepath.Base(f.absPath), filepath.Ext(f.absPath))
			clean, _ := ingest.Redact(string(raw))
			id = ParseCardMarkdown(clean, fallbackID, f.project).ID
		}
		if id != "" {
			byID[id] = append(byID[id], f.relPath)
		}
	}
	var out []string
	for id, paths := range byID {
		if len(paths) < 2 {
			continue
		}
		sort.Strings(paths)
		cleanID, _ := ingest.Redact(id)
		cleanPaths := make([]string, len(paths))
		for i, p := range paths {
			cleanPaths[i], _ = ingest.Redact(p)
		}
		out = append(out, fmt.Sprintf("%s (%s)", cleanID, strings.Join(cleanPaths, " vs ")))
	}
	sort.Strings(out)
	return out, nil
}

// HealthCheck syncs Markdown files and detects stale discussed cards, duplicate IDs, duplicate active titles, and active rules.
func (v *Vault) HealthCheck(staleDiscussedDays int, now time.Time) (*HealthReport, error) {
	if staleDiscussedDays <= 0 {
		staleDiscussedDays = 14
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	drift, err := v.syncLocked()
	if err != nil {
		return nil, err
	}

	rep := &HealthReport{SyncedDrift: drift}
	rep.DuplicateIDs, err = v.findDuplicateCardIDsLocked()
	if err != nil {
		return nil, err
	}
	rep.FailedHooks, err = v.countFailedHooksLocked()
	if err != nil {
		return nil, err
	}

	pRows, err := v.db.Query(`
SELECT project,
       SUM(CASE WHEN status = 'active' THEN 1 ELSE 0 END) AS active_cnt,
       SUM(CASE WHEN status != 'active' THEN 1 ELSE 0 END) AS sup_cnt
FROM cards
GROUP BY project
ORDER BY project ASC`)
	if err != nil {
		return nil, err
	}
	for pRows.Next() {
		var s ProjectStat
		if err := pRows.Scan(&s.Project, &s.Active, &s.Superseded); err != nil {
			_ = pRows.Close()
			return nil, err
		}
		rep.Projects = append(rep.Projects, s)
	}
	_ = pRows.Close()
	_ = v.db.QueryRow(`SELECT COUNT(*) FROM ingested_sessions`).Scan(&rep.TotalSessions)

	rows, err := v.db.Query(`
SELECT id, project, topic_key, type, maturity, title, updated_at, rel_path
FROM cards
WHERE status = 'active'
ORDER BY project ASC, updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cutoff := now.Add(-time.Duration(staleDiscussedDays) * 24 * time.Hour)
	titleCounts := make(map[string]int)
	titleLabels := make(map[string]string)
	type titleScope struct {
		project  string
		cardType CardType
	}
	nearTitles := make(map[titleScope]map[string]string)

	for rows.Next() {
		var c Card
		var ct, mat, rel string
		if err := rows.Scan(&c.ID, &c.Project, &c.TopicKey, &ct, &mat, &c.Title, &c.UpdatedAt, &rel); err != nil {
			return nil, err
		}
		c.Type = CardType(ct)
		c.Maturity = CardMaturity(mat)
		c.Status = StatusActive
		c.FilePath = filepath.Join(v.root, filepath.FromSlash(rel))

		if c.Maturity == MaturityDiscussed {
			if ts, pErr := time.Parse(time.RFC3339, strings.TrimSpace(c.UpdatedAt)); pErr == nil && ts.Before(cutoff) {
				rep.StaleDiscussed = append(rep.StaleDiscussed, c)
			}
		}
		if c.Type == TypeRule || c.Type == TypeCorrection {
			rep.ActiveRules = append(rep.ActiveRules, c)
		}
		norm := normalizeTitleForMatch(c.Title)
		if utf8.RuneCountInString(norm) >= 4 {
			k := c.Project + "|" + string(c.Type) + "|" + norm
			titleCounts[k]++
			titleLabels[k] = fmt.Sprintf("%s (%s): %s", c.Project, c.Type, c.Title)
		}
		if !isProfileTopic(c.TopicKey) && utf8.RuneCountInString(norm) >= 8 {
			scope := titleScope{c.Project, c.Type}
			if nearTitles[scope] == nil {
				nearTitles[scope] = make(map[string]string)
			}
			if _, seen := nearTitles[scope][norm]; !seen {
				nearTitles[scope][norm] = c.Title
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for k, n := range titleCounts {
		if n > 1 {
			rep.DuplicateTitles = append(rep.DuplicateTitles, fmt.Sprintf("%s (×%d)", titleLabels[k], n))
		}
	}
	for scope, titles := range nearTitles {
		for a, titleA := range titles {
			for b, titleB := range titles {
				if a < b && isNearDuplicateTitle(a, b) {
					rep.DuplicateTitles = append(rep.DuplicateTitles,
						fmt.Sprintf("%s (%s): %s ≈ %s", scope.project, scope.cardType, titleA, titleB))
				}
			}
		}
	}
	sort.Strings(rep.DuplicateTitles)
	return rep, nil
}

// ReadProjectIndexFast reads the atomic `<project>/INDEX.md` snapshot directly from disk
// without taking SQLite or flock locks so MCP `initialize` handshakes never block on background backfill.
func (v *Vault) ReadProjectIndexFast(project string) string {
	proj := SanitizeProjectSlug(project)
	idxPath := filepath.Join(v.projectBaseDir(proj), "INDEX.md")
	b, err := os.ReadFile(idxPath)
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(b))
	if strings.Contains(s, "(暂无已提炼卡片)") {
		return ""
	}
	return s
}

// ReadPersonalRedlinesFast reads the compact cross-project `personal/REDLINES.md` snapshot without locks.
func (v *Vault) ReadPersonalRedlinesFast() string {
	redPath := filepath.Join(v.projectBaseDir("personal"), "REDLINES.md")
	b, err := os.ReadFile(redPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// ReadProjectIndex returns the compact `<500 token` L1 INDEX.md content for `project`
// if the project currently has at least one active card (empty string otherwise).
func (v *Vault) ReadProjectIndex(project string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, err := v.syncLocked(); err != nil {
		return "", err
	}
	proj := SanitizeProjectSlug(project)
	var cnt int
	if err := v.db.QueryRow(`SELECT COUNT(*) FROM cards WHERE project = ? AND status = 'active'`, proj).Scan(&cnt); err != nil || cnt == 0 {
		return "", err
	}
	idxPath := filepath.Join(v.projectBaseDir(proj), "INDEX.md")
	b, err := os.ReadFile(idxPath)
	if os.IsNotExist(err) {
		if wErr := v.writeProjectIndexLocked(proj); wErr == nil {
			b, err = os.ReadFile(idxPath)
		}
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// Stats returns per-project active/superseded card counts and total ingested session count.
func (v *Vault) Stats() ([]ProjectStat, int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, err := v.syncLocked(); err != nil {
		return nil, 0, err
	}
	rows, err := v.db.Query(`
SELECT project,
       SUM(CASE WHEN status = 'active' THEN 1 ELSE 0 END) AS active_cnt,
       SUM(CASE WHEN status != 'active' THEN 1 ELSE 0 END) AS sup_cnt
FROM cards
GROUP BY project
ORDER BY project ASC`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var stats []ProjectStat
	for rows.Next() {
		var s ProjectStat
		if err := rows.Scan(&s.Project, &s.Active, &s.Superseded); err != nil {
			return nil, 0, err
		}
		stats = append(stats, s)
	}
	var sessions int
	_ = v.db.QueryRow(`SELECT COUNT(*) FROM ingested_sessions`).Scan(&sessions)
	return stats, sessions, nil
}

func sanitizeScope(projects []string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, p := range projects {
		s := SanitizeProjectSlug(p)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func mergeStrings(a, b []string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, list := range [][]string{a, b} {
		for _, s := range list {
			s = strings.TrimSpace(s)
			if s != "" && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	return out
}

func maturityRank(m CardMaturity) int {
	switch m {
	case MaturityVerified:
		return 4
	case MaturityImplemented:
		return 3
	case MaturityConfirmed:
		return 2
	default:
		return 1
	}
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-qmem-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
