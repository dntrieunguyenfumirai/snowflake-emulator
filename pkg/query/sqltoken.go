package query

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// tokKind classifies a lexical token of Snowflake SQL.
type tokKind int

const (
	tkWS      tokKind = iota // whitespace
	tkComment                // -- ..., // ..., /* ... */
	tkIdent                  // unquoted identifier or keyword (also $1, $col)
	tkQIdent                 // "quoted identifier"
	tkString                 // '...' literal (raw text, Snowflake escaping)
	tkDollar                 // $$...$$ literal (raw text)
	tkNumber                 // numeric literal
	tkParam                  // ? positional bind placeholder
	tkPunct                  // operators and punctuation
	tkRaw                    // already-translated text, emitted verbatim
)

// token is a lexical token; text is the exact source text so that
// concatenating all tokens reproduces the input.
type token struct {
	kind tokKind
	text string
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= utf8.RuneSelf
}

func isIdentChar(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9') || c == '$'
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// tokenize splits Snowflake SQL into tokens. It never fails: unterminated
// strings or comments simply run to the end of the input.
func tokenize(sql string) []token {
	var toks []token
	n := len(sql)
	i := 0
	for i < n {
		c := sql[i]
		start := i
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			for i < n && strings.IndexByte(" \t\n\r\f\v", sql[i]) >= 0 {
				i++
			}
			toks = append(toks, token{tkWS, sql[start:i]})

		case (c == '-' && i+1 < n && sql[i+1] == '-') || (c == '/' && i+1 < n && sql[i+1] == '/'):
			for i < n && sql[i] != '\n' {
				i++
			}
			toks = append(toks, token{tkComment, sql[start:i]})

		case c == '/' && i+1 < n && sql[i+1] == '*':
			end := strings.Index(sql[i+2:], "*/")
			if end < 0 {
				i = n
			} else {
				i = i + 2 + end + 2
			}
			toks = append(toks, token{tkComment, sql[start:i]})

		case c == '\'':
			i++
			for i < n {
				if sql[i] == '\\' {
					i += 2
					continue
				}
				if sql[i] == '\'' {
					if i+1 < n && sql[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			if i > n {
				i = n
			}
			toks = append(toks, token{tkString, sql[start:i]})

		case c == '"':
			i++
			for i < n {
				if sql[i] == '"' {
					if i+1 < n && sql[i+1] == '"' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			toks = append(toks, token{tkQIdent, sql[start:i]})

		case c == '$' && i+1 < n && sql[i+1] == '$':
			end := strings.Index(sql[i+2:], "$$")
			if end < 0 {
				i = n
			} else {
				i = i + 2 + end + 2
			}
			toks = append(toks, token{tkDollar, sql[start:i]})

		case c == '$' && i+1 < n && isIdentChar(sql[i+1]):
			i++
			for i < n && isIdentChar(sql[i]) {
				i++
			}
			toks = append(toks, token{tkIdent, sql[start:i]})

		case isIdentStart(c):
			for i < n && isIdentChar(sql[i]) {
				i++
			}
			toks = append(toks, token{tkIdent, sql[start:i]})

		case isDigit(c) || (c == '.' && i+1 < n && isDigit(sql[i+1])):
			for i < n && isDigit(sql[i]) {
				i++
			}
			if i < n && sql[i] == '.' {
				i++
				for i < n && isDigit(sql[i]) {
					i++
				}
			}
			if i < n && (sql[i] == 'e' || sql[i] == 'E') {
				j := i + 1
				if j < n && (sql[j] == '+' || sql[j] == '-') {
					j++
				}
				if j < n && isDigit(sql[j]) {
					i = j
					for i < n && isDigit(sql[i]) {
						i++
					}
				}
			}
			toks = append(toks, token{tkNumber, sql[start:i]})

		case c == '?':
			i++
			toks = append(toks, token{tkParam, "?"})

		default:
			if i+1 < n {
				two := sql[i : i+2]
				switch two {
				case "::", "||", "=>", "<=", ">=", "<>", "!=", "->":
					i += 2
					toks = append(toks, token{tkPunct, two})
					continue
				}
			}
			i++
			toks = append(toks, token{tkPunct, sql[start:i]})
		}
	}
	return toks
}

// joinTokens concatenates token texts.
func joinTokens(toks []token) string {
	var b strings.Builder
	for _, t := range toks {
		b.WriteString(t.text)
	}
	return b.String()
}

// significant reports whether a token carries meaning (not whitespace/comment).
func (t token) significant() bool { return t.kind != tkWS && t.kind != tkComment }

// upper returns the upper-cased text of an unquoted identifier, "" otherwise.
func (t token) upper() string {
	if t.kind != tkIdent {
		return ""
	}
	return strings.ToUpper(t.text)
}

func (t token) is(p string) bool { return t.kind == tkPunct && t.text == p }

// nextSig returns the index of the next significant token at or after i, or len(toks).
func nextSig(toks []token, i int) int {
	for i < len(toks) && !toks[i].significant() {
		i++
	}
	return i
}

// prevSig returns the index of the previous significant token before i, or -1.
func prevSig(toks []token, i int) int {
	i--
	for i >= 0 && !toks[i].significant() {
		i--
	}
	return i
}

// matchParen returns the index of the ')' matching the '(' at open, or -1.
func matchParen(toks []token, open int) int {
	depth := 0
	for i := open; i < len(toks); i++ {
		switch {
		case toks[i].is("("):
			depth++
		case toks[i].is(")"):
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// splitArgs splits the tokens strictly between '(' at open and ')' at close
// into top-level comma separated argument token slices.
func splitArgs(toks []token, open, closeIdx int) [][]token {
	var args [][]token
	depth := 0
	start := open + 1
	for i := open + 1; i < closeIdx; i++ {
		switch {
		case toks[i].is("("), toks[i].is("["), toks[i].is("{"):
			depth++
		case toks[i].is(")"), toks[i].is("]"), toks[i].is("}"):
			depth--
		case toks[i].is(",") && depth == 0:
			args = append(args, toks[start:i])
			start = i + 1
		}
	}
	if closeIdx > open+1 {
		last := toks[start:closeIdx]
		if len(args) > 0 || strings.TrimSpace(joinTokens(last)) != "" {
			args = append(args, last)
		}
	}
	return args
}

// identName returns the Snowflake-resolved name of an identifier token:
// unquoted identifiers are upper-cased, quoted ones are unquoted verbatim.
func identName(t token) string {
	switch t.kind {
	case tkIdent:
		return strings.ToUpper(t.text)
	case tkQIdent:
		s := t.text
		if len(s) >= 2 {
			s = s[1 : len(s)-1]
		}
		return strings.ReplaceAll(s, `""`, `"`)
	}
	return ""
}

// stringLiteralValue decodes a Snowflake string literal token ('...' or $$...$$)
// into its value, applying Snowflake backslash escape rules.
func stringLiteralValue(t token) string {
	if t.kind == tkDollar {
		s := t.text
		if len(s) >= 4 {
			return s[2 : len(s)-2]
		}
		return ""
	}
	s := t.text
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		s = s[1 : len(s)-1]
	} else if len(s) >= 1 {
		s = s[1:]
	}
	if !strings.ContainsAny(s, `\'`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\'' && i+1 < len(s) && s[i+1] == '\'' {
			b.WriteByte('\'')
			i++
			continue
		}
		if c != '\\' || i+1 >= len(s) {
			b.WriteByte(c)
			continue
		}
		i++
		e := s[i]
		switch e {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case '0', '1', '2', '3', '4', '5', '6', '7':
			j := i
			for j < len(s) && j < i+3 && s[j] >= '0' && s[j] <= '7' {
				j++
			}
			v, _ := strconv.ParseUint(s[i:j], 8, 8)
			b.WriteByte(byte(v))
			i = j - 1
		case 'x':
			if i+2 < len(s) {
				if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
					b.WriteByte(byte(v))
					i += 2
					continue
				}
			}
			b.WriteByte('x')
		case 'u':
			if i+4 < len(s) {
				if v, err := strconv.ParseUint(s[i+1:i+5], 16, 32); err == nil {
					b.WriteRune(rune(v))
					i += 4
					continue
				}
			}
			b.WriteByte('u')
		default:
			// \' \" \\ and any unknown escape: the backslash is dropped.
			b.WriteByte(e)
		}
	}
	return b.String()
}

// quoteLiteral renders s as a standard SQL string literal.
func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// normalizeStringToken rewrites Snowflake-specific literals (backslash escapes,
// $$ quoting) into standard SQL literals that DuckDB reads identically.
func normalizeStringToken(t token) string {
	if t.kind == tkDollar {
		return quoteLiteral(stringLiteralValue(t))
	}
	if strings.Contains(t.text, `\`) {
		return quoteLiteral(stringLiteralValue(t))
	}
	return t.text
}
