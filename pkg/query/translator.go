package query

import (
	"fmt"
	"strings"

	"github.com/nnnkkk7/snowflake-emulator/pkg/config"
)

// Translator converts Snowflake SQL to DuckDB-compatible SQL.
//
// It works on a token stream rather than a parse tree: the statement text is
// kept byte for byte and only the constructs that differ between the two
// dialects are rewritten (function calls, data type names, context functions,
// FROM DUAL, backslash escapes in string literals). Everything DuckDB already
// understands the Snowflake way - ||, ” escapes, LIMIT/OFFSET, ::, QUALIFY,
// ILIKE, ? placeholders - passes through untouched.
type Translator struct {
	functionMap map[string]functionRewrite
}

// functionRewrite rewrites one call: name is the upper-cased function name,
// args are the already-translated argument texts. It returns the replacement
// text, or ok=false to leave the call as written.
type functionRewrite func(name string, args []string) (string, bool)

// NewTranslator creates a new SQL translator with registered function mappings.
func NewTranslator() *Translator {
	t := &Translator{functionMap: make(map[string]functionRewrite)}
	t.registerFunctions()
	return t
}

func rename(to string) functionRewrite {
	return func(_ string, args []string) (string, bool) {
		return to + "(" + strings.Join(args, ", ") + ")", true
	}
}

// registerFunctions registers Snowflake → DuckDB function translations.
func (t *Translator) registerFunctions() {
	t.functionMap["IFF"] = rename("IF")
	t.functionMap["NVL"] = rename("COALESCE")
	t.functionMap["IFNULL"] = rename("COALESCE")
	t.functionMap["LISTAGG"] = rename("STRING_AGG")
	t.functionMap["OBJECT_CONSTRUCT"] = rename("json_object")
	t.functionMap["FLATTEN"] = rename("UNNEST")

	// NVL2(a, b, c) → IF((a) IS NOT NULL, b, c)
	t.functionMap["NVL2"] = func(_ string, args []string) (string, bool) {
		if len(args) != 3 {
			return "", false
		}
		return fmt.Sprintf("IF((%s) IS NOT NULL, %s, %s)", args[0], args[1], args[2]), true
	}

	toJSON := func(_ string, args []string) (string, bool) {
		if len(args) != 1 {
			return "", false
		}
		return fmt.Sprintf("CAST(%s AS JSON)", args[0]), true
	}
	t.functionMap["TO_VARIANT"] = toJSON
	t.functionMap["PARSE_JSON"] = toJSON

	t.functionMap["DATEADD"] = translateDateAdd
	t.functionMap["TIMESTAMPADD"] = translateDateAdd
	t.functionMap["DATEDIFF"] = translateDateDiff
	t.functionMap["TIMESTAMPDIFF"] = translateDateDiff

	// Written without parentheses in DuckDB.
	noParens := func(name string, args []string) (string, bool) {
		if len(args) != 0 {
			return "", false
		}
		return name, true
	}
	t.functionMap["CURRENT_TIMESTAMP"] = noParens
	t.functionMap["CURRENT_DATE"] = noParens
	t.functionMap["CURRENT_TIME"] = noParens
	t.functionMap["LOCALTIMESTAMP"] = noParens
	t.functionMap["LOCALTIME"] = noParens
}

// Translate converts Snowflake SQL to DuckDB SQL using the default session
// context (TEST_DB.PUBLIC) for CURRENT_DATABASE() and similar functions.
func (t *Translator) Translate(sql string) (string, error) {
	return t.TranslateWithContext(sql, nil)
}

// TranslateWithContext converts Snowflake SQL to DuckDB SQL. The session
// context supplies the values of CURRENT_DATABASE(), CURRENT_SCHEMA(), etc.
func (t *Translator) TranslateWithContext(sql string, sc *SessionContext) (string, error) {
	if sql == "" {
		return "", fmt.Errorf("empty SQL statement")
	}
	sql = strings.TrimSpace(sql)
	if sql == "" {
		return "", nil
	}
	if sc == nil {
		sc = NewSessionContext("", "", "", "", "")
	}
	toks := removeFromDual(tokenize(sql))
	return t.translateTokens(toks, sc, ddlTypeContext(toks)), nil
}

// translateTokens rewrites a token slice and returns the resulting SQL text.
// ddl marks token indexes (relative to toks) that hold a column data type.
//
//nolint:gocyclo // dispatch over the constructs that need rewriting
func (t *Translator) translateTokens(toks []token, sc *SessionContext, ddl map[int]bool) string {
	var b strings.Builder
	for i := 0; i < len(toks); i++ {
		tok := toks[i]
		switch tok.kind {
		case tkString, tkDollar:
			b.WriteString(normalizeStringToken(tok))
			continue
		case tkIdent:
		default:
			b.WriteString(tok.text)
			continue
		}

		// Data type after :: (x::NUMBER(10,2)) or in a column definition.
		if p := prevSig(toks, i); (p >= 0 && toks[p].is("::")) || ddl[i] {
			text, next := translateTypeAt(toks, i)
			b.WriteString(text)
			i = next - 1
			continue
		}

		name := tok.upper()
		open := nextSig(toks, i+1)
		isCall := open < len(toks) && toks[open].is("(")
		if p := prevSig(toks, i); p >= 0 && toks[p].is(".") {
			isCall = false // qualified name part, e.g. schema.fn( or alias.col
		}

		if !isCall {
			// Context functions also exist without parentheses in Snowflake.
			if name == "CURRENT_USER" || name == "CURRENT_ROLE" {
				v, _ := contextFunctionValue(name, sc)
				b.WriteString(v)
				continue
			}
			// Snowflake resolves unquoted identifiers as upper case, so result
			// column names come back upper-cased (select id → ID). JSON path
			// elements (v:Name.sub) are case-sensitive and keep their case.
			if inJSONPath(toks, i) {
				b.WriteString(tok.text)
			} else {
				b.WriteString(strings.ToUpper(tok.text))
			}
			continue
		}

		closeIdx := matchParen(toks, open)
		if closeIdx < 0 {
			b.WriteString(tok.text)
			continue
		}
		inner := toks[open+1 : closeIdx]

		if v, ok := contextFunctionValue(name, sc); ok && len(trimWS(inner)) == 0 {
			b.WriteString(v)
			i = closeIdx
			continue
		}

		// Every role is granted to every user and has every privilege.
		if name == "IS_ROLE_IN_SESSION" || name == "IS_GRANTED_TO_INVOKER_ROLE" {
			b.WriteString("TRUE")
			i = closeIdx
			continue
		}

		if name == "CAST" || name == "TRY_CAST" {
			b.WriteString(tok.text + "(" + t.translateCastArgs(inner, sc) + ")")
			i = closeIdx
			continue
		}

		if rw, ok := t.functionMap[name]; ok {
			var args []string
			for _, a := range splitArgs(toks, open, closeIdx) {
				a = trimWS(a)
				if len(a) == 0 {
					continue
				}
				args = append(args, t.translateTokens(a, sc, nil))
			}
			if out, ok := rw(name, args); ok {
				b.WriteString(out)
				i = closeIdx
				continue
			}
		}

		// Any other call: keep the name and translate its arguments. Column
		// definitions of CREATE TABLE (...) keep their type positions.
		b.WriteString(joinTokens(toks[i:open]))
		b.WriteString("(" + t.translateTokens(inner, sc, shiftMarks(ddl, open+1, closeIdx)) + ")")
		i = closeIdx
	}
	return b.String()
}

// shiftMarks re-bases the marks in [from, to) so they index a sub-slice starting at from.
func shiftMarks(marks map[int]bool, from, to int) map[int]bool {
	if len(marks) == 0 {
		return nil
	}
	out := map[int]bool{}
	for k := range marks {
		if k >= from && k < to {
			out[k-from] = true
		}
	}
	return out
}

// translateCastArgs translates CAST(expr AS type): the expression recursively,
// the target type through the Snowflake → DuckDB type map.
func (t *Translator) translateCastArgs(inner []token, sc *SessionContext) string {
	depth := 0
	asIdx := -1
	for j, tk := range inner {
		switch {
		case tk.is("("):
			depth++
		case tk.is(")"):
			depth--
		case depth == 0 && tk.upper() == "AS":
			asIdx = j
		}
	}
	if asIdx < 0 {
		return t.translateTokens(inner, sc, nil)
	}
	typeStart := nextSig(inner, asIdx+1)
	if typeStart >= len(inner) || inner[typeStart].kind != tkIdent {
		return t.translateTokens(inner, sc, nil)
	}
	typeText, next := translateTypeAt(inner, typeStart)
	return t.translateTokens(inner[:asIdx], sc, nil) + joinTokens(inner[asIdx:typeStart]) + typeText + joinTokens(inner[next:])
}

// contextFunctionValue returns the SQL literal for Snowflake context functions.
func contextFunctionValue(name string, sc *SessionContext) (string, bool) {
	switch name {
	case "CURRENT_DATABASE":
		return quoteLiteral(sc.Database), true
	case "CURRENT_SCHEMA":
		return quoteLiteral(sc.Schema), true
	case "CURRENT_ROLE":
		return quoteLiteral(sc.Role), true
	case "CURRENT_WAREHOUSE":
		if sc.Warehouse == "" {
			return "CAST(NULL AS VARCHAR)", true
		}
		return quoteLiteral(sc.Warehouse), true
	case "CURRENT_USER":
		return quoteLiteral(sc.User), true
	case "CURRENT_ACCOUNT", "CURRENT_ACCOUNT_NAME":
		return quoteLiteral("EMULATOR"), true
	case "CURRENT_REGION":
		return quoteLiteral("LOCAL"), true
	case "CURRENT_AVAILABLE_ROLES":
		return quoteLiteral(`["` + strings.Join(availableRoles(sc), `","`) + `"]`), true
	case "CURRENT_SECONDARY_ROLES":
		return quoteLiteral(`{"roles":"","value":""}`), true
	}
	return "", false
}

// availableRoles lists the roles a session can use: every system role plus the
// current one. The emulator grants all of them (with all privileges) to every user.
func availableRoles(sc *SessionContext) []string {
	roles := append([]string{}, config.AllRoles...)
	for _, r := range roles {
		if r == sc.Role {
			return roles
		}
	}
	return append(roles, sc.Role)
}

// inJSONPath reports whether the identifier at toks[i] is an element of a
// semi-structured path such as v:Name or v:a.Sub (after a single ':').
func inJSONPath(toks []token, i int) bool {
	for {
		p := prevSig(toks, i)
		switch {
		case p < 0:
			return false
		case toks[p].is(":"):
			return true
		case toks[p].is("."):
			q := prevSig(toks, p)
			if q < 0 || (toks[q].kind != tkIdent && toks[q].kind != tkQIdent) {
				return false
			}
			i = q
		default:
			return false
		}
	}
}

// removeFromDual drops "FROM DUAL" (Oracle-style dummy table) which DuckDB lacks.
func removeFromDual(toks []token) []token {
	out := make([]token, 0, len(toks))
	for i := 0; i < len(toks); i++ {
		if toks[i].upper() == "FROM" {
			j := nextSig(toks, i+1)
			if j < len(toks) && toks[j].upper() == "DUAL" {
				k := nextSig(toks, j+1)
				if k >= len(toks) || !toks[k].is(".") {
					for len(out) > 0 && out[len(out)-1].kind == tkWS {
						out = out[:len(out)-1]
					}
					i = j
					continue
				}
			}
		}
		out = append(out, toks[i])
	}
	return out
}

// ---------------------------------------------------------------------------
// DATEADD / DATEDIFF

// datePartAliases maps Snowflake date/time part names and abbreviations to
// DuckDB part names.
var datePartAliases = map[string]string{
	"YEAR": "year", "Y": "year", "YY": "year", "YYY": "year", "YYYY": "year", "YR": "year", "YEARS": "year", "YRS": "year",
	"QUARTER": "quarter", "Q": "quarter", "QTR": "quarter", "QTRS": "quarter", "QUARTERS": "quarter",
	"MONTH": "month", "MM": "month", "MON": "month", "MONS": "month", "MONTHS": "month",
	"WEEK": "week", "W": "week", "WK": "week", "WEEKOFYEAR": "week", "WOY": "week", "WY": "week", "WEEKS": "week",
	"DAY": "day", "D": "day", "DD": "day", "DAYS": "day", "DAYOFMONTH": "day",
	"HOUR": "hour", "H": "hour", "HH": "hour", "HR": "hour", "HOURS": "hour", "HRS": "hour",
	"MINUTE": "minute", "M": "minute", "MI": "minute", "MIN": "minute", "MINUTES": "minute", "MINS": "minute",
	"SECOND": "second", "S": "second", "SEC": "second", "SECONDS": "second", "SECS": "second",
	"MILLISECOND": "millisecond", "MS": "millisecond", "MSEC": "millisecond", "MILLISECONDS": "millisecond",
	"MICROSECOND": "microsecond", "US": "microsecond", "USEC": "microsecond", "MICROSECONDS": "microsecond",
	"NANOSECOND": "nanosecond", "NS": "nanosecond", "NSEC": "nanosecond", "NANOSEC": "nanosecond", "NANOSECONDS": "nanosecond", "NANOSECS": "nanosecond",
}

// normalizeDatePart turns day, 'day', "DAY", dd ... into a DuckDB part name.
func normalizeDatePart(arg string) (string, bool) {
	p := strings.Trim(strings.TrimSpace(arg), `'"`)
	part, ok := datePartAliases[strings.ToUpper(p)]
	return part, ok
}

func isTimePart(part string) bool {
	switch part {
	case "hour", "minute", "second", "millisecond", "microsecond", "nanosecond":
		return true
	}
	return false
}

// looksLikeDate reports whether a translated expression is statically a DATE.
func looksLikeDate(expr string) bool {
	u := strings.ToUpper(strings.Join(strings.Fields(expr), " "))
	return strings.HasSuffix(u, "::DATE") ||
		strings.HasPrefix(u, "DATE '") ||
		(strings.HasPrefix(u, "CAST(") && strings.HasSuffix(u, " AS DATE)")) ||
		strings.HasPrefix(u, "TO_DATE(") ||
		u == "CURRENT_DATE"
}

// translateDateAdd: DATEADD(part, n, expr).
// Time parts operate on a TIMESTAMP and keep the time of day; date parts keep
// a DATE a DATE when the input is statically known to be one.
func translateDateAdd(_ string, args []string) (string, bool) {
	if len(args) != 3 {
		return "", false
	}
	part, ok := normalizeDatePart(args[0])
	if !ok {
		return "", false
	}
	n, expr := args[1], args[2]
	switch {
	case part == "nanosecond":
		return fmt.Sprintf("(CAST(%s AS TIMESTAMP) + to_microseconds(CAST((%s) / 1000 AS BIGINT)))", expr, n), true
	case isTimePart(part):
		return fmt.Sprintf("(CAST(%s AS TIMESTAMP) + to_%ss(%s))", expr, part, n), true
	}
	interval := fmt.Sprintf("to_%ss(%s)", part, n)
	if part == "quarter" {
		interval = fmt.Sprintf("to_months((%s) * 3)", n)
	}
	if looksLikeDate(expr) {
		return fmt.Sprintf("CAST(%s + %s AS DATE)", expr, interval), true
	}
	return fmt.Sprintf("(CAST(%s AS TIMESTAMP) + %s)", expr, interval), true
}

// translateDateDiff: DATEDIFF(part, start, end) counts part boundaries crossed,
// which is DuckDB's date_diff semantics.
func translateDateDiff(_ string, args []string) (string, bool) {
	if len(args) != 3 {
		return "", false
	}
	part, ok := normalizeDatePart(args[0])
	if !ok {
		return "", false
	}
	return fmt.Sprintf("DATE_DIFF('%s', CAST(%s AS TIMESTAMP), CAST(%s AS TIMESTAMP))", part, args[1], args[2]), true
}

// ---------------------------------------------------------------------------
// Data types

// translateTypeAt maps the Snowflake data type starting at toks[i] to DuckDB.
// It consumes the type name, an optional "(p, s)" modifier and two-word names
// (DOUBLE PRECISION, CHARACTER VARYING), returning the replacement text and
// the index of the first token after the type.
//
//nolint:gocyclo // one case per Snowflake type family
func translateTypeAt(toks []token, i int) (string, int) {
	name := strings.ToUpper(toks[i].text)
	next := i + 1

	if j := nextSig(toks, next); j < len(toks) {
		w := toks[j].upper()
		if (name == "DOUBLE" && w == "PRECISION") || ((name == "CHARACTER" || name == "CHAR" || name == "NCHAR") && w == "VARYING") {
			name += " " + w
			next = j + 1
		}
	}

	var mods []string
	if j := nextSig(toks, next); j < len(toks) && toks[j].is("(") {
		if end := matchParen(toks, j); end > 0 {
			for _, a := range splitArgs(toks, j, end) {
				mods = append(mods, strings.TrimSpace(joinTokens(a)))
			}
			next = end + 1
		}
	}
	modText := ""
	if len(mods) > 0 {
		modText = "(" + strings.Join(mods, ", ") + ")"
	}

	switch name {
	case "NUMBER", "DECIMAL", "NUMERIC", "DEC":
		switch len(mods) {
		case 0:
			return "DECIMAL(38, 0)", next
		case 1:
			return "DECIMAL(" + mods[0] + ", 0)", next
		default:
			return "DECIMAL(" + mods[0] + ", " + mods[1] + ")", next
		}
	case "INT", "INTEGER", "BIGINT", "SMALLINT", "TINYINT", "BYTEINT":
		// Snowflake integers are NUMBER(38,0); BIGINT keeps the full 64-bit range.
		return "BIGINT", next
	case "FLOAT", "FLOAT4", "FLOAT8", "DOUBLE", "DOUBLE PRECISION", "REAL", "DECFLOAT":
		return "DOUBLE", next
	case "VARCHAR", "STRING", "TEXT", "CHAR", "CHARACTER", "NCHAR", "NVARCHAR", "NVARCHAR2",
		"CHAR VARYING", "CHARACTER VARYING", "NCHAR VARYING":
		return "VARCHAR" + modText, next
	case "BINARY", "VARBINARY":
		return "BLOB", next
	case "TIMESTAMP_NTZ", "DATETIME", "TIMESTAMP", "TIMESTAMPNTZ":
		return "TIMESTAMP", next
	case "TIMESTAMP_LTZ", "TIMESTAMP_TZ", "TIMESTAMPLTZ", "TIMESTAMPTZ":
		return "TIMESTAMPTZ", next
	case "TIME":
		return "TIME", next
	case "VARIANT", "OBJECT", "ARRAY":
		return "JSON", next
	case "GEOGRAPHY", "GEOMETRY":
		return "VARCHAR", next
	}
	// DuckDB-native or unknown type (DATE, BOOLEAN, JSON, ...): keep as written.
	return joinTokens(toks[i:next]), next
}

// ddlTypeContext marks the token positions that hold a column data type in
// CREATE TABLE name (...) column lists and ALTER TABLE ... ADD [COLUMN] name type.
func ddlTypeContext(toks []token) map[int]bool {
	marks := map[int]bool{}
	first := nextSig(toks, 0)
	if first >= len(toks) {
		return marks
	}
	switch toks[first].upper() {
	case "CREATE":
		for i := first; i < len(toks); i++ {
			if toks[i].upper() != "TABLE" {
				continue
			}
			j := skipIfExists(toks, nextSig(toks, i+1))
			for j < len(toks) && (toks[j].kind == tkIdent || toks[j].kind == tkQIdent || toks[j].is(".")) {
				j = nextSig(toks, j+1)
			}
			if j < len(toks) && toks[j].is("(") {
				end := matchParen(toks, j)
				if end < 0 {
					return marks
				}
				off := j + 1
				for _, def := range splitArgs(toks, j, end) {
					markColumnDefType(def, off, marks)
					off += len(def) + 1
				}
			}
			return marks
		}
	case "ALTER":
		for i := first; i < len(toks); i++ {
			if toks[i].upper() != "ADD" {
				continue
			}
			j := nextSig(toks, i+1)
			if j < len(toks) && toks[j].upper() == "COLUMN" {
				j = nextSig(toks, j+1)
			}
			j = skipIfExists(toks, j)
			if j < len(toks) {
				markColumnDefType(toks[j:], j, marks)
			}
		}
	}
	return marks
}

// skipIfExists skips "IF [NOT] EXISTS" starting at significant index j.
func skipIfExists(toks []token, j int) int {
	if j < len(toks) && toks[j].upper() == "IF" {
		k := nextSig(toks, j+1)
		if k < len(toks) && toks[k].upper() == "NOT" {
			k = nextSig(toks, k+1)
		}
		if k < len(toks) && toks[k].upper() == "EXISTS" {
			return nextSig(toks, k+1)
		}
	}
	return j
}

// markColumnDefType marks the type position of one "name TYPE ..." column definition.
func markColumnDefType(def []token, offset int, marks map[int]bool) {
	n := nextSig(def, 0)
	if n >= len(def) {
		return
	}
	switch def[n].upper() {
	case "CONSTRAINT", "PRIMARY", "UNIQUE", "FOREIGN", "CHECK", "KEY", "INDEX":
		return
	}
	ty := nextSig(def, n+1)
	if ty < len(def) && def[ty].kind == tkIdent {
		marks[offset+ty] = true
	}
}
