package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"qmemory/internal/store"
	"qmemory/internal/telemetry"
)

func TestMCPProjectJailAndFraming(t *testing.T) {
	dir := t.TempDir()
	v, err := store.OpenVault(dir)
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	defer v.Close()

	// Seed secret card in project B (locker-service)
	sc, err := v.UpsertCard(store.Card{
		Project:    "locker-service",
		TopicKey:   "cabinet/lock-protocol-v2",
		Type:       store.TypeDecision,
		Title:      "柜机锁控板协议",
		Conclusion: "波特率 115200",
	}, false, time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("seed locker-service: %v", err)
	}

	// Start MCP server locked to /workspace/acme-app -> slug "acme-app"
	srv := NewServer(v, "/workspace/acme-app")
	if srv.LockedProject() != "acme-app" {
		t.Fatalf("expected lockedProject=acme-app, got %s", srv.LockedProject())
	}

	// 1. Test Content-Length framed initialize + memory_record (with secret leak test)
	recordReq := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_record","arguments":{"type":"decision","topic_key":"mcp/jail","title":"锁定CWD范围","conclusion":"禁止跨项目读取 API_KEY=secret999","reason":"防串项"}}}`
	var inBuf bytes.Buffer
	initReq := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`
	fmt.Fprintf(&inBuf, "Content-Length: %d\r\n\r\n%s", len(initReq), initReq)
	inBuf.WriteString(recordReq + "\n")
	// Attempt unauthorized cross-project read of locker-service card ID!
	crossRead := fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"memory_read","arguments":{"id":%q}}}`, sc.ID)
	inBuf.WriteString(crossRead + "\n")
	// Authorized search in t3code
	searchReq := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"memory_search","arguments":{"query":"锁定CWD"}}}`
	inBuf.WriteString(searchReq + "\n")

	var outBuf bytes.Buffer
	if err := srv.ServeStdio(&inBuf, &outBuf); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	outStr := outBuf.String()
	if strings.Contains(outStr, "secret999") || strings.Contains(outStr, "115200") {
		t.Fatalf("security failure in MCP output: %s", outStr)
	}
	if !strings.Contains(outStr, `"isError":true`) {
		t.Fatalf("expected cross-project memory_read to return isError:true, got %s", outStr)
	}
	if !strings.Contains(outStr, "锁定CWD范围") {
		t.Fatalf("expected authorized search hit in output, got %s", outStr)
	}

	// Verify tools/list has exactly 3 tools with proper MCP read-only/local annotations
	listResp := srv.HandleJSON([]byte(`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`))
	var parsed struct {
		Result struct {
			Tools []struct {
				Name        string          `json:"name"`
				Annotations map[string]bool `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(listResp, &parsed); err != nil || len(parsed.Result.Tools) != 3 {
		t.Fatalf("expected exactly 3 MCP tools, got %s", string(listResp))
	}
	for _, tl := range parsed.Result.Tools {
		wantRO := tl.Name != "memory_record"
		if tl.Annotations["readOnlyHint"] != wantRO || tl.Annotations["idempotentHint"] != wantRO || tl.Annotations["destructiveHint"] != false || tl.Annotations["openWorldHint"] != false {
			t.Fatalf("unexpected annotations for %s: %+v", tl.Name, tl.Annotations)
		}
	}

	// Verify subsequent initialize handshake automatically embeds the project's L1 INDEX.md landmark and AGENTS.md precedence rule
	initAfter := srv.HandleJSON([]byte(`{"jsonrpc":"2.0","id":6,"method":"initialize","params":{"protocolVersion":"2024-11-05","rootUri":"file:///workspace/locker-service"}}`))
	if srv.LockedProject() != "acme-app" {
		t.Fatalf("initialize must never override non-personal startup lock, got %s", srv.LockedProject())
	}
	if !strings.Contains(string(initAfter), "锁定CWD范围") || !strings.Contains(string(initAfter), "AGENTS.md") || strings.Contains(string(initAfter), "115200") {
		t.Fatalf("expected project L1 INDEX.md landmark + AGENTS.md precedence in initialize instructions without cross-project leak: %s", string(initAfter))
	}

	// Verify MCP telemetry events were recorded to events.jsonl
	evs, err := telemetry.ReadWindow(dir, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("ReadWindow: %v", err)
	}
	sum := telemetry.Summarize(evs, 7)
	if sum.MCP.Handshakes < 2 || sum.MCP.Searches != 1 || sum.MCP.Hits != 1 || sum.MCP.Reads != 1 || sum.MCP.Writes != 1 {
		t.Fatalf("unexpected MCP telemetry summary: %+v", sum.MCP)
	}
}

func TestMCPWindowsSystemStartupNarrowsFromInitializeURI(t *testing.T) {
	dir := t.TempDir()
	v, err := store.OpenVault(dir)
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	defer v.Close()

	_, err = v.UpsertCard(store.Card{
		Project:    "acme-app",
		TopicKey:   "arch/win-bridge",
		Type:       store.TypeRule,
		Title:      "桌面端与WSL共享知识库",
		Conclusion: "通过 wsl.exe 桥接同一 Vault",
	}, false, time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("seed acme-app: %v", err)
	}

	// Simulate Windows GUI client spawning MCP server from C:\Windows\System32 fallback directory
	srv := NewServer(v, `C:\Windows\System32`)
	if srv.LockedProject() != "personal" {
		t.Fatalf("expected initial fallback project=personal, got %s", srv.LockedProject())
	}

	// First initialize provides WSL UNC rootUri -> narrows once to acme-app + personal
	initResp := srv.HandleJSON([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","rootUri":"file://wsl.localhost/Ubuntu-24.04/workspace/acme-app"}}`))
	if srv.LockedProject() != "acme-app" {
		t.Fatalf("expected initialize rootUri narrowing to acme-app, got %s", srv.LockedProject())
	}
	if !strings.Contains(string(initResp), "桌面端与WSL共享知识库") {
		t.Fatalf("expected acme-app INDEX.md in narrowed initialize response: %s", string(initResp))
	}

	// Second initialize attempting to switch to another project must be ignored
	_ = srv.HandleJSON([]byte(`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2025-03-26","rootUri":"file:///C:/work/other-project"}}`))
	if srv.LockedProject() != "acme-app" {
		t.Fatalf("expected lockedProject to remain immutable after first initialize, got %s", srv.LockedProject())
	}

	// Verify file:///c%3A/... and %25 literal percent handling, double-slash file://C:/, and UNC .. traversal rejection
	if got := parseWorkspaceURIOrPath("file:///c%3A/work/100%25_app"); got != "/mnt/c/work/100%_app" {
		t.Fatalf("unexpected parseWorkspaceURIOrPath: %q", got)
	}
	if got := parseWorkspaceURIOrPath("file://C:/work/proj"); got != "/mnt/c/work/proj" {
		t.Fatalf("unexpected double-slash drive URI parse: %q", got)
	}
	if got := parseWorkspaceURIOrPath("file://C:/"); got != "/mnt/c" {
		t.Fatalf("unexpected double-slash drive root URI parse: %q", got)
	}
	if got := parseWorkspaceURIOrPath("file://wsl.localhost/Ubuntu/%2e%2e/%2e%2e/home/u/other-proj"); got != "" {
		t.Fatalf("expected UNC .. escape URI to be rejected, got %q", got)
	}

	// Server started inside a skipped directory (/tmp/...) must NEVER narrow to another project via initialize
	skipSrv := NewServer(v, "/tmp/isolated-sandbox")
	_ = skipSrv.HandleJSON([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","rootUri":"file:///workspace/acme-app"}}`))
	if skipSrv.LockedProject() != "personal" {
		t.Fatalf("expected skip-dir server to refuse initialize narrowing, got %s", skipSrv.LockedProject())
	}
}

func TestMemoryRecordRedactsSecretTopicKeyWithoutCollision(t *testing.T) {
	v, err := store.OpenVault(t.TempDir())
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	defer v.Close()

	srv := NewServer(v, "/workspace/acme-app")
	r1 := srv.HandleJSON([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_record","arguments":{"type":"rule","topic_key":"sk-1111111111111111111111","title":"第一条密钥规则","conclusion":"禁止硬编码密钥一"}}}`))
	r2 := srv.HandleJSON([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_record","arguments":{"type":"rule","topic_key":"sk-2222222222222222222222","title":"第二条密钥规则","conclusion":"禁止硬编码密钥二"}}}`))
	r3 := srv.HandleJSON([]byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"memory_record","arguments":{"type":"rule","topic_key":"payment/sk-3333333333333333333333","title":"第三条模块密钥规则","conclusion":"禁止模块键带密钥三"}}}`))
	r4 := srv.HandleJSON([]byte(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"memory_record","arguments":{"type":"rule","topic_key":"payment/sk-4444444444444444444444","title":"第四条模块密钥规则","conclusion":"禁止模块键带密钥四"}}}`))
	if strings.Contains(string(r1)+string(r2)+string(r3)+string(r4), "sk-") {
		t.Fatalf("secret leaked in memory_record response")
	}
	cards, err := v.ActiveCards("acme-app")
	if err != nil || len(cards) != 4 {
		t.Fatalf("expected 4 distinct cards without redacted topic_key collision, got %+v (err=%v)", cards, err)
	}
}

func TestClientTelemetry(t *testing.T) {
	for _, tt := range []struct {
		name, explicit, want string
	}{
		{"initialize", "", "demo client"},
		{"explicit", " " + strings.Repeat("甲A", 25) + " ", strings.Repeat("甲a", 20)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v, err := store.OpenVault(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()

			srv := NewServer(v, "")
			if tt.explicit != "" {
				srv.SetClient(tt.explicit)
			}
			if _, err := srv.dispatch("initialize", json.RawMessage(`{"clientInfo":{"name":" Demo Client "}}`)); err != nil {
				t.Fatal(err)
			}
			srv.callTool("memory_search", json.RawMessage(`{"query":"example"}`))
			srv.callTool("memory_read", json.RawMessage(`{"id":"missing"}`))
			srv.callTool("memory_record", json.RawMessage(`{"title":"Example","conclusion":"Sample conclusion"}`))

			events, err := telemetry.ReadWindow(v.Root(), time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			kinds := []string{"mcp_initialize", "mcp_search", "mcp_read", "mcp_record"}
			if len(events) != len(kinds) {
				t.Fatalf("got %d events, want %d", len(events), len(kinds))
			}
			for i, ev := range events {
				if ev.Kind != kinds[i] || ev.Client != tt.want {
					t.Errorf("event %d = (%q, %q), want (%q, %q)", i, ev.Kind, ev.Client, kinds[i], tt.want)
				}
			}
		})
	}
}

func TestBusinessHandshakeIncludesPersonalRedlinesWithoutDuplicatingInPersonal(t *testing.T) {
	v, err := store.OpenVault(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	now := time.Now().UTC()
	if _, err := v.UpsertCard(store.Card{
		ID: "RUL-CROSS-UI", Project: "personal", TopicKey: "ui/gates",
		Type: store.TypeRule, Maturity: store.MaturityVerified, Tags: []string{"pinned"},
		Title: "跨项目商用 UI 硬门禁", Conclusion: "统一共享组件并在真实浏览器验收",
	}, false, now); err != nil {
		t.Fatal(err)
	}

	// Brand-new business project with 0 local cards must still receive personal redlines on handshake.
	biz := NewServer(v, "/workspace/fresh-app")
	res, rpcErr := biz.dispatch("initialize", json.RawMessage(`{}`))
	if rpcErr != nil {
		t.Fatalf("initialize fresh-app: %+v", rpcErr)
	}
	instr, _ := res.(map[string]any)["instructions"].(string)
	if !strings.Contains(instr, "跨项目通用红线") || !strings.Contains(instr, "[RUL-CROSS-UI]") {
		t.Fatalf("expected personal cross-project redlines in fresh-app handshake:\n%s", instr)
	}

	// Personal scope already renders personal/INDEX.md, so it must not duplicate REDLINES.md.
	pers := NewServer(v, "")
	resP, rpcErr := pers.dispatch("initialize", json.RawMessage(`{}`))
	if rpcErr != nil {
		t.Fatalf("initialize personal: %+v", rpcErr)
	}
	instrP, _ := resP.(map[string]any)["instructions"].(string)
	if strings.Contains(instrP, "## 跨项目通用红线（personal）") || !strings.Contains(instrP, "[RUL-CROSS-UI]") {
		t.Fatalf("personal handshake should show INDEX.md without duplicating REDLINES.md:\n%s", instrP)
	}
}
