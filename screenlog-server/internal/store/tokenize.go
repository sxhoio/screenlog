package store

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode"
)

// NormalizeForHash collapses whitespace and lowercases text so minor spacing or
// casing jitter between OCR passes produces the same dedup hash.
func NormalizeForHash(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

// NormalizeLine cleans one OCR line for line-level deduplication.
func NormalizeLine(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

// TextHash returns the SHA-256 hex digest of normalized OCR text, or "" if empty.
func TextHash(s string) string {
	norm := NormalizeForHash(s)
	if norm == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])
}

// TokenizeForFTS emits whitespace-separated tokens preserving Latin/Cyrillic/etc.
// words and adding overlapping CJK bigrams AND trigrams so SQLite FTS5 unicode61
// retrieves mixed CJK+English strings without external tokenizers.
func TokenizeForFTS(s string) string {
	var out strings.Builder
	appendTok := func(tok string) {
		if tok == "" {
			return
		}
		if out.Len() > 0 {
			out.WriteByte(' ')
		}
		out.WriteString(tok)
	}

	var cjk []rune
	flushCJK := func() {
		if len(cjk) == 0 {
			return
		}
		switch len(cjk) {
		case 1:
			appendTok(string(cjk[0]))
		case 2:
			appendTok(string(cjk))
		default:
			for i := 0; i <= len(cjk)-2; i++ {
				appendTok(string(cjk[i : i+2]))
			}
			for i := 0; i <= len(cjk)-3; i++ {
				appendTok(string(cjk[i : i+3]))
			}
		}
		cjk = cjk[:0]
	}

	var word []rune
	flushWord := func() {
		if len(word) == 0 {
			return
		}
		appendTok(strings.ToLower(string(word)))
		word = word[:0]
	}

	for _, r := range s {
		if isCJK(r) {
			flushWord()
			cjk = append(cjk, r)
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			flushCJK()
			word = append(word, r)
		} else {
			flushCJK()
			flushWord()
		}
	}
	flushCJK()
	flushWord()
	return out.String()
}

// ParsedQuery holds the FTS5 MATCH expression and single-char CJK LIKE filters.
type ParsedQuery struct {
	FTSExpr       string
	SubstringLike []string
	Empty         bool
}

// BuildFTSQuery translates arbitrary user search text into a safe SQLite FTS5
// MATCH expression (quoting terms so special syntax never triggers errors).
func BuildFTSQuery(query string) ParsedQuery {
	var ftsTerms []string
	var subTerms []string
	seenFTS := make(map[string]bool)
	seenSub := make(map[string]bool)

	addFTS := func(expr string) {
		if expr == "" || seenFTS[expr] {
			return
		}
		seenFTS[expr] = true
		ftsTerms = append(ftsTerms, expr)
	}
	addSub := func(s string) {
		if s == "" || seenSub[s] {
			return
		}
		seenSub[s] = true
		subTerms = append(subTerms, s)
	}

	var cjk []rune
	flushCJK := func() {
		if len(cjk) == 0 {
			return
		}
		switch len(cjk) {
		case 1:
			addSub(string(cjk[0]))
		case 2:
			addFTS(quoteFTS(string(cjk)))
		default:
			for i := 0; i <= len(cjk)-3; i++ {
				addFTS(quoteFTS(string(cjk[i : i+3])))
			}
		}
		cjk = cjk[:0]
	}

	var word []rune
	flushWord := func() {
		if len(word) == 0 {
			return
		}
		w := strings.ToLower(string(word))
		if len([]rune(w)) >= 3 {
			addFTS(quoteFTS(w) + "*")
		} else {
			addFTS(quoteFTS(w))
		}
		word = word[:0]
	}

	for _, r := range query {
		if isCJK(r) {
			flushWord()
			cjk = append(cjk, r)
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			flushCJK()
			word = append(word, r)
		} else {
			flushCJK()
			flushWord()
		}
	}
	flushCJK()
	flushWord()

	if len(ftsTerms) == 0 && len(subTerms) == 0 {
		return ParsedQuery{Empty: true}
	}
	return ParsedQuery{
		FTSExpr:       strings.Join(ftsTerms, " "),
		SubstringLike: subTerms,
	}
}

func quoteFTS(tok string) string {
	return `"` + strings.ReplaceAll(tok, `"`, `""`) + `"`
}

// MergeDuplicateLines merges OCR text blocks while dropping duplicate lines.
func MergeDuplicateLines(texts ...string) string {
	seen := make(map[string]bool)
	var out []string
	for _, t := range texts {
		for _, line := range strings.Split(t, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			key := NormalizeLine(trimmed)
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, trimmed)
		}
	}
	return strings.Join(out, "\n")
}

func isCJK(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0x20000 && r <= 0x2A6DF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0x3040 && r <= 0x30FF) ||
		(r >= 0xAC00 && r <= 0xD7AF) ||
		(r >= 0x1100 && r <= 0x11FF) ||
		(r >= 0x3130 && r <= 0x318F)
}
