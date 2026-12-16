package store

import (
	"strings"
	"unicode"
)

// isCJK reports whether r is a Han/CJK ideograph.
func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r)
}

// TokenizeForFTS converts mixed Chinese + code text into space-separated tokens
// suitable for SQLite FTS5 unicode61 BM25 indexing:
//   - Preserves full code identifiers (e.g., "seed-481", "stored_card", "storedcard", "409")
//   - Splits camelCase, snake_case, and kebab-case into sub-tokens ("stored", "card", "seed", "481")
//   - Emits CJK bigrams + unigrams so multi-character Chinese terms rank higher via BM25
//     while single-character lookups still match.
func TokenizeForFTS(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	var out []string
	runes := []rune(text)
	n := len(runes)

	i := 0
	for i < n {
		r := runes[i]
		if isCJK(r) {
			start := i
			for i < n && isCJK(runes[i]) {
				i++
			}
			seq := runes[start:i]
			for _, cr := range seq {
				out = append(out, string(cr))
			}
			for j := 0; j+1 < len(seq); j++ {
				out = append(out, string(seq[j:j+2]))
			}
			continue
		}

		if !isCJK(r) && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			start := i
			for i < n && !isCJK(runes[i]) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]) || runes[i] == '_' || runes[i] == '-' || runes[i] == '.') {
				i++
			}
			raw := strings.Trim(string(runes[start:i]), "_-.")
			if raw == "" {
				continue
			}
			lower := strings.ToLower(raw)
			out = append(out, lower)

			// Split camelCase / snake_case / kebab-case / dot-separated identifiers
			parts := splitCodeIdentifier(raw)
			if len(parts) > 1 {
				for _, p := range parts {
					pl := strings.ToLower(p)
					if pl != "" && pl != lower {
						out = append(out, pl)
					}
				}
			}
			continue
		}
		i++
	}
	return strings.Join(out, " ")
}

// TokenizeQueryForFTS builds an FTS5 MATCH expression from a natural language query.
// It prioritizes bigrams and code identifiers (dropping redundant CJK unigrams when bigrams exist
// for that CJK span) and joins distinct terms with OR so BM25 ranks multi-term overlap highest.
func TokenizeQueryForFTS(query string) string {
	if strings.TrimSpace(query) == "" {
		return ""
	}
	var terms []string
	seen := make(map[string]bool)
	add := func(t string) {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] {
			return
		}
		// Strip any FTS5 special syntax chars
		cleaned := strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) || isCJK(r) || r == '_' || r == '-' || r == '.' {
				return r
			}
			return -1
		}, t)
		if cleaned == "" || seen[cleaned] {
			return
		}
		seen[cleaned] = true
		terms = append(terms, `"`+cleaned+`"`)
	}

	// Common Chinese filler particles in questions that add noise to OR queries
	stopBigrams := map[string]bool{
		"什么": true, "怎么": true, "如何": true, "为什么": true, "哪些": true,
		"之前": true, "上次": true, "那个": true, "这个": true, "一下": true,
	}

	runes := []rune(query)
	n := len(runes)
	i := 0
	for i < n {
		r := runes[i]
		if isCJK(r) {
			start := i
			for i < n && isCJK(runes[i]) {
				i++
			}
			seq := runes[start:i]
			if len(seq) == 1 {
				add(string(seq[0]))
			} else {
				addedBigram := false
				for j := 0; j+1 < len(seq); j++ {
					bg := string(seq[j : j+2])
					if !stopBigrams[bg] {
						add(bg)
						addedBigram = true
					}
				}
				if !addedBigram {
					for j := 0; j+1 < len(seq); j++ {
						add(string(seq[j : j+2]))
					}
				}
			}
			continue
		}
		if !isCJK(r) && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			start := i
			for i < n && !isCJK(runes[i]) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]) || runes[i] == '_' || runes[i] == '-' || runes[i] == '.') {
				i++
			}
			raw := strings.Trim(string(runes[start:i]), "_-.")
			if raw == "" {
				continue
			}
			add(strings.ToLower(raw))
			for _, p := range splitCodeIdentifier(raw) {
				if len(p) >= 2 {
					add(strings.ToLower(p))
				}
			}
			continue
		}
		i++
	}
	return strings.Join(terms, " OR ")
}

func splitCodeIdentifier(s string) []string {
	var parts []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			parts = append(parts, string(cur))
			cur = cur[:0]
		}
	}
	runes := []rune(s)
	for i, r := range runes {
		if r == '_' || r == '-' || r == '.' {
			flush()
			continue
		}
		if i > 0 && unicode.IsUpper(r) && len(cur) > 0 {
			prev := runes[i-1]
			if unicode.IsLower(prev) || unicode.IsDigit(prev) {
				flush()
			} else if unicode.IsUpper(prev) && i+1 < len(runes) && unicode.IsLower(runes[i+1]) {
				flush()
			}
		}
		if i > 0 && unicode.IsDigit(r) && len(cur) > 0 && unicode.IsLetter(runes[i-1]) {
			flush()
		}
		if i > 0 && unicode.IsLetter(r) && len(cur) > 0 && unicode.IsDigit(runes[i-1]) {
			flush()
		}
		cur = append(cur, r)
	}
	flush()
	return parts
}
