package ingest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type SessionRecord struct {
	SessionID  string
	Source     string
	CWD        string
	StartedAt  time.Time
	IsSubagent bool
	Turns      []Turn
}

type Turn struct {
	UserText     string
	FinalAnswer  string
	TouchedFiles []string
}

const maxTranscriptLine = 1 << 20

type fields map[string]json.RawMessage

func (f fields) str(keys ...string) string {
	for _, key := range keys {
		var value string
		if json.Unmarshal(f[key], &value) == nil && value != "" {
			return value
		}
	}
	return ""
}

func (f fields) object(key string) fields {
	var value fields
	_ = json.Unmarshal(f[key], &value)
	return value
}

func content(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) == nil {
		return value
	}
	var blocks []fields
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, block := range blocks {
		switch block.str("type") {
		case "", "text", "input_text", "output_text":
			parts = append(parts, block.str("text", "content"))
		}
	}
	return strings.Join(parts, "\n")
}

// ParseTranscript reads a local JSONL transcript and retains conversational turns.
func ParseTranscript(path string) (*SessionRecord, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	name := filepath.Base(path)
	record := &SessionRecord{SessionID: strings.TrimSuffix(name, filepath.Ext(name))}
	if strings.HasPrefix(name, "agent-") || strings.Contains(filepath.ToSlash(path), "/subagents/") {
		record.IsSubagent = true
	}
	switch {
	case strings.HasPrefix(name, "rollout-"):
		record.Source = "codex"
	case name == "transcript.jsonl" || name == "transcript_full.jsonl":
		record.Source = "antigravity"
		dir := filepath.Dir(path)
		if filepath.Base(dir) == "logs" && filepath.Base(filepath.Dir(dir)) == ".system_generated" {
			record.SessionID = filepath.Base(filepath.Dir(filepath.Dir(dir)))
		} else {
			record.SessionID = filepath.Base(dir)
		}
	}
	parser := transcriptParser{record: record}
	reader := bufio.NewReaderSize(file, 32<<10)
	var line []byte
	var oversized bool
	var validLines int
	var firstErr error
	for number := 1; ; {
		chunk, more, err := reader.ReadLine()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read transcript: %w", err)
		}
		if !oversized && len(line)+len(chunk) <= maxTranscriptLine {
			line = append(line, chunk...)
		} else {
			oversized = true
		}
		if more {
			continue
		}
		if !oversized && strings.TrimSpace(string(line)) != "" {
			var row fields
			if err := json.Unmarshal(line, &row); err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("transcript line %d: %w", number, err)
				}
			} else {
				validLines++
				parser.consume(row)
			}
		}
		line = line[:0]
		oversized = false
		number++
	}
	parser.flush()
	if validLines == 0 && firstErr != nil {
		return nil, firstErr
	}
	return record, nil
}

type transcriptParser struct {
	record *SessionRecord
	turn   Turn
}

func (p *transcriptParser) flush() {
	if p.turn.UserText != "" || p.turn.FinalAnswer != "" {
		p.record.Turns = append(p.record.Turns, p.turn)
	}
	p.turn = Turn{}
}

func (p *transcriptParser) metadata(row fields, session bool) {
	var sidechain bool
	if json.Unmarshal(row["isSidechain"], &sidechain) == nil && sidechain {
		p.record.IsSubagent = true
	}
	if row.str("parentConversationId", "parent_thread_id", "parentThreadId") != "" {
		p.record.IsSubagent = true
	}
	source := row.object("source")
	if strings.TrimSpace(source.str("subagent")) != "" || len(source.object("subagent")) > 0 {
		p.record.IsSubagent = true
	}
	if id := row.str("session_id", "sessionId", "conversationId"); id != "" {
		p.record.SessionID = id
	} else if session && row.str("id") != "" {
		p.record.SessionID = row.str("id")
	}
	if cwd := row.str("cwd", "workspaceRoot", "workingDirectory"); cwd != "" && p.record.CWD == "" {
		p.record.CWD, _ = Redact(cwd)
	}
	if p.record.StartedAt.IsZero() {
		p.record.StartedAt, _ = time.Parse(time.RFC3339Nano, row.str("startedAt", "started_at", "timestamp", "created_at"))
	}
}

func (p *transcriptParser) consume(row fields) {
	kind := row.str("type")
	payload := row.object("payload")
	switch kind {
	case "session_meta", "turn_context", "response_item", "event_msg":
		p.record.Source = "codex"
	case "user", "assistant":
		if p.record.Source == "" && (row.object("message") != nil || row.str("sessionId") != "") {
			p.record.Source = "claude"
		}
	}
	p.metadata(row, kind == "session" || kind == "session_start")
	p.metadata(payload, kind == "session_meta")

	switch kind {
	case "response_item":
		p.message(payload, payload.str("role"))
	case "event_msg":
		switch payload.str("type") {
		case "user_message":
			p.add("user", payload.str("message"))
		case "agent_message":
			if payload.str("phase") != "commentary" {
				p.add("assistant", payload.str("message"))
			}
		case "task_complete":
			if p.turn.FinalAnswer == "" {
				p.add("assistant", payload.str("last_agent_message"))
			}
			p.flush()
		case "patch_apply_end":
			var names []string
			for name := range payload.object("changes") {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				p.touch(name)
			}
		}
	case "tool_result", "tool_output", "GENERIC":
	case "SYSTEM_MESSAGE":
		p.record.Source = "antigravity"
		if p.record.CWD == "" {
			if ws := ExtractAntigravityWorkspace(row.str("content")); ws != "" {
				p.record.CWD, _ = Redact(ws)
			}
		}
	case "USER_INPUT":
		p.record.Source = "antigravity"
		p.add("user", row.str("content"))
	case "PLANNER_RESPONSE":
		p.record.Source = "antigravity"
		var calls []fields
		_ = json.Unmarshal(row["tool_calls"], &calls)
		for _, call := range calls {
			args := call.object("args")
			p.touch(args.str("Path", "file_path"))
		}
		p.add("assistant", row.str("content"))
	default:
		role := row.str("role")
		if role == "" {
			role = kind
		}
		if message := row.object("message"); message != nil {
			if message.str("role") != "" {
				role = message.str("role")
			}
			p.message(message, role)
		} else {
			p.message(row, role)
		}
	}
}

func (p *transcriptParser) message(row fields, role string) {
	if role == "model" {
		role = "assistant"
	}
	if row.str("phase") != "commentary" {
		value := content(row["content"])
		if value == "" {
			value = row.str("text", "message")
		}
		p.add(role, value)
	}
	var blocks []fields
	_ = json.Unmarshal(row["content"], &blocks)
	for _, block := range blocks {
		if block.str("type") == "tool_use" {
			p.touch(block.object("input").str("file_path"))
		}
	}
	if row.str("type") == "function_call" {
		var args fields
		_ = json.Unmarshal([]byte(row.str("arguments")), &args)
		p.touch(args.str("file_path"))
		p.patch(args.str("patch", "input"))
	}
	if row.str("type") == "custom_tool_call" && row.str("name") == "apply_patch" {
		p.patch(row.str("input"))
	}
	var files []string
	_ = json.Unmarshal(row["touchedFiles"], &files)
	for _, name := range files {
		p.touch(name)
	}
}

func (p *transcriptParser) patch(patch string) {
	for _, line := range strings.Split(patch, "\n") {
		for _, prefix := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: ", "*** Move to: "} {
			if strings.HasPrefix(line, prefix) {
				p.touch(strings.TrimPrefix(line, prefix))
			}
		}
	}
}

func (p *transcriptParser) touch(name string) {
	name, _ = Redact(strings.TrimSpace(name))
	if name == "" {
		return
	}
	for _, existing := range p.turn.TouchedFiles {
		if name == existing {
			return
		}
	}
	p.turn.TouchedFiles = append(p.turn.TouchedFiles, name)
}

func (p *transcriptParser) add(role, value string) {
	if role == "user" {
		if IsDelegatedSubagentPrompt(value) && len(p.record.Turns) == 0 && p.turn.UserText == "" {
			p.record.IsSubagent = true
		}
		value = CleanUserPrompt(value)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	value, _ = Redact(value)
	switch role {
	case "user":
		if p.turn.UserText == value && p.turn.FinalAnswer == "" {
			return
		}
		p.flush()
		p.turn.UserText = value
	case "assistant":
		if p.turn.FinalAnswer == value || strings.HasSuffix(p.turn.FinalAnswer, "\n\n"+value) {
			return
		}
		if p.turn.FinalAnswer != "" {
			p.turn.FinalAnswer += "\n\n"
		}
		p.turn.FinalAnswer += value
	}
}
