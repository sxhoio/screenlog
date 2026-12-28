package index

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode"
)

// NormalizeForHash collapses whitespace and lowercases text so minor spacing or
// casing jitter between OCR passes produces the same dedup hash.
func NormalizeForHash(s string) string {
	fields := strings.Fields(strings.ToLower(s))
	return strings.Join(fields, " ")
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
// retrieves 2-char words (via bigrams), 3+ char phrases (via trigrams with high
// precision), and mixed CJK+English strings without external tokenizers.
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
			// Emit overlapping bigrams for 2-char recall.
			for i := 0; i <= len(cjk)-2; i++ {
				appendTok(string(cjk[i : i+2]))
			}
			// Emit overlapping trigrams for higher-precision 3+ char recall.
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

// ParsedQuery holds the FTS5 match expression and optional single-char CJK
// substring filters parsed from user search input.
type ParsedQuery struct {
	FTSExpr       string
	SubstringLike []string // used for 1-char CJK queries (not indexed as unigrams)
	Empty         bool
}

// BuildFTSQuery translates arbitrary user search text (including mixed CJK+English,
// diacritics, and punctuation) into a safe SQLite FTS5 MATCH expression.
// Special FTS5 syntax characters are quoted so arbitrary input never causes errors.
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
			// Prefix match for longer Latin/Cyrillic/etc. words improves recall.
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
	escaped := strings.ReplaceAll(tok, `"`, `""`)
	return `"` + escaped + `"`
}

// MergeDuplicateLines merges one or more OCR text blocks into a single text
// with repeated lines (such as persistent headers/sidebars) removed while
// preserving first-seen reading order.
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

// TextSimilarity computes line-set Jaccard similarity in [0, 1] between two OCR texts.
func TextSimilarity(a, b string) float64 {
	setA := lineSet(a)
	setB := lineSet(b)
	if len(setA) == 0 && len(setB) == 0 {
		return 1.0
	}
	if len(setA) == 0 || len(setB) == 0 {
		return 0.0
	}
	inter := 0
	for k := range setA {
		if setB[k] {
			inter++
		}
	}
	union := len(setA) + len(setB) - inter
	if union == 0 {
		return 1.0
	}
	return float64(inter) / float64(union)
}

func lineSet(s string) map[string]bool {
	out := make(map[string]bool)
	for _, line := range strings.Split(s, "\n") {
		key := NormalizeLine(line)
		if key != "" {
			out[key] = true
		}
	}
	return out
}

func isCJK(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) || // CJK Unified Ideographs
		(r >= 0x3400 && r <= 0x4DBF) || // Extension A
		(r >= 0x20000 && r <= 0x2A6DF) || // Extension B
		(r >= 0xF900 && r <= 0xFAFF) || // CJK Compatibility Ideographs
		(r >= 0x3040 && r <= 0x30FF) || // Hiragana & Katakana
		(r >= 0xAC00 && r <= 0xD7AF) || // Hangul Syllables
		(r >= 0x1100 && r <= 0x11FF) || // Hangul Jamo
		(r >= 0x3130 && r <= 0x318F) // Hangul Compatibility Jamo
}
