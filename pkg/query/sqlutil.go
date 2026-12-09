package query

import "strings"

// trimWS removes leading and trailing whitespace/comment tokens.
func trimWS(toks []token) []token {
	s, e := 0, len(toks)
	for s < e && !toks[s].significant() {
		s++
	}
	for e > s && !toks[e-1].significant() {
		e--
	}
	return toks[s:e]
}

// StripSQLComments removes comments outside string literals and trims the
// statement. Unlike a regex it leaves string contents (including '--' and
// runs of spaces) untouched.
func StripSQLComments(sql string) string {
	toks := tokenize(sql)
	var b strings.Builder
	for _, t := range toks {
		if t.kind == tkComment {
			b.WriteByte(' ') // a comment between two words still separates them
			continue
		}
		b.WriteString(t.text)
	}
	return strings.TrimSpace(b.String())
}

// stripTrailingSemicolons removes trailing ';' from a single statement.
func stripTrailingSemicolons(sql string) string {
	s := strings.TrimSpace(sql)
	for strings.HasSuffix(s, ";") {
		s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	}
	return s
}

// leadingKeywords returns up to n leading significant tokens of sql,
// upper-cased, skipping comments and opening parentheses.
func leadingKeywords(sql string, n int) []string {
	var kws []string
	for _, t := range tokenize(sql) {
		if !t.significant() || (len(kws) == 0 && t.is("(")) {
			continue
		}
		kws = append(kws, strings.ToUpper(t.text))
		if len(kws) == n {
			break
		}
	}
	return kws
}

// hasLeading reports whether the statement starts with the given keywords.
func hasLeading(sql string, words ...string) bool {
	kws := leadingKeywords(sql, len(words))
	if len(kws) < len(words) {
		return false
	}
	for i, w := range words {
		if kws[i] != w {
			return false
		}
	}
	return true
}
