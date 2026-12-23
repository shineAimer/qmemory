package store

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// CardType classifies the 4 high-value knowledge categories.
type CardType string

const (
	TypeDecision   CardType = "decision"   // 重要决定及原因
	TypeBugfix     CardType = "bugfix"     // 故障根因与解法
	TypeCorrection CardType = "correction" // 用户纠正的业务认知或偏好
	TypeRule       CardType = "rule"       // 后续必须遵守的工程/业务规则
)

// CardStatus tracks active vs superseded knowledge.
type CardStatus string

const (
	StatusActive     CardStatus = "active"
	StatusSuperseded CardStatus = "superseded"
)

// CardMaturity prevents elevating casual ideas to verified production truth.
type CardMaturity string

const (
	MaturityDiscussed   CardMaturity = "discussed"
	MaturityConfirmed   CardMaturity = "confirmed"
	MaturityImplemented CardMaturity = "implemented"
	MaturityVerified    CardMaturity = "verified"
)

// Card represents a single semi-structured Markdown knowledge file.
type Card struct {
	ID           string       `json:"id"`
	Project      string       `json:"project"`
	TopicKey     string       `json:"topic_key"`
	Type         CardType     `json:"type"`
	Status       CardStatus   `json:"status"`
	Maturity     CardMaturity `json:"maturity"`
	Title        string       `json:"title"`
	ValidFrom    string       `json:"valid_from"`
	ValidUntil   string       `json:"valid_until,omitempty"`
	Supersedes   string       `json:"supersedes,omitempty"`
	SupersededBy string       `json:"superseded_by,omitempty"`
	Tags         []string     `json:"tags,omitempty"`
	Sources      []string     `json:"sources,omitempty"`
	UpdatedAt    string       `json:"updated_at"`
	Pinned       bool         `json:"pinned,omitempty"`

	// TargetSupersedeID is a request hint, never part of persisted history.
	TargetSupersedeID string `yaml:"-" json:"-"`

	// Summary is the indexed excerpt for metadata-only snapshots.
	Summary string `json:"summary,omitempty"`

	// Structured body sections (or raw body when user edits file freely)
	Conclusion string `json:"conclusion,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Excluded   string `json:"excluded,omitempty"`
	Quote      string `json:"quote,omitempty"`
	ExtraBody  string `json:"extra_body,omitempty"`
	RawBody    string `json:"raw_body,omitempty"`
	FilePath   string `json:"file_path,omitempty"`
	LastAction string `json:"last_action,omitempty"`
}

// HeadingChunk represents a heading-scoped segment of a Markdown card (inspired by tobi/qmd).
type HeadingChunk struct {
	Heading string
	Content string
}

var nonSlugRe = regexp.MustCompile(`[^a-z0-9\p{Han}_-]+`)

// NormalizeTopicKey turns an arbitrary topic key into a clean stable slug path.
func NormalizeTopicKey(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "\\", "/")
	parts := strings.Split(s, "/")
	var clean []string
	for _, p := range parts {
		p = nonSlugRe.ReplaceAllString(strings.TrimSpace(p), "-")
		p = strings.Trim(p, "-")
		if p != "" {
			clean = append(clean, p)
		}
	}
	if len(clean) == 0 {
		return "general"
	}
	res := strings.Join(clean, "/")
	if len([]rune(res)) > 80 {
		r := []rune(res)
		res = string(r[:80])
	}
	return res
}

// GenerateCardID creates a deterministic-style short readable ID like DEC-20261216-8f3a.
func GenerateCardID(ct CardType, project, topicKey string, t time.Time) string {
	prefix := "MEM"
	switch ct {
	case TypeDecision:
		prefix = "DEC"
	case TypeBugfix:
		prefix = "BUG"
	case TypeCorrection:
		prefix = "COR"
	case TypeRule:
		prefix = "RUL"
	}
	if t.IsZero() {
		t = time.Now().UTC()
	}
	h := sha1.Sum([]byte(fmt.Sprintf("%s|%s|%d", project, topicKey, t.UnixNano())))
	short := hex.EncodeToString(h[:])[:6]
	return fmt.Sprintf("%s-%s-%s", prefix, t.UTC().Format("20060102"), short)
}

// SafeFilename builds `<ID>-<topic-slug>.md`.
func SafeFilename(id, topicKey string) string {
	slug := strings.ReplaceAll(NormalizeTopicKey(topicKey), "/", "-")
	runes := []rune(slug)
	if len(runes) > 40 {
		slug = string(runes[:40])
	}
	slug = strings.Trim(slug, "-")
	if slug == "" {
		return id + ".md"
	}
	return id + "-" + slug + ".md"
}

// NormalizeCardType coerces unknown types into valid CardType values.
func NormalizeCardType(s string) CardType {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "decision":
		return TypeDecision
	case "bugfix", "bug", "issue", "experience":
		return TypeBugfix
	case "correction", "preference":
		return TypeCorrection
	case "rule", "constraint":
		return TypeRule
	default:
		return TypeDecision
	}
}

// HasPinnedTag reports whether a card's tags mark it as pinned for priority L1 visibility.
func HasPinnedTag(tags []string) bool {
	for _, t := range tags {
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "pinned", "pin", "置顶", "核心":
			return true
		}
	}
	return false
}

var progressReport = regexp.MustCompile(
	`(已(全部|正式|顺利)?(落地|完成|上线|交付|完工|补齐|实测通过|真机验证|验证通过|通过回归(测试)?|完成回归(测试)?)|回归(测试)?已?通过|排期已?顺延)` +
		`([，,、 ]*(并|且)?已?(落地|完成|上线|补齐|实测通过|真机验证|验证通过|通过回归(测试)?|回归(测试)?通过))*[。.!！]*$`)

// IsProgressNoiseTitle recognizes completion reports only. A decision with
// rationale, constraints or a rejected alternative is worth keeping.
func IsProgressNoiseTitle(cardType CardType, title, excluded string) bool {
	if cardType != TypeDecision || strings.TrimSpace(excluded) != "" {
		return false
	}
	title = strings.TrimSpace(title)
	for _, marker := range []string{
		"避免", "禁止", "原因", "根因", "弃用", "必须", "不得", "仅限", "改为", "采用",
		"约束", "不再", "因为", "防止", "状态", "标记", "不能", "要求", "改用", "决定",
	} {
		if strings.Contains(title, marker) {
			return false
		}
	}
	return progressReport.MatchString(title)
}

// NormalizeMaturity coerces unknown maturity strings safely (defaulting conservatively to discussed).
func NormalizeMaturity(s string) CardMaturity {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "verified":
		return MaturityVerified
	case "implemented":
		return MaturityImplemented
	case "confirmed":
		return MaturityConfirmed
	default:
		return MaturityDiscussed
	}
}

// FormatCardMarkdown renders a Card into human-friendly, git-diffable Markdown with YAML frontmatter.
func FormatCardMarkdown(c *Card) string {
	var b strings.Builder
	b.WriteString("---\n")
	writeKV(&b, "id", c.ID)
	writeKV(&b, "project", c.Project)
	writeKV(&b, "topic_key", c.TopicKey)
	writeKV(&b, "type", string(c.Type))
	if c.Status == "" {
		c.Status = StatusActive
	}
	writeKV(&b, "status", string(c.Status))
	if c.Maturity == "" {
		c.Maturity = MaturityConfirmed
	}
	writeKV(&b, "maturity", string(c.Maturity))
	writeKV(&b, "valid_from", c.ValidFrom)
	if c.ValidUntil != "" {
		writeKV(&b, "valid_until", c.ValidUntil)
	}
	if c.Supersedes != "" {
		writeKV(&b, "supersedes", c.Supersedes)
	}
	if c.SupersededBy != "" {
		writeKV(&b, "superseded_by", c.SupersededBy)
	}
	writeList(&b, "tags", c.Tags)
	writeList(&b, "sources", c.Sources)
	writeKV(&b, "updated_at", c.UpdatedAt)
	b.WriteString("---\n\n")

	if strings.TrimSpace(c.RawBody) != "" && c.Conclusion == "" {
		b.WriteString(strings.TrimSpace(c.RawBody))
		b.WriteString("\n")
		return b.String()
	}

	title := strings.TrimSpace(c.Title)
	if title == "" {
		title = c.TopicKey
	}
	b.WriteString("# " + title + "\n\n")

	b.WriteString("## 要点\n")
	if strings.TrimSpace(c.Conclusion) != "" {
		b.WriteString("- [结论] " + singleLine(c.Conclusion) + "\n")
	}
	if strings.TrimSpace(c.Reason) != "" {
		b.WriteString("- [原因] " + singleLine(c.Reason) + "\n")
	}
	if strings.TrimSpace(c.Excluded) != "" {
		b.WriteString("- [已排除/踩坑] " + singleLine(c.Excluded) + "\n")
	}
	if strings.TrimSpace(c.Quote) != "" {
		b.WriteString("- [原文依据] " + singleLine(c.Quote) + "\n")
	}
	if c.Supersedes != "" {
		b.WriteString(fmt.Sprintf("- [演进关联] 替代旧卡 [[%s]]\n", c.Supersedes))
	}
	if c.SupersededBy != "" {
		b.WriteString(fmt.Sprintf("- [演进关联] 已被新卡 [[%s]] 替代\n", c.SupersededBy))
	}
	if extra := strings.TrimSpace(c.ExtraBody); extra != "" {
		b.WriteString("\n" + extra + "\n")
	}
	return b.String()
}

// ParseCardMarkdown parses a Markdown knowledge card back into a Card struct.
// Hand-edited Markdown files without full structured bullets remain 100% supported via RawBody.
func ParseCardMarkdown(raw string, fallbackID, fallbackProject string) *Card {
	c := &Card{
		ID:       fallbackID,
		Project:  fallbackProject,
		Status:   StatusActive,
		Maturity: MaturityConfirmed,
		Type:     TypeDecision,
	}

	body := raw
	trimmed := strings.TrimLeft(raw, "\ufeff\r\n ")
	if strings.HasPrefix(trimmed, "---\n") || strings.HasPrefix(trimmed, "---\r\n") {
		rest := trimmed[3:]
		rest = strings.TrimLeft(rest, "\r\n")
		endIdx := strings.Index(rest, "\n---")
		if endIdx >= 0 {
			fm := rest[:endIdx]
			after := rest[endIdx+4:]
			if nl := strings.IndexByte(after, '\n'); nl >= 0 {
				body = after[nl+1:]
			} else {
				body = ""
			}
			parseFrontmatter(fm, c)
		}
	}

	c.RawBody = strings.TrimSpace(body)
	var extraLines []string
	sawTitle := false
	for _, line := range strings.Split(c.RawBody, "\n") {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "# ") && !sawTitle {
			sawTitle = true
			if c.Title == "" {
				c.Title = strings.TrimSpace(strings.TrimPrefix(s, "# "))
			}
			continue
		}
		if s == "## 要点" {
			continue
		}
		if strings.HasPrefix(s, "- [结论]") {
			c.Conclusion = strings.TrimSpace(strings.TrimPrefix(s, "- [结论]"))
		} else if strings.HasPrefix(s, "- [原因]") {
			c.Reason = strings.TrimSpace(strings.TrimPrefix(s, "- [原因]"))
		} else if strings.HasPrefix(s, "- [已排除/踩坑]") {
			c.Excluded = strings.TrimSpace(strings.TrimPrefix(s, "- [已排除/踩坑]"))
		} else if strings.HasPrefix(s, "- [原文依据]") {
			c.Quote = strings.TrimSpace(strings.TrimPrefix(s, "- [原文依据]"))
		} else if strings.HasPrefix(s, "- [演进关联]") {
			continue
		} else {
			extraLines = append(extraLines, line)
		}
	}
	c.ExtraBody = strings.TrimSpace(strings.Join(extraLines, "\n"))
	if c.Title == "" {
		c.Title = c.ID
	}
	if c.TopicKey == "" {
		c.TopicKey = NormalizeTopicKey(c.Title)
	}
	return c
}

// SummaryLine extracts a single concise line for L1 INDEX.md and L2 search snippets.
func (c *Card) SummaryLine() string {
	if c.Conclusion != "" {
		return truncateRunes(c.Conclusion, 90)
	}
	for _, line := range strings.Split(c.RawBody, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		s = strings.TrimPrefix(s, "- ")
		return truncateRunes(s, 90)
	}
	return truncateRunes(c.Title, 90)
}

// SplitMarkdownChunks splits Markdown body along `#` / `##` / `###` heading boundaries.
func SplitMarkdownChunks(title, body string) []HeadingChunk {
	lines := strings.Split(strings.TrimSpace(body), "\n")
	var chunks []HeadingChunk
	curHeading := title
	var curLines []string

	flush := func() {
		txt := strings.TrimSpace(strings.Join(curLines, "\n"))
		if txt != "" {
			chunks = append(chunks, HeadingChunk{
				Heading: curHeading,
				Content: txt,
			})
		}
		curLines = nil
	}

	for _, line := range lines {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "# ") || strings.HasPrefix(s, "## ") || strings.HasPrefix(s, "### ") {
			flush()
			curHeading = strings.TrimLeft(s, "# ")
			continue
		}
		curLines = append(curLines, line)
	}
	flush()
	if len(chunks) == 0 && strings.TrimSpace(title) != "" {
		chunks = append(chunks, HeadingChunk{Heading: title, Content: title})
	}
	return chunks
}

func parseFrontmatter(fm string, c *Card) {
	for _, line := range strings.Split(fm, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = unquoteYAML(strings.TrimSpace(v))
		switch k {
		case "id":
			if v != "" {
				c.ID = v
			}
		case "project":
			if v != "" {
				c.Project = v
			}
		case "topic_key":
			c.TopicKey = NormalizeTopicKey(v)
		case "type":
			c.Type = NormalizeCardType(v)
		case "status":
			if strings.EqualFold(v, "superseded") {
				c.Status = StatusSuperseded
			} else {
				c.Status = StatusActive
			}
		case "maturity":
			c.Maturity = NormalizeMaturity(v)
		case "title":
			c.Title = v
		case "valid_from":
			c.ValidFrom = v
		case "valid_until":
			c.ValidUntil = v
		case "supersedes":
			c.Supersedes = v
		case "superseded_by":
			c.SupersededBy = v
		case "tags":
			c.Tags = parseYAMLList(v)
			c.Pinned = HasPinnedTag(c.Tags)
		case "sources":
			c.Sources = parseYAMLList(v)
		case "updated_at":
			c.UpdatedAt = v
		}
	}
}

func writeKV(b *strings.Builder, k, v string) {
	b.WriteString(k + ": " + quoteYAML(v) + "\n")
}

func writeList(b *strings.Builder, k string, items []string) {
	if len(items) == 0 {
		b.WriteString(k + ": []\n")
		return
	}
	var quoted []string
	seen := make(map[string]bool)
	for _, it := range items {
		it = strings.TrimSpace(it)
		if it == "" || seen[it] {
			continue
		}
		seen[it] = true
		quoted = append(quoted, quoteYAML(it))
	}
	b.WriteString(k + ": [" + strings.Join(quoted, ", ") + "]\n")
}

func quoteYAML(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	if s == "" {
		return `""`
	}
	if strings.ContainsAny(s, `:#[]{}",`) || strings.HasPrefix(s, " ") || strings.HasSuffix(s, " ") {
		escaped := strings.ReplaceAll(s, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		return `"` + escaped + `"`
	}
	return s
}

func unquoteYAML(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		inner := s[1 : len(s)-1]
		inner = strings.ReplaceAll(inner, `\"`, `"`)
		inner = strings.ReplaceAll(inner, `\\`, `\`)
		return inner
	}
	return s
}

func parseYAMLList(s string) []string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		v := unquoteYAML(strings.TrimSpace(part))
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func singleLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, limit int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= limit {
		return string(r)
	}
	return string(r[:limit]) + "…"
}

// editedMarkdown preserves custom frontmatter fields, comments and the
// original Markdown body, including files that have no frontmatter yet.
func editedMarkdown(raw, field, value, updatedAt string) string {
	newline := "\n"
	if strings.Contains(raw, "\r\n") {
		newline = "\r\n"
	}
	fields := "updated_at: " + quoteYAML(updatedAt) + newline
	if value != "" {
		fields = field + ": " + quoteYAML(value) + newline + fields
	}
	trimmed := strings.TrimLeft(raw, "\ufeff\r\n ")
	first, rest, _ := strings.Cut(trimmed, "\n")
	if strings.TrimSuffix(first, "\r") == "---" {
		var b strings.Builder
		b.WriteString(raw[:len(raw)-len(rest)])
		for len(rest) > 0 {
			line, after, _ := strings.Cut(rest, "\n")
			if strings.TrimSuffix(line, "\r") == "---" {
				b.WriteString(fields)
				b.WriteString(rest)
				return b.String()
			}
			key, _, ok := strings.Cut(line, ":")
			key = strings.TrimSpace(key)
			if !ok || (key != field && key != "updated_at") {
				b.WriteString(rest[:len(rest)-len(after)])
			}
			rest = after
		}
	}
	return "---" + newline + fields + "---" + newline + raw
}
