package store

import (
	"strings"
	"unicode"
)

// isCJK reports whether r is a Han/CJK ideograph.
func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r)
}

const tokenizerVersion = "v2"

// TokenizeForFTS emits each token at most once per FTS column. The unicode61
// tokenizer treats _-. as token characters, so originals and parts stay distinct.
func TokenizeForFTS(text string) string {
	return strings.Join(ftsTerms(text, false), " ")
}

// TokenizeQueryForFTS only quotes terms produced by the scanner. Its alphabet
// excludes quotes and FTS syntax outside the quoted literals.
func TokenizeQueryForFTS(query string) string {
	terms := ftsTerms(query, true)
	for i, t := range terms {
		terms[i] = `"` + t + `"`
	}
	return strings.Join(terms, " OR ")
}

func ftsTerms(text string, query bool) []string {
	var terms []string
	seen := make(map[string]bool)
	add := func(term string) {
		if term != "" && !seen[term] {
			seen[term] = true
			terms = append(terms, term)
		}
	}
	// Expand only on the index side to avoid counting one synonym group
	// multiple times when scoring a query.
	identifier := func(term string) {
		term = strings.ToLower(term)
		add(term)
		if query {
			return
		}
		switch term {
		case "timeout", "etimeout", "timedout", "etimedout":
			add("timeout")
			add("etimeout")
			add("timedout")
			add("etimedout")
		case "eof", "unexpectedeof":
			add("eof")
			add("unexpectedeof")
		case "409", "conflict":
			add("409")
			add("conflict")
		}
	}

	// Common Chinese filler particles in questions that add noise to OR queries
	stopBigrams := map[string]bool{
		"什么": true, "为什": true, "怎么": true, "如何": true, "哪些": true,
		"之前": true, "上次": true, "那个": true, "这个": true, "一下": true,
	}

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
			if !query || len(seq) == 1 {
				for _, cr := range seq {
					add(string(cr))
				}
			}
			if len(seq) > 1 {
				addedBigram := false
				for j := 0; j+1 < len(seq); j++ {
					bg := string(seq[j : j+2])
					if !query || !stopBigrams[bg] {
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
			identifier(raw)
			parts := splitCodeIdentifier(raw)
			if len(parts) > 1 {
				identifier(strings.Join(parts, ""))
				for _, p := range parts {
					if !query || len(p) >= 2 {
						identifier(p)
					}
				}
			}
			continue
		}
		i++
	}
	return terms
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
