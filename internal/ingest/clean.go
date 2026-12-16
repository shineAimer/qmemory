package ingest

import "strings"

// CleanUserPrompt strips injected system boilerplate (AGENTS.md, <t3_code_instructions>,
// <environment_context>, <USER_REQUEST>, <ADDITIONAL_METADATA>) so only the user's real prompt remains.
func CleanUserPrompt(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Pure boilerplate system injections in Codex / T3
	for _, prefix := range []string{
		"# AGENTS.md",
		"<environment_context>",
		"<permissions",
		"<collaboration_mode>",
		"<subagent_notification>",
		"<command_sessions>",
		"<app-context>",
		"<multi_agent_",
	} {
		if strings.HasPrefix(s, prefix) {
			return ""
		}
	}

	// Unwrap Antigravity <USER_REQUEST> ... </USER_REQUEST>
	if strings.HasPrefix(s, "<USER_REQUEST>") {
		s = strings.TrimPrefix(s, "<USER_REQUEST>")
		if idx := strings.LastIndex(s, "</USER_REQUEST>"); idx >= 0 {
			s = s[:idx]
		}
		s = strings.TrimSpace(s)
	}

	// Strip <ADDITIONAL_METADATA> or <USER_SETTINGS_CHANGE> trailers
	for _, trailer := range []string{"<ADDITIONAL_METADATA>", "<USER_SETTINGS_CHANGE>", "<SYSTEM_MESSAGE>"} {
		if idx := strings.Index(s, trailer); idx >= 0 {
			s = strings.TrimSpace(s[:idx])
		}
	}

	// If <user_request>...</user_request> is nested inside T3 wrapper, extract just the inner user request!
	if start := strings.Index(s, "<user_request>"); start >= 0 {
		inner := s[start+len("<user_request>"):]
		if end := strings.Index(inner, "</user_request>"); end >= 0 {
			inner = inner[:end]
		}
		return strings.TrimSpace(inner)
	}

	// Strip <t3_code_instructions>...</t3_code_instructions> block if present
	if start := strings.Index(s, "<t3_code_instructions>"); start >= 0 {
		if end := strings.Index(s, "</t3_code_instructions>"); end > start {
			s = strings.TrimSpace(s[:start] + "\n" + s[end+len("</t3_code_instructions>"):])
		}
	}
	if start := strings.Index(s, "<runtime_info>"); start >= 0 {
		if end := strings.Index(s, "</runtime_info>"); end > start {
			s = strings.TrimSpace(s[:start] + "\n" + s[end+len("</runtime_info>"):])
		}
	}
	// Skip delegated task completion echo lines if needed? Keep them concise or leave as context.
	return strings.TrimSpace(s)
}

// IsDelegatedSubagentPrompt reports whether an initial user message was machine-dispatched
// to a child/subagent thread rather than authored directly by the human user.
func IsDelegatedSubagentPrompt(raw string) bool {
	s := strings.TrimSpace(raw)
	for _, marker := range []string{
		"[T3 Code: the agent in T3 thread",
		"[T3 Code: this message came through T3 Code's tools",
		"Act as the implementation sub-agent",
		"You are a sub-agent spawned by",
	} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// ExtractAntigravityWorkspace extracts `Command Working Directory: /...` or `Active Workspaces:\n- /...`
// from Antigravity's initial SYSTEM_MESSAGE block.
func ExtractAntigravityWorkspace(sysContent string) string {
	for _, line := range strings.Split(sysContent, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Command Working Directory:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "Command Working Directory:"))
		}
	}
	lines := strings.Split(sysContent, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == "Active Workspaces:" && i+1 < len(lines) {
			next := strings.TrimSpace(lines[i+1])
			if strings.HasPrefix(next, "- ") {
				return strings.TrimSpace(strings.TrimPrefix(next, "- "))
			}
		}
	}
	return ""
}
