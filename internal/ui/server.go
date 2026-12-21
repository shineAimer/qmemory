// Package ui serves the local administrator dashboard over loopback HTTP.
package ui

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"qmemory/internal/dashboard"
	"qmemory/internal/ingest"
	"qmemory/internal/store"
	"qmemory/internal/telemetry"
)

type Options struct {
	Vault      *store.Vault
	Days       int
	StaleDays  int
	RenderPage func(w io.Writer, in dashboard.Input, csrfToken string) error
}

type Server struct {
	opts  Options
	token string
}

func NewServer(opts Options) (*Server, error) {
	if opts.Vault == nil {
		return nil, errors.New("dashboard requires a vault")
	}
	if opts.Days <= 0 {
		opts.Days = 7
	}
	if opts.StaleDays <= 0 {
		opts.StaleDays = 14
	}
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, err
	}
	return &Server{opts: opts, token: hex.EncodeToString(token[:])}, nil
}

func (s *Server) CSRFToken() string { return s.token }

// ValidateListenAddr permits explicit loopback addresses, including port zero
// for a listener that lets the operating system allocate the port.
func ValidateListenAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || !loopbackHost(host) {
		return errors.New("dashboard requires a loopback host and port")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return errors.New("invalid dashboard port")
	}
	return nil
}

func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Zone() == "" && ip.IsLoopback()
}

func loopbackAuthority(authority string) bool {
	if !strings.Contains(authority, ":") || authority == "[::1]" {
		authority += ":80"
	}
	return ValidateListenAddr(authority) == nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.page)
	mux.HandleFunc("GET /api/snapshot", s.snapshot)
	mux.HandleFunc("GET /api/card", s.card)
	mux.HandleFunc("POST /api/cards/promote", s.write)
	mux.HandleFunc("POST /api/cards/quarantine", s.write)
	mux.HandleFunc("POST /api/cards/move", s.write)
	mux.HandleFunc("POST /api/doctor/fix-links", s.write)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		// A loopback listener alone does not prevent DNS rebinding.
		if !loopbackAuthority(r.Host) {
			fail(w, http.StatusForbidden, "仅允许本机访问")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func clean(value string) string {
	if value == "" {
		return ""
	}
	value, _ = ingest.Redact(value)
	return value
}

// Only indexed metadata is needed for snapshots. Omit local file paths.
func cleanCards(cards []store.Card) {
	for i := range cards {
		c := &cards[i]
		c.FilePath = ""
		c.ID, c.Project, c.TopicKey = clean(c.ID), clean(c.Project), clean(c.TopicKey)
		c.Title, c.Summary, c.Conclusion = clean(c.Title), clean(c.Summary), clean(c.Conclusion)
		c.Supersedes, c.SupersededBy = clean(c.Supersedes), clean(c.SupersededBy)
		c.ValidFrom, c.ValidUntil, c.UpdatedAt = clean(c.ValidFrom), clean(c.ValidUntil), clean(c.UpdatedAt)
	}
}

func (s *Server) input() (dashboard.Input, error) {
	v := s.opts.Vault
	now := time.Now().UTC()
	in := dashboard.Input{GeneratedAt: now, VaultRoot: clean(v.Root()), Days: s.opts.Days, StaleDays: s.opts.StaleDays}
	events, err := telemetry.ReadWindow(v.Root(), now.AddDate(0, 0, -in.Days))
	if err != nil {
		return in, err
	}
	for i := range events {
		e := &events[i]
		e.Kind, e.Project, e.SessionKey = clean(e.Kind), clean(e.Project), clean(e.SessionKey)
		e.Query, e.CardID, e.Action, e.Error = clean(e.Query), clean(e.CardID), clean(e.Action), clean(e.Error)
	}
	in.Telemetry = telemetry.Summarize(events, in.Days)
	in.Health, err = v.HealthCheck(in.StaleDays, now)
	if err != nil {
		return in, err
	}
	in.Cards, err = v.ListCardsSnapshot("")
	if err != nil {
		return in, err
	}
	if in.Cards == nil {
		in.Cards = []store.Card{}
	}
	if in.Health.Projects == nil {
		in.Health.Projects = []store.ProjectStat{}
	}
	for i, p := range in.Health.Projects {
		in.Health.Projects[i].Project = clean(p.Project)
	}
	for i, dup := range in.Health.DuplicateIDs {
		in.Health.DuplicateIDs[i] = clean(dup)
	}
	for i, title := range in.Health.DuplicateTitles {
		in.Health.DuplicateTitles[i] = clean(title)
	}
	cleanCards(in.Cards)
	cleanCards(in.Health.ActiveRules)
	cleanCards(in.Health.StaleDiscussed)
	return in, nil
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	in, err := s.input()
	if err != nil {
		fail(w, http.StatusInternalServerError, "看板数据读取失败")
		return
	}
	in.Interactive, in.CSRFToken = true, s.token
	var buf bytes.Buffer
	if render := s.opts.RenderPage; render != nil {
		err = render(&buf, in, s.token)
	} else {
		err = dashboard.RenderHTML(&buf, in)
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "看板渲染失败")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

func (s *Server) snapshot(w http.ResponseWriter, r *http.Request) {
	in, err := s.input()
	if err != nil {
		fail(w, http.StatusInternalServerError, "看板数据读取失败")
		return
	}
	plan, err := s.opts.Vault.PlanGC("", in.StaleDays, in.GeneratedAt)
	if err != nil {
		fail(w, http.StatusInternalServerError, "清理计划读取失败")
		return
	}
	cleanCards(plan.StaleDiscussed)
	cleanCards(plan.UnparsedDates)
	cleanCards(plan.ProgressNoise)
	cleanCards(plan.BrokenLinks)
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at": in.GeneratedAt, "days": in.Days, "stale_days": in.StaleDays,
		"cards": in.Cards, "projects": in.Health.Projects, "telemetry": in.Telemetry,
		"health": in.Health, "gc_plan": plan,
	})
}

func (s *Server) card(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		fail(w, http.StatusBadRequest, "缺少卡片编号")
		return
	}
	card, err := s.opts.Vault.ReadCardByID(id, true)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, card)
}

func (s *Server) authorized(r *http.Request) bool {
	tokens := r.Header.Values("X-QMemory-Token")
	if len(tokens) != 1 || subtle.ConstantTimeCompare([]byte(tokens[0]), []byte(s.token)) != 1 {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	authority, ok := strings.CutPrefix(origins[0], "http://")
	return len(origins) == 1 && ok && loopbackAuthority(authority)
}

func (s *Server) write(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		fail(w, http.StatusForbidden, "请求验证失败")
		return
	}
	const maxBody = 64 << 10
	// Read one extra byte to reject oversized chunked bodies, even if the
	// first 64 KiB already contain a complete JSON object.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if len(body) > maxBody {
		fail(w, http.StatusRequestEntityTooLarge, "请求体过大")
		return
	}
	var fields map[string]string
	if err != nil || json.Unmarshal(body, &fields) != nil || fields == nil {
		fail(w, http.StatusBadRequest, "请求体必须是 JSON 对象")
		return
	}
	id := strings.TrimSpace(fields["id"])
	v, now := s.opts.Vault, time.Now().UTC()
	result := map[string]any{"ok": true}
	switch r.URL.Path {
	case "/api/cards/promote":
		if id == "" || fields["maturity"] == "" || len(fields) != 2 {
			fail(w, http.StatusBadRequest, "需要卡片编号和目标成熟度")
			return
		}
		_, err = v.PromoteCard(id, store.CardMaturity(fields["maturity"]), now)
	case "/api/cards/quarantine":
		if id == "" || len(fields) != 1 {
			fail(w, http.StatusBadRequest, "需要卡片编号")
			return
		}
		_, err = v.QuarantineCard(id, now)
	case "/api/cards/move":
		to := strings.TrimSpace(fields["to"])
		if id == "" || to == "" || len(fields) != 2 {
			fail(w, http.StatusBadRequest, "需要卡片编号和目标项目")
			return
		}
		_, err = v.MoveCard(id, to, now)
	case "/api/doctor/fix-links":
		if len(fields) != 0 {
			fail(w, http.StatusBadRequest, "修复关联无需参数")
			return
		}
		var fixed []string
		fixed, err = v.FixSelfSupersededLinks("", now)
		for i := range fixed {
			fixed[i] = clean(fixed[i])
		}
		if fixed == nil {
			fixed = []string{}
		}
		result["fixed"] = fixed
	}
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func storeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		fail(w, http.StatusNotFound, "找不到卡片")
	case errors.Is(err, store.ErrAccessDenied):
		fail(w, http.StatusForbidden, "禁止访问该路径")
	default:
		fail(w, http.StatusBadRequest, clean(err.Error()))
	}
}

func fail(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
