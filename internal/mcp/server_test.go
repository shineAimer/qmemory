package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"qmemory/internal/store"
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

	// Verify tools/list has exactly 3 tools
	listResp := srv.HandleJSON([]byte(`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`))
	var parsed struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(listResp, &parsed); err != nil || len(parsed.Result.Tools) != 3 {
		t.Fatalf("expected exactly 3 MCP tools, got %s", string(listResp))
	}

	// Verify subsequent initialize handshake automatically embeds the project's L1 INDEX.md landmark
	initAfter := srv.HandleJSON([]byte(`{"jsonrpc":"2.0","id":6,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`))
	if !strings.Contains(string(initAfter), "锁定CWD范围") || strings.Contains(string(initAfter), "115200") {
		t.Fatalf("expected project L1 INDEX.md landmark in initialize instructions without cross-project leak: %s", string(initAfter))
	}
}
