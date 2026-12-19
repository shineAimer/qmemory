package store

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func testVaultAt(t *testing.T, dir string) *Vault {
	t.Helper()
	v, err := OpenVault(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v.Close() })
	return v
}

func seedStoreCard(t *testing.T, v *Vault, c Card, now time.Time) *Card {
	t.Helper()
	got, err := v.UpsertCard(c, false, now)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestSearchLimitCountsCards(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now()
	var body strings.Builder
	for i := range 10 {
		fmt.Fprintf(&body, "## part%d\nneedle\n", i)
	}
	seedStoreCard(t, v, Card{ID: "long", Project: "demo", TopicKey: "first", Title: "needle", RawBody: body.String()}, now)
	seedStoreCard(t, v, Card{ID: "short", Project: "demo", TopicKey: "second", Title: "其他", Conclusion: "needle and some other text for a lower score"}, now)
	got, err := v.Search([]string{"demo"}, "needle", 2, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Hits) != 2 || got.Hits[0].ID != "long" || got.Hits[1].ID != "short" {
		t.Fatalf("expected both cards, got %+v", got.Hits)
	}
}

func TestSearchJoinedIdentifiersAndErrorAliases(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	seedStoreCard(t, v, Card{Project: "demo", Title: "示例", Conclusion: "stored_card service-name HTTPClient etimeout unexpectedEOF 409"}, time.Now())
	for _, q := range []string{"storedcard", "servicename", "httpclient", "timeout", "timedout", "eof", "conflict"} {
		got, err := v.Search([]string{"demo"}, q, 1, false)
		if err != nil || len(got.Hits) != 1 {
			t.Errorf("%s: %+v err=%v", q, got, err)
		}
	}
}

func TestSearchExactPhraseBeforeLimit(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	now := time.Now()
	seedStoreCard(t, v, Card{ID: "aaa", Project: "demo", TopicKey: "one", Title: "示例", Conclusion: "alpha gamma beta"}, now)
	seedStoreCard(t, v, Card{ID: "bbb", Project: "demo", TopicKey: "two", Title: "参考", Conclusion: "alpha beta gamma"}, now)
	got, err := v.Search([]string{"demo"}, "Alpha beta", 1, false)
	if err != nil || len(got.Hits) != 1 || got.Hits[0].ID != "bbb" {
		t.Fatalf("phrase not promoted: %+v err=%v", got, err)
	}
}

func TestTokenizerMigrationAndTokenFrequency(t *testing.T) {
	dir := t.TempDir()
	v := testVaultAt(t, dir)
	seedStoreCard(t, v, Card{ID: "one", Project: "demo", Title: "示例", Conclusion: "stored_card storedCard STORED_CARD storedcard"}, time.Now())
	if err := v.MarkSessionIngested("sess", "local", "demo", "session", "hash", 1); err != nil {
		t.Fatal(err)
	}
	if err := v.RecordFailedHook(FailedHook{SessionKey: "retry", Project: "demo"}); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"open", "sync"} {
		// Keep the Markdown and mtime untouched, replacing just the old FTS schema.
		stmt := `DROP TABLE chunks_fts; CREATE VIRTUAL TABLE chunks_fts USING fts5(title_tokens,body_tokens);`
		if op == "open" {
			stmt += "DROP TABLE index_meta"
		} else {
			stmt += "UPDATE index_meta SET value='v1'"
		}
		if _, err := v.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
		if op == "open" {
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			v = testVaultAt(t, dir)
		} else if _, err := v.Sync(); err != nil {
			t.Fatal(err)
		}
		var version string
		if err := v.db.QueryRow("SELECT value FROM index_meta WHERE key='tokenizer_version'").Scan(&version); err != nil || version != tokenizerVersion {
			t.Fatalf("%s version=%s err=%v", op, version, err)
		}
		// Read the actual unicode61 postings before any Search could force a sync.
		if _, err := v.db.Exec(`CREATE VIRTUAL TABLE temp.vocab USING fts5vocab(main, chunks_fts,'row')`); err != nil {
			t.Fatal(err)
		}
		for _, term := range []string{"stored_card", "storedcard", "stored", "card"} {
			var count int
			if err := v.db.QueryRow("SELECT cnt FROM temp.vocab WHERE term=?", term).Scan(&count); err != nil || count != 1 {
				t.Fatalf("%s %s frequency=%d err=%v", op, term, count, err)
			}
		}
		if _, err := v.db.Exec("DROP TABLE temp.vocab"); err != nil {
			t.Fatal(err)
		}
		if ok, err := v.IsSessionIngested("sess", "hash"); err != nil || !ok {
			t.Fatalf("ledger lost on %s: %v", op, err)
		}
		if hooks, err := v.ListFailedHooks("demo", 10); err != nil || len(hooks) != 1 || hooks[0].SessionKey != "retry" {
			t.Fatalf("hooks lost on %s: %+v %v", op, hooks, err)
		}
	}
}

func TestTokenizerMigrationRollsBackAndRefreshesEmptyProject(t *testing.T) {
	v := testVaultAt(t, t.TempDir())
	card := seedStoreCard(t, v, Card{Project: "demo", Title: "stored_card"}, time.Now())
	if _, err := v.db.Exec(`UPDATE index_meta SET value='v1';
 CREATE TRIGGER fail_rebuild BEFORE INSERT ON cards BEGIN SELECT RAISE(ABORT,'blocked'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Sync(); err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected rebuild failure: %v", err)
	}
	var version string
	var count int
	if err := v.db.QueryRow(`SELECT value, (SELECT COUNT(*) FROM chunks_fts WHERE chunks_fts MATCH 'storedcard') FROM index_meta WHERE key='tokenizer_version'`).Scan(&version, &count); err != nil || version != "v1" || count != 1 {
		t.Fatalf("failed migration changed index: version=%s count=%d err=%v", version, count, err)
	}
	if _, err := v.db.Exec("DROP TRIGGER fail_rebuild"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(card.FilePath); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Sync(); err != nil {
		t.Fatal(err)
	}
	if idx := v.ReadProjectIndexFast("demo"); idx != "" {
		t.Fatalf("obsolete project snapshot: %s", idx)
	}
}
