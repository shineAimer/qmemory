package store

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"qmemory/internal/ingest"
)

type RecallHit struct {
	ID           string       `json:"id"`
	Project      string       `json:"project"`
	TopicKey     string       `json:"topic_key"`
	Type         CardType     `json:"type"`
	Maturity     CardMaturity `json:"maturity"`
	Title        string       `json:"title"`
	Conclusion   string       `json:"conclusion"`
	Score        float64      `json:"score"`
	MatchedTerms []string     `json:"matched_terms"`
}

type RecallResponse struct {
	Scope  []string    `json:"scope"`
	Prompt string      `json:"prompt"`
	Terms  []string    `json:"terms"`
	Hits   []RecallHit `json:"hits"`
}

var recallWords = regexp.MustCompile(`\p{Han}+|[a-zA-Z0-9]+(?:[_\-.][a-zA-Z0-9]+)*`)
var recallFiller = regexp.MustCompile(`(?i)哈[哈]+|嘿[嘿]+|你好|您好|早上好|晚上好|早安|晚安|中午好|大家好|在吗|在不在|吃饭了吗|今天天气|天气怎么样|聊聊天|聊聊|聊天|最近|怎么样|谢谢|感谢|辛苦了|辛苦|麻烦|请问|能不能|可不可以|可以的|可以|帮我|帮忙|我想|看一看|看一下|一下|看看|为什么|什么|如何|怎么|哪些|之前|上次|这个|那个|好的|没问题|再见|继续推进|继续吧|继续|推进|开始吧|开始|按优先级|直接来|搞起|先做|再试一次|试一下|试试`)
var recallStopWords = strings.Fields("a an the and or but of for to in on at by with from as is are was were be been being do does did can could would should will may i me my we our you your it its they them this that these those there here how why what when where which who please help thanks thank hello hi hey bye yes yeah yep nope ok okay good morning afternoon evening night fine well doing today nice meet see again everyone just some about look into tell show check find fix need want like know get got make redacted")

func recallPromptTerms(prompt string) ([]string, map[string]bool) {
	terms := make([]string, 0, 24)
	strong := make(map[string]bool)
	seen := make(map[string]bool)
	for _, word := range recallStopWords {
		seen[word] = true
	}
	add := func(term string, precise bool) {
		if !seen[term] && len(terms) < 24 {
			terms = append(terms, term)
			seen[term] = true
			strong[term] = precise
		}
	}
	for _, raw := range recallWords.FindAllString(recallFiller.ReplaceAllString(prompt, " "), -1) {
		runes := []rune(raw)
		if isCJK(runes[0]) {
			for i := 0; i+1 < len(runes); i++ {
				add(string(runes[i:i+2]), false)
			}
			continue
		}
		term := strings.ToLower(raw)
		digits := strings.IndexFunc(raw, unicode.IsDigit) >= 0
		if strings.Trim(raw, "0123456789") == "" && (len(raw) != 3 || raw[0] < '4' || raw[0] > '5') {
			continue
		}
		if len(raw) >= 2 {
			precise := digits || strings.ContainsAny(raw, "_-.") || len(splitCodeIdentifier(raw)) > 1 ||
				(len(raw) >= 3 && raw == strings.ToUpper(raw)) || term == "etimeout" || term == "etimedout" || term == "unexpectedeof"
			add(term, precise)
		}
	}
	return terms, strong
}

type recallCandidate struct {
	hit      RecallHit
	rank     float64
	metadata map[string]bool
	body     map[string]bool
}

func recallTokenSet(tokens string) map[string]bool {
	set := make(map[string]bool)
	for _, token := range strings.Fields(tokens) {
		set[token] = true
	}
	return set
}

// RecommendForPrompt reads the current index snapshot within the allowed scope.
func (v *Vault) RecommendForPrompt(allowedProjects []string, prompt string, limit int) (*RecallResponse, error) {
	scope := sanitizeScope(allowedProjects)
	if len(scope) == 0 {
		return nil, ErrAccessDenied
	}
	if limit <= 0 {
		limit = 3
	}
	limit = min(limit, 5)
	prompt, _ = ingest.Redact(prompt)
	terms, strong := recallPromptTerms(prompt)
	resp := &RecallResponse{Scope: scope, Prompt: prompt, Terms: terms, Hits: []RecallHit{}}
	if len(terms) == 0 || (len(terms) == 1 && !strong[terms[0]]) {
		return resp, nil
	}

	literals := make([]string, 0, len(terms))
	for _, term := range terms {
		literals = append(literals, `"`+term+`"`)
	}
	args := []any{strings.Join(literals, " OR ")}
	for _, project := range scope {
		args = append(args, project)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(scope)), ",")
	rows, err := v.db.Query(fmt.Sprintf(`
SELECT c.id, c.project, c.topic_key, c.type, c.maturity, c.title, c.summary,
       chunks_fts.body_tokens, bm25(chunks_fts, 3.0, 1.0)
FROM chunks_fts
JOIN chunks ch ON ch.chunk_id = chunks_fts.rowid
JOIN cards c ON c.id = ch.card_id
WHERE chunks_fts MATCH ? AND c.status = 'active' AND c.project IN (%s)`, placeholders), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	candidates := make(map[string]*recallCandidate)
	for rows.Next() {
		var hit RecallHit
		var bodyTokens string
		var rank float64
		if err := rows.Scan(&hit.ID, &hit.Project, &hit.TopicKey, &hit.Type, &hit.Maturity, &hit.Title,
			&hit.Conclusion, &bodyTokens, &rank); err != nil {
			return nil, err
		}
		candidate := candidates[hit.ID]
		if candidate == nil {
			candidate = &recallCandidate{
				hit:      hit,
				metadata: recallTokenSet(TokenizeForFTS(hit.Title + " " + hit.TopicKey + " " + hit.Conclusion)),
				body:     make(map[string]bool),
			}
			candidates[hit.ID] = candidate
		}
		candidate.rank = max(candidate.rank, -rank)
		indexed := recallTokenSet(bodyTokens)
		for _, term := range terms {
			if indexed[term] {
				candidate.body[term] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for _, candidate := range candidates {
		hit := candidate.hit
		var precise bool
		var metadataMatches int
		for _, term := range terms {
			if candidate.metadata[term] {
				metadataMatches++
			}
			if candidate.metadata[term] || candidate.body[term] {
				hit.MatchedTerms = append(hit.MatchedTerms, term)
				precise = precise || strong[term]
			}
		}
		if !precise && !(len(hit.MatchedTerms) >= 2 && metadataMatches >= 1) && len(candidate.body) < 3 {
			continue
		}
		coverage := float64(len(hit.MatchedTerms)) / float64(len(terms))
		hit.Score = coverage * (1 + math.Log1p(candidate.rank)) * recallWeight(hit, scope[0])
		resp.Hits = append(resp.Hits, hit)
	}
	sort.Slice(resp.Hits, func(i, j int) bool {
		a, b := resp.Hits[i], resp.Hits[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		return a.ID < b.ID
	})
	resp.Hits = resp.Hits[:min(limit, len(resp.Hits))]
	return resp, nil
}

func recallWeight(hit RecallHit, primary string) float64 {
	weight := 0.65
	switch hit.Maturity {
	case MaturityVerified:
		weight = 1.35
	case MaturityImplemented:
		weight = 1.20
	case MaturityConfirmed:
		weight = 1.15
	}
	switch hit.Type {
	case TypeRule, TypeCorrection:
		weight *= 1.20
	case TypeBugfix:
		weight *= 1.10
	}
	if hit.Project == primary {
		weight *= 1.25
	}
	return weight
}

// FormatRecallContext renders concise, redacted context within the rune budget.
func FormatRecallContext(resp *RecallResponse, maxRunes int) string {
	if resp == nil || len(resp.Hits) == 0 {
		return ""
	}
	if maxRunes <= 0 {
		maxRunes = 520
	}
	var lines []string
	for _, hit := range resp.Hits {
		line := fmt.Sprintf("- [%s/%s · %s] %s", hit.Project, hit.ID, hit.Maturity, hit.Title)
		if hit.Conclusion != "" && hit.Conclusion != hit.Title {
			line += " — " + hit.Conclusion
		}
		clean, _ := ingest.Redact(line)
		lines = append(lines, singleLine(clean))
	}
	runes := []rune(strings.Join(lines, "\n"))
	if len(runes) > maxRunes {
		return string(runes[:maxRunes-1]) + "…"
	}
	return string(runes)
}
