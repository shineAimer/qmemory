package ui

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qmemory/internal/dashboard"
	"qmemory/internal/store"
	"qmemory/internal/telemetry"
)

func TestValidateListenAddr(t *testing.T) {
	for _, addr := range []string{"localhost:0", "127.0.0.1:8787", "[::1]:8080"} {
		if err := ValidateListenAddr(addr); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
	for _, addr := range []string{"", ":80", "0.0.0.0:8787", "[::]:80", "192.168.1.2:80", "localhost.example:80", "localhost", "localhost:65536", "127.0.0.1:http"} {
		if ValidateListenAddr(addr) == nil {
			t.Errorf("accepted %q", addr)
		}
	}
}

func newTestServer(t *testing.T) (*Server, *store.Vault) {
	t.Helper()
	v, err := store.OpenVault(filepath.Join(t.TempDir(), "vault"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	s, err := NewServer(Options{Vault: v, Days: 3, StaleDays: 10})
	if err != nil {
		t.Fatal(err)
	}
	return s, v
}

func TestPage(t *testing.T) {
	if _, err := NewServer(Options{}); err == nil {
		t.Fatal("accepted nil vault")
	}
	s, v := newTestServer(t)
	token, err := hex.DecodeString(s.CSRFToken())
	if err != nil || len(token) != 32 {
		t.Fatal("invalid token")
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://localhost/", nil))
	h := rec.Header()
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), s.CSRFToken()) ||
		!strings.Contains(rec.Body.String(), `"interactive":true`) || !strings.HasPrefix(h.Get("Content-Type"), "text/html") ||
		h.Get("X-Content-Type-Options") != "nosniff" || h.Get("X-Frame-Options") != "DENY" ||
		!strings.Contains(h.Get("Content-Security-Policy"), "connect-src 'self'") || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("invalid dashboard page or headers, status %d", rec.Code)
	}
	var rendered string
	custom, err := NewServer(Options{Vault: v, RenderPage: func(w io.Writer, in dashboard.Input, token string) error {
		rendered = token
		if in.Days != 7 || in.StaleDays != 14 || !in.Interactive || in.CSRFToken != token {
			t.Error("incorrect render input")
		}
		_, _ = io.WriteString(w, token)
		return errors.New("failed")
	}})
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	custom.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://[::1]:7777/", nil))
	if rendered != custom.CSRFToken() || rendered == s.CSRFToken() || rec.Code != 500 || strings.Contains(rec.Body.String(), rendered) {
		t.Fatal("failed render exposed a partial page or reused a token")
	}
}

func TestWriteGuards(t *testing.T) {
	s, v := newTestServer(t)
	h := s.Handler()
	token := s.CSRFToken()
	card, err := v.UpsertCard(store.Card{Project: "demo", ID: "x", Title: "规则", SupersededBy: "x"}, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/cards/promote", "/api/cards/quarantine", "/api/cards/move", "/api/doctor/fix-links"} {
		for _, tc := range []struct {
			token   string
			origins []string
		}{
			{"", nil}, {strings.Repeat("z", len(token)), nil},
			{token, []string{"http://outside.example"}},
			{token, []string{"http://localhost.evil:80"}},
			{token, []string{"https://localhost:80"}},
			{token, []string{"http://localhost:80/path"}},
			{token, []string{"http://user@localhost:80"}},
			{token, []string{"null"}}, {token, []string{""}},
			{token, []string{"http://localhost", "http://outside.example"}},
		} {
			req := httptest.NewRequest("POST", "http://127.0.0.1"+path, strings.NewReader("{}"))
			if tc.token != "" {
				req.Header.Set("X-QMemory-Token", tc.token)
			}
			for _, origin := range tc.origins {
				req.Header.Add("Origin", origin)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != 403 {
				t.Errorf("%s origins=%v status=%d", path, tc.origins, rec.Code)
			}
		}
	}
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/api/doctor/fix-links", "null", 400},
		{"/api/doctor/fix-links", "{}{}", 400},
		{"/api/doctor/fix-links", "{}" + strings.Repeat(" ", (64<<10)-1), 413},
		{"/api/cards/promote", `{"id":"x","maturity":"invalid"}`, 400},
		{"/api/cards/move", `{"id":"x","to":""}`, 400},
		{"/api/cards/quarantine", `{"id":"x","to":"demo"}`, 400},
	} {
		req := httptest.NewRequest("POST", "http://localhost"+tc.path, strings.NewReader(tc.body))
		req.ContentLength = -1
		req.Header.Set("X-QMemory-Token", token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status || !json.Valid(rec.Body.Bytes()) {
			t.Errorf("%s status=%d want %d", tc.path, rec.Code, tc.status)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://outside.example/", nil))
	if rec.Code != 403 {
		t.Errorf("untrusted host status=%d", rec.Code)
	}
	got, err := v.ReadCardByID(card.ID, false)
	if err != nil || got.Project != "demo" || !strings.Contains(got.Markdown, "superseded_by:") {
		t.Fatalf("failed request mutated card: %v", err)
	}
}

func TestDashboardHTTP(t *testing.T) {
	s, v := newTestServer(t)
	now := time.Now().UTC()
	_, err := v.UpsertCard(store.Card{Project: "demo", ID: "x", Title: "规则", Maturity: store.MaturityDiscussed,
		Conclusion: "示例 <private>hidden-value</private>", SupersededBy: "x"}, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := telemetry.Append(v.Root(), telemetry.Event{Kind: "mcp_read", CardID: "x"}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	call := func(path, body, origin string, want int, dst any) {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if method == "POST" {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-QMemory-Token", s.CSRFToken())
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") ||
			!json.Valid(raw) || strings.Contains(string(raw), "hidden-value") || strings.Contains(string(raw), s.CSRFToken()) {
			t.Fatalf("%s status=%d want %d or invalid/unredacted response: %v", path, resp.StatusCode, want, err)
		}
		if dst != nil {
			if err := json.Unmarshal(raw, dst); err != nil {
				t.Fatal(err)
			}
		}
	}
	var snapshot struct {
		GeneratedAt time.Time `json:"generated_at"`
		Days        int
		StaleDays   int `json:"stale_days"`
		Cards       []store.Card
		Projects    []store.ProjectStat
		Telemetry   telemetry.Summary
		Health      *store.HealthReport
		GCPlan      store.GCPlan `json:"gc_plan"`
	}
	call("/api/snapshot", "", "", 200, &snapshot)
	if snapshot.GeneratedAt.IsZero() || snapshot.Days != 3 || snapshot.StaleDays != 10 || len(snapshot.Cards) != 1 ||
		snapshot.Cards[0].ID != "x" || len(snapshot.Projects) != 1 || snapshot.Telemetry.MCP.Reads != 1 ||
		snapshot.Health == nil || len(snapshot.GCPlan.BrokenLinks) != 1 {
		t.Fatal("incomplete snapshot")
	}
	var card store.ReadResult
	call("/api/card", "", "", 400, nil)
	call("/api/card?id=x", "", "", 200, &card)
	if card.ID != "x" || !strings.Contains(card.Markdown, "[REDACTED]") {
		t.Fatal("missing redacted card")
	}
	var repaired struct{ Fixed []string }
	call("/api/doctor/fix-links", "{}", ts.URL, 200, &repaired)
	if strings.Join(repaired.Fixed, ",") != "x" {
		t.Fatal("missing repaired ID")
	}
	call("/api/cards/promote", `{"id":"x","maturity":"confirmed"}`, "http://localhost:8787", 200, nil)
	call("/api/cards/move", `{"id":"x","to":"other"}`, "http://[::1]:8787", 200, nil)
	call("/api/card?id=x", "", "", 200, &card)
	got := store.ParseCardMarkdown(card.Markdown, card.ID, card.Project)
	if card.Project != "other" || got.Maturity != store.MaturityConfirmed || got.SupersededBy != "" {
		t.Fatal("incorrect state after repair, promotion and move")
	}
	call("/api/cards/quarantine", `{"id":"x"}`, "", 200, nil)
	call("/api/card?id=x", "", "", 404, nil)
	call("/api/snapshot", "", "", 200, &snapshot)
	if snapshot.Cards == nil || len(snapshot.Cards) != 0 || len(snapshot.Projects) != 0 {
		t.Fatal("quarantined card still visible")
	}
}
