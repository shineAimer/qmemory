package dashboard

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"qmemory/internal/store"
	"qmemory/internal/telemetry"
)

func TestRenderHTMLRedactsEscapesAndBuildsChains(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	old := now.Add(-20 * 24 * time.Hour).Format(time.RFC3339)
	recent := now.Add(-2 * time.Hour).Format(time.RFC3339)

	cards := []store.Card{
		{
			ID:           "RUL-20261101-old001",
			Project:      "acme-app",
			TopicKey:     "pay/rule",
			Type:         store.TypeRule,
			Status:       store.StatusSuperseded,
			Maturity:     store.MaturityVerified,
			Title:        "旧规则",
			Conclusion:   "旧方案",
			SupersededBy: "RUL-20261219-new001",
			UpdatedAt:    old,
		},
		{
			ID:         "RUL-20261219-new001",
			Project:    "acme-app",
			TopicKey:   "pay/rule",
			Type:       store.TypeRule,
			Status:     store.StatusActive,
			Maturity:   store.MaturityVerified,
			Title:      "新规则 </script><script>alert(1)</script>",
			Conclusion: "禁止泄露 token=super-secret-value",
			Supersedes: "RUL-20261101-old001",
			UpdatedAt:  recent,
		},
		{
			ID:         "DEC-20261120-stale1",
			Project:    "acme-app",
			TopicKey:   "arch/draft",
			Type:       store.TypeDecision,
			Status:     store.StatusActive,
			Maturity:   store.MaturityDiscussed,
			Title:      "陈年草稿",
			Conclusion: "待确认",
			UpdatedAt:  old,
		},
	}

	var buf bytes.Buffer
	err := RenderHTML(&buf, Input{
		GeneratedAt: now,
		Days:        7,
		StaleDays:   14,
		Cards:       cards,
		Telemetry: telemetry.Summary{
			Days: 7,
			MCP:  telemetry.MCPStats{Handshakes: 10, HandshakeHits: 9, HandshakeRate: 0.9},
		},
		Health: &store.HealthReport{TotalSessions: 12, FailedHooks: 1},
	})
	if err != nil {
		t.Fatalf("RenderHTML: %v", err)
	}
	html := buf.String()
	if strings.Contains(html, "super-secret-value") {
		t.Fatalf("dashboard HTML leaked secret")
	}
	if strings.Contains(html, "</script><script>alert(1)</script>") {
		t.Fatalf("dashboard HTML did not escape script closing tag")
	}
	for _, want := range []string{"RUL-20261101-old001", "RUL-20261219-new001", `"stale":true`, `"chains":[`} {
		if !strings.Contains(html, want) {
			t.Fatalf("expected dashboard HTML to contain %q", want)
		}
	}
	// Verify embedded JSON payload parses cleanly
	const openTag = `<script id="qmemory-data" type="application/json">`
	start := strings.Index(html, openTag)
	if start < 0 {
		t.Fatal("missing embedded json script tag")
	}
	rest := html[start+len(openTag):]
	end := strings.Index(rest, "</script>")
	if end < 0 {
		t.Fatal("missing closing script tag")
	}
	var parsed payloadDTO
	if err := json.Unmarshal([]byte(rest[:end]), &parsed); err != nil {
		t.Fatalf("embedded json invalid: %v", err)
	}
	if len(parsed.Chains) != 1 || len(parsed.Chains[0].Nodes) != 2 || parsed.TotalActive != 2 || parsed.TotalArch != 1 {
		t.Fatalf("unexpected parsed payload: %+v", parsed)
	}
	if parsed.Interactive || parsed.CSRFToken != "" {
		t.Fatalf("expected offline render to omit interactive flags, got %+v", parsed)
	}

	// Interactive mode embeds interactive flag and CSRF token
	var liveBuf bytes.Buffer
	if err := RenderHTML(&liveBuf, Input{
		GeneratedAt: now,
		Days:        7,
		StaleDays:   14,
		Cards:       cards,
		Interactive: true,
		CSRFToken:   "tok-abc123",
	}); err != nil {
		t.Fatalf("RenderHTML interactive: %v", err)
	}
	if !strings.Contains(liveBuf.String(), `"interactive":true`) || !strings.Contains(liveBuf.String(), `"csrf_token":"tok-abc123"`) {
		t.Fatalf("interactive render missing expected interactive fields")
	}
}
