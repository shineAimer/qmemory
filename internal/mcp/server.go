package mcp

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	"qmemory/internal/ingest"
	"qmemory/internal/store"
	"qmemory/internal/telemetry"
)

// Server implements a project-jailed stdio MCP server exposing 3 progressive-disclosure tools.
type Server struct {
	vault           *store.Vault
	lockedProject   string
	allowedScope    []string
	allowInitNarrow bool
	initialized     bool
	client          string
	clientExplicit  bool
}

// NewServer creates an MCP server locked to the project resolved from `startupCWD`.
func NewServer(vault *store.Vault, startupCWD string) *Server {
	proj := "personal"
	startupSkipped := false
	if strings.TrimSpace(startupCWD) != "" {
		slug, _, skip := ingest.ResolveProject(startupCWD)
		startupSkipped = skip
		if !skip && slug != "" {
			proj = store.SanitizeProjectSlug(slug)
		}
	}
	scope := []string{proj}
	if proj != "personal" {
		scope = append(scope, "personal")
	}
	return &Server{
		vault:           vault,
		lockedProject:   proj,
		allowedScope:    scope,
		allowInitNarrow: !startupSkipped && proj == "personal",
	}
}

// SetClient overrides the client name reported during initialization.
func (s *Server) SetClient(name string) {
	s.client = normalizeClient(name)
	s.clientExplicit = true
}

func normalizeClient(name string) string {
	name, _ = ingest.Redact(name)
	name = strings.ToLower(strings.TrimSpace(name))
	runes := []rune(name)
	return string(runes[:min(len(runes), 40)])
}

// DisableInitNarrowing prevents MCP initialize workspace parameters from narrowing a "personal" scope.
func (s *Server) DisableInitNarrowing() {
	s.allowInitNarrow = false
}

// parseWorkspaceURIOrPath converts file:// URIs (including Windows drive and WSL UNC hosts) or raw paths into normalized host paths.
func parseWorkspaceURIOrPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(s), "file://") {
		u, err := url.Parse(s)
		if err != nil {
			return ""
		}
		host := u.Host
		p := u.Path
		if len(host) == 2 && ((host[0] >= 'a' && host[0] <= 'z') || (host[0] >= 'A' && host[0] <= 'Z')) && host[1] == ':' {
			return ingest.TranslateHostPath(host + p)
		}
		if host != "" && !strings.EqualFold(host, "localhost") {
			return ingest.TranslateHostPath("//" + host + p)
		}
		if len(p) >= 3 && p[0] == '/' && ((p[1] >= 'a' && p[1] <= 'z') || (p[1] >= 'A' && p[1] <= 'Z')) && (len(p) == 3 && p[2] == ':' || strings.HasPrefix(p[2:], ":/")) {
			p = p[1:]
		}
		return ingest.TranslateHostPath(p)
	}
	return ingest.TranslateHostPath(s)
}

func (s *Server) maybeNarrowFromInitialize(candidates ...string) {
	if s.initialized {
		return
	}
	s.initialized = true
	if !s.allowInitNarrow || s.lockedProject != "personal" {
		return
	}
	for _, raw := range candidates {
		norm := parseWorkspaceURIOrPath(raw)
		if norm == "" {
			continue
		}
		slug, _, skip := ingest.ResolveProject(norm)
		if skip || slug == "" || slug == "personal" {
			continue
		}
		proj := store.SanitizeProjectSlug(slug)
		if proj == "" || proj == "personal" {
			continue
		}
		s.lockedProject = proj
		s.allowedScope = []string{proj, "personal"}
		return
	}
}

func (s *Server) LockedProject() string  { return s.lockedProject }
func (s *Server) AllowedScope() []string { return append([]string(nil), s.allowedScope...) }

// buildInitializeInstructions embeds the L1 compact (<500 token) INDEX.md landmark
// directly into MCP initialize handshake instructions so every connected model
// sees active project redlines & card IDs at zero extra tool-call cost (Prompt-Cache friendly).
func (s *Server) buildInitializeInstructions() (string, int) {
	var b strings.Builder
	b.WriteString(fmt.Sprintf(
		"QMemory 本地知识库（当前硬锁定范围：%s）。动手修改权限/计费/发版/硬件/跨端逻辑或排查已知模块故障前，先对照下方路标按 ID 调 memory_read 读原件，或用简短模块关键词调 memory_search 检索历史经验；用户明确拍板新决定/纠正时调 memory_record。优先级铁律：用户当前最新指令、仓库现行 AGENTS.md 与最新源码高于历史知识卡；若旧卡已过期，以现行规范为准并可用 memory_record(supersede=true) 归档旧卡。",
		strings.Join(s.allowedScope, " + "),
	))
	idx := s.vault.ReadProjectIndexFast(s.lockedProject)
	if idx != "" {
		b.WriteString("\n\n")
		b.WriteString(idx)
	}
	shared := ""
	if s.lockedProject != "personal" {
		shared = s.vault.ReadPersonalRedlinesFast()
		if shared != "" {
			b.WriteString("\n\n")
			b.WriteString(shared)
		}
	}
	return b.String(), len(idx) + len(shared)
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ServeStdio processes newline-delimited or Content-Length framed JSON-RPC 2.0 MCP messages.
func (s *Server) ServeStdio(in io.Reader, out io.Writer) error {
	reader := bufio.NewReaderSize(in, 64<<10)
	for {
		payload, framed, err := readRPCMessage(reader)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(strings.TrimSpace(string(payload))) == 0 {
			continue
		}
		respBytes := s.HandleJSON(payload)
		if len(respBytes) == 0 {
			continue
		}
		if framed {
			if _, err := fmt.Fprintf(out, "Content-Length: %d\r\n\r\n", len(respBytes)); err != nil {
				return err
			}
			if _, err := out.Write(respBytes); err != nil {
				return err
			}
		} else {
			if _, err := out.Write(append(respBytes, '\n')); err != nil {
				return err
			}
		}
	}
}

func readRPCMessage(r *bufio.Reader) ([]byte, bool, error) {
	for {
		line, err := r.ReadString('\n')
		if err != nil && len(line) == 0 {
			return nil, false, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if err != nil {
				return nil, false, err
			}
			continue
		}
		// Check LSP/MCP Content-Length header framing
		if strings.HasPrefix(strings.ToLower(trimmed), "content-length:") {
			valStr := strings.TrimSpace(trimmed[len("content-length:"):])
			n, convErr := strconv.Atoi(valStr)
			if convErr != nil || n < 0 || n > (16<<20) {
				return nil, true, fmt.Errorf("invalid Content-Length: %q", valStr)
			}
			// Consume remaining headers until blank line
			for {
				hline, hErr := r.ReadString('\n')
				if hErr != nil {
					return nil, true, hErr
				}
				if strings.TrimSpace(hline) == "" {
					break
				}
			}
			buf := make([]byte, n)
			if _, rErr := io.ReadFull(r, buf); rErr != nil {
				return nil, true, rErr
			}
			return buf, true, nil
		}
		return []byte(trimmed), false, nil
	}
}

// HandleJSON handles a single JSON-RPC 2.0 request and returns serialized response (or nil for notifications).
func (s *Server) HandleJSON(raw []byte) []byte {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		resp, _ := json.Marshal(rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: -32700, Message: "parse error"},
		})
		return resp
	}

	// Notifications carry no ID and expect no response
	if len(req.ID) == 0 {
		return nil
	}

	res, rpcErr := s.dispatch(req.Method, req.Params)
	out := rpcResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
	}
	if rpcErr != nil {
		out.Error = rpcErr
	} else {
		out.Result = res
	}
	b, _ := json.Marshal(out)
	return b
}

func (s *Server) dispatch(method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "initialize":
		start := time.Now()
		var p struct {
			ClientInfo struct {
				Name string `json:"name"`
			} `json:"clientInfo"`
			ProtocolVersion  string `json:"protocolVersion"`
			RootURI          string `json:"rootUri"`
			RootPath         string `json:"rootPath"`
			CWD              string `json:"cwd"`
			WorkspaceFolders []struct {
				URI string `json:"uri"`
			} `json:"workspaceFolders"`
		}
		_ = json.Unmarshal(params, &p)
		if !s.clientExplicit {
			s.client = normalizeClient(p.ClientInfo.Name)
		}
		cands := []string{p.RootURI, p.RootPath, p.CWD}
		for _, wf := range p.WorkspaceFolders {
			cands = append(cands, wf.URI)
		}
		s.maybeNarrowFromInitialize(cands...)
		proto := "2024-11-05"
		if p.ProtocolVersion == "2025-03-26" || p.ProtocolVersion == "2025-06-18" {
			proto = p.ProtocolVersion
		}
		instr, idxBytes := s.buildInitializeInstructions()
		_ = telemetry.Append(s.vault.Root(), telemetry.Event{
			Kind:       "mcp_initialize",
			Client:     s.client,
			Project:    s.lockedProject,
			Hit:        idxBytes > 0,
			IndexBytes: idxBytes,
			DurationMS: time.Since(start).Milliseconds(),
		})
		return map[string]any{
			"protocolVersion": proto,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    "qmemory",
				"version": "0.2.0",
			},
			"instructions": instr,
		}, nil

	case "ping":
		return map[string]any{}, nil

	case "tools/list":
		return map[string]any{
			"tools": s.toolDefinitions(),
		}, nil

	case "tools/call":
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(params, &call); err != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid tool call params"}
		}
		return s.callTool(call.Name, call.Arguments), nil

	default:
		return nil, &rpcError{Code: -32601, Message: "method not found: " + method}
	}
}

func (s *Server) toolDefinitions() []map[string]any {
	readOnlyAnnotations := map[string]any{
		"readOnlyHint":    true,
		"destructiveHint": false,
		"idempotentHint":  true,
		"openWorldHint":   false,
	}
	writeAnnotations := map[string]any{
		"readOnlyHint":    false,
		"destructiveHint": false,
		"idempotentHint":  false,
		"openWorldHint":   false,
	}
	return []map[string]any{
		{
			"name":        "memory_search",
			"description": fmt.Sprintf("在当前授权项目范围（%s）内通过全文索引检索历史决策、排障经验、用户纠正与规则摘要，并附带近期会话简报。留空 query 可列出最新活跃卡片。", strings.Join(s.allowedScope, "+")),
			"annotations": readOnlyAnnotations,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "检索关键词、业务模块名、错误码或问题短语；留空列出最近活跃知识卡。",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "返回最大条数（默认 8，最大 25）。",
					},
					"include_archived": map[string]any{
						"type":        "boolean",
						"description": "是否同时检索已被替代的历史旧版卡片（默认 false）。",
					},
				},
			},
		},
		{
			"name":        "memory_read",
			"description": "按卡片 ID 读取当前授权范围内的完整 Markdown 知识原件；设 include_history=true 可一并读取被替代的历史旧版卡片演进链。",
			"annotations": readOnlyAnnotations,
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"id"},
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"description": "知识卡 ID（例如 DEC-20261216-a1b2）。",
					},
					"include_history": map[string]any{
						"type":        "boolean",
						"description": "是否展开 supersedes 历史版本链（默认 false）。",
					},
				},
			},
		},
		{
			"name":        "memory_record",
			"description": "当用户明确拍板重要决定、纠正错误认知或要求记住某条长期规则/排障根因时，经本地脱敏后直接写入或更新 Markdown 知识卡。",
			"annotations": writeAnnotations,
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"type", "topic_key", "title", "conclusion"},
				"properties": map[string]any{
					"type": map[string]any{
						"type":        "string",
						"enum":        []string{"decision", "bugfix", "correction", "rule"},
						"description": "知识类别。",
					},
					"topic_key": map[string]any{
						"type":        "string",
						"description": "稳定主题键，如 payment/stored-card-rule；复用同一键可补充或替代旧卡。",
					},
					"title": map[string]any{
						"type":        "string",
						"description": "25 字内简明中文标题。",
					},
					"conclusion": map[string]any{
						"type":        "string",
						"description": "核心结论或当前有效规则。",
					},
					"reason": map[string]any{
						"type":        "string",
						"description": "原因背景或故障根因。",
					},
					"excluded": map[string]any{
						"type":        "string",
						"description": "已否决方案或踩坑点（可选）。",
					},
					"maturity": map[string]any{
						"type":        "string",
						"enum":        []string{"discussed", "confirmed", "implemented", "verified"},
						"description": "状态成熟度（默认 confirmed）。",
					},
					"supersede": map[string]any{
						"type":        "boolean",
						"description": "若推翻同 topic_key 旧结论设 true（旧卡原件自动归档）；同方向补充设 false。",
					},
					"scope": map[string]any{
						"type":        "string",
						"enum":        []string{"project", "personal"},
						"description": "默认 project（写入当前绑定项目）；仅跨全部项目通用的个人习惯填 personal。",
					},
				},
			},
		},
	}
}

func (s *Server) callTool(name string, rawArgs json.RawMessage) map[string]any {
	switch name {
	case "memory_search":
		start := time.Now()
		var args struct {
			Query           string `json:"query"`
			Limit           int    `json:"limit"`
			IncludeArchived bool   `json:"include_archived"`
		}
		if len(rawArgs) > 0 {
			if err := json.Unmarshal(rawArgs, &args); err != nil {
				return toolError("参数解析失败: " + err.Error())
			}
		}
		res, err := s.vault.Search(s.allowedScope, args.Query, args.Limit, args.IncludeArchived)
		ev := telemetry.Event{
			Kind:       "mcp_search",
			Client:     s.client,
			Project:    s.lockedProject,
			Query:      args.Query,
			DurationMS: time.Since(start).Milliseconds(),
		}
		if err != nil {
			ev.Error = err.Error()
			_ = telemetry.Append(s.vault.Root(), ev)
			return toolError("检索失败: " + err.Error())
		}
		ev.Hits = len(res.Hits)
		ev.Hit = len(res.Hits) > 0
		_ = telemetry.Append(s.vault.Root(), ev)
		return toolJSON(res)

	case "memory_read":
		start := time.Now()
		var args struct {
			ID             string `json:"id"`
			IncludeHistory bool   `json:"include_history"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.ID) == "" {
			return toolError("必须提供有效的卡片 id")
		}
		res, err := s.vault.ReadCard(s.allowedScope, args.ID, args.IncludeHistory)
		ev := telemetry.Event{
			Kind:       "mcp_read",
			Client:     s.client,
			Project:    s.lockedProject,
			CardID:     strings.TrimSpace(args.ID),
			DurationMS: time.Since(start).Milliseconds(),
		}
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrAccessDenied) {
				ev.Error = "not_found_or_denied"
				_ = telemetry.Append(s.vault.Root(), ev)
				return toolError(fmt.Sprintf("未在当前授权范围（%s）找到卡片 %s", strings.Join(s.allowedScope, "+"), args.ID))
			}
			ev.Error = err.Error()
			_ = telemetry.Append(s.vault.Root(), ev)
			return toolError("读取失败: " + err.Error())
		}
		ev.Hit = true
		_ = telemetry.Append(s.vault.Root(), ev)
		return toolJSON(res)

	case "memory_record":
		start := time.Now()
		var args struct {
			Type       string `json:"type"`
			TopicKey   string `json:"topic_key"`
			Title      string `json:"title"`
			Conclusion string `json:"conclusion"`
			Reason     string `json:"reason"`
			Excluded   string `json:"excluded"`
			Maturity   string `json:"maturity"`
			Supersede  bool   `json:"supersede"`
			Scope      string `json:"scope"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return toolError("参数解析失败: " + err.Error())
		}
		if strings.TrimSpace(args.Title) == "" || strings.TrimSpace(args.Conclusion) == "" {
			return toolError("title 与 conclusion 不能为空")
		}
		targetProj := s.lockedProject
		if strings.EqualFold(args.Scope, "personal") {
			targetProj = "personal"
		}
		topicKey, topicRedacted := ingest.Redact(strings.TrimSpace(args.TopicKey))
		if topicRedacted > 0 || strings.Contains(store.NormalizeTopicKey(topicKey), "redacted") {
			topicKey = ""
		}
		title, _ := ingest.Redact(strings.TrimSpace(args.Title))
		concl, _ := ingest.Redact(strings.TrimSpace(args.Conclusion))
		reason, _ := ingest.Redact(strings.TrimSpace(args.Reason))
		excl, _ := ingest.Redact(strings.TrimSpace(args.Excluded))
		mat := args.Maturity
		if strings.TrimSpace(mat) == "" {
			mat = "confirmed"
		}
		card, err := s.vault.UpsertCard(store.Card{
			Project:    targetProj,
			TopicKey:   topicKey,
			Type:       store.NormalizeCardType(args.Type),
			Maturity:   store.NormalizeMaturity(mat),
			Title:      title,
			Conclusion: concl,
			Reason:     reason,
			Excluded:   excl,
			Sources:    []string{"mcp:manual"},
		}, args.Supersede, time.Now().UTC())
		ev := telemetry.Event{
			Kind:       "mcp_record",
			Client:     s.client,
			Project:    targetProj,
			DurationMS: time.Since(start).Milliseconds(),
		}
		if err != nil {
			ev.Error = err.Error()
			_ = telemetry.Append(s.vault.Root(), ev)
			return toolError("写入知识卡失败: " + err.Error())
		}
		ev.CardID = card.ID
		ev.Action = card.LastAction
		ev.Hit = true
		_ = telemetry.Append(s.vault.Root(), ev)
		return toolJSON(map[string]any{
			"id":         card.ID,
			"project":    card.Project,
			"topic_key":  card.TopicKey,
			"supersedes": card.Supersedes,
			"file_path":  card.FilePath,
		})

	default:
		return toolError("未知工具: " + name)
	}
}

func toolJSON(v any) map[string]any {
	b, _ := json.MarshalIndent(v, "", "  ")
	return map[string]any{
		"content": []map[string]any{
			{
				"type": "text",
				"text": string(b),
			},
		},
	}
}

func toolError(msg string) map[string]any {
	return map[string]any{
		"isError": true,
		"content": []map[string]any{
			{
				"type": "text",
				"text": msg,
			},
		},
	}
}
