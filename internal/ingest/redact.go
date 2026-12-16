package ingest

import "regexp"

var redactionRules = []*regexp.Regexp{
	regexp.MustCompile(`(?is)<private\b[^>]*>.*?(?:</private\s*>|$)`),
	regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`),
	regexp.MustCompile(`(?i)\b(?:mysql|postgres(?:ql)?|rediss?|mongodb(?:\+srv)?)(?:://)[^\s"'<>]+`),
	regexp.MustCompile(`(?i)\bbearer[ \t]+[A-Za-z0-9._~+/=-]+`),
	// Match camelCase, snake_case, and UPPER_CASE credential assignments (apiKey, api_key, accessKey, secret_key, authToken, password, etc.)
	regexp.MustCompile(`(?i)["']?\b[a-z0-9_.-]*(?:api_?key|access_?key|secret(?:_?key)?|auth_?token|token|pass(?:word|wd)|pwd|client_?secret|private_?key)[a-z0-9_.-]*["']?[ \t]*[:=][ \t]*(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;}"']+)`),
	// Standalone well-known vendor key formats (OpenAI/DeepSeek/Anthropic sk-, Google AIza, GitHub ghp_/github_pat_, AWS/Aliyun AKIA/LTAI, JWT)
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{6,}`),
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}`),
	regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`),
	regexp.MustCompile(`\b(?:AKIA|LTAI)[0-9A-Za-z]{12,}`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]*\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`),
	regexp.MustCompile(`\b[1-9][0-9]{16}[0-9Xx]\b`),
	regexp.MustCompile(`(?:\+86[ -]?)?\b1[3-9][0-9]{9}\b`),
}

// Redact replaces sensitive spans and returns the number of replacements.
func Redact(text string) (clean string, hits int) {
	for _, rule := range redactionRules {
		text = rule.ReplaceAllStringFunc(text, func(string) string {
			hits++
			return "[REDACTED]"
		})
	}
	return text, hits
}
