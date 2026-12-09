package query

import (
	"regexp"
	"sort"
	"strings"
)

// The emulator stores Snowflake object DB.SCHEMA.TABLE as DuckDB table
// DB.SCHEMA_TABLE (DuckDB schema = Snowflake database). The name resolver
// rewrites every object reference in a statement to that physical name,
// resolving 1- and 2-part names against the session's current database and
// schema exactly like Snowflake does.

// objectLookup reports whether DuckDB has a table or view `name` in `schema`
// (case-insensitive). An empty schema means DuckDB's default search path.
type objectLookup func(schema, name string) bool

// refKind is the syntactic position an object name appears in.
type refKind int

const (
	refNone   refKind = iota
	refFrom           // FROM / comma list / JOIN / USING: aliasable row source
	refTarget         // INSERT INTO, MERGE INTO, COPY INTO
	refUpdate         // UPDATE target (aliasable)
	refObject         // CREATE/DROP/ALTER/TRUNCATE/DESCRIBE TABLE|VIEW name
)

// resolverStopWords end a FROM list or cannot be an alias.
var resolverStopWords = map[string]bool{
	"WHERE": true, "GROUP": true, "HAVING": true, "QUALIFY": true, "ORDER": true, "LIMIT": true,
	"OFFSET": true, "FETCH": true, "UNION": true, "EXCEPT": true, "MINUS": true, "INTERSECT": true,
	"WINDOW": true, "ON": true, "USING": true, "JOIN": true, "INNER": true, "LEFT": true, "RIGHT": true,
	"FULL": true, "CROSS": true, "NATURAL": true, "OUTER": true, "ASOF": true, "POSITIONAL": true,
	"SET": true, "VALUES": true, "SELECT": true, "WHEN": true, "THEN": true, "LATERAL": true,
	"SAMPLE": true, "TABLESAMPLE": true, "AT": true, "BEFORE": true, "CHANGES": true, "PIVOT": true,
	"UNPIVOT": true, "MATCH_RECOGNIZE": true, "START": true, "CONNECT": true, "FOR": true,
	"RETURNING": true, "DEFAULT": true, "AS": true, "WITH": true, "LIKE": true, "CLONE": true,
	"RENAME": true, "ADD": true, "DROP": true, "ALTER": true, "MODIFY": true, "CLUSTER": true,
	"COMMENT": true, "FROM": true, "INTO": true, "OVERWRITE": true, "BY": true, "AND": true, "OR": true,
	"NOT": true, "IS": true, "IN": true, "EXISTS": true, "COPY": true, "GRANTS": true, "CASCADE": true,
	"RESTRICT": true,
}

// clauseEnders end a FROM list at the same parenthesis depth.
var clauseEnders = map[string]bool{
	"WHERE": true, "GROUP": true, "HAVING": true, "QUALIFY": true, "ORDER": true, "LIMIT": true,
	"OFFSET": true, "FETCH": true, "UNION": true, "EXCEPT": true, "MINUS": true, "INTERSECT": true,
	"WINDOW": true, "SET": true, "VALUES": true, "SELECT": true, "WHEN": true,
}

// functionsWithFrom contain FROM in their argument syntax (EXTRACT(x FROM d)).
var functionsWithFrom = map[string]bool{
	"EXTRACT": true, "TRIM": true, "SUBSTRING": true, "SUBSTR": true, "POSITION": true, "OVERLAY": true,
}

// objectKeywordPrefix: words that may precede TABLE/VIEW when it names an object.
var objectKeywordPrefix = map[string]bool{
	"CREATE": true, "REPLACE": true, "TEMP": true, "TEMPORARY": true, "TRANSIENT": true, "LOCAL": true,
	"GLOBAL": true, "VOLATILE": true, "DROP": true, "ALTER": true, "TRUNCATE": true, "DESCRIBE": true,
	"DESC": true, "UNDROP": true, "SECURE": true, "RECURSIVE": true, "MATERIALIZED": true, "EXTERNAL": true,
	"DYNAMIC": true, "HYBRID": true, "ICEBERG": true, "EVENT": true, "SHOW": false,
}

var plainIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// renderIdent renders a resolved identifier for DuckDB, quoting when needed.
func renderIdent(name string) string {
	if plainIdentRe.MatchString(name) {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

type tokenEdit struct {
	start, end int // token range [start, end) replaced by text
	text       string
}

// resolveObjectNames rewrites object references in sql to physical DuckDB names.
//
//nolint:gocyclo // a small state machine over the token stream
func resolveObjectNames(sql string, sc *SessionContext, exists objectLookup) string {
	toks := tokenize(sql)
	if len(toks) == 0 {
		return sql
	}
	ctes := collectCTENames(toks)
	first := ""
	if f := nextSig(toks, 0); f < len(toks) {
		first = strings.ToUpper(toks[f].text)
	}

	var edits []tokenEdit
	aliases := map[string]string{} // "DB.SCHEMA.TABLE" → alias usable for column refs
	var parens []string            // function name per open paren ("" = grouping/subquery)
	fromList := map[int]bool{}     // paren depth → inside a FROM list
	expect := refNone

	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if !t.significant() {
			continue
		}
		depth := len(parens)

		if expect != refNone {
			kind := expect
			expect = refNone
			if end, edit, ok := resolveRefAt(toks, i, kind, first, sc, exists, ctes, aliases); ok {
				if edit != nil {
					edits = append(edits, *edit)
				}
				i = end - 1
				continue
			}
		}

		switch {
		case t.is("("):
			name := ""
			if p := prevSig(toks, i); p >= 0 && toks[p].kind == tkIdent {
				name = toks[p].upper()
			}
			parens = append(parens, name)
			continue
		case t.is(")"):
			if len(parens) > 0 {
				parens = parens[:len(parens)-1]
			}
			delete(fromList, depth)
			continue
		case t.is(","):
			if fromList[depth] {
				expect = refFrom
			}
			continue
		case t.is(";"):
			fromList = map[int]bool{}
			continue
		}

		u := t.upper()
		if clauseEnders[u] {
			delete(fromList, depth)
		}
		switch u {
		case "FROM":
			if p := prevSig(toks, i); p >= 0 && toks[p].upper() == "DISTINCT" {
				break
			}
			if depth > 0 && functionsWithFrom[parens[depth-1]] {
				break
			}
			expect = refFrom
			fromList[depth] = true
		case "JOIN":
			expect = refFrom
		case "USING":
			if (first == "DELETE" || first == "MERGE") && depth == 0 {
				expect = refFrom
				fromList[depth] = true
			}
		case "INTO":
			switch prev := prevSig(toks, i); {
			case first == "COPY":
				// COPY INTO is resolved by the COPY processor.
			case prev >= 0 && toks[prev].upper() == "MERGE":
				// MERGE INTO target is referenced by name in ON / SET: keep an alias.
				expect = refUpdate
			default:
				expect = refTarget
			}
		case "UPDATE":
			if p := prevSig(toks, i); p < 0 || (toks[p].upper() != "THEN" && toks[p].upper() != "DO" && toks[p].upper() != "FOR") {
				expect = refUpdate
			}
		case "TABLE", "VIEW":
			p := prevSig(toks, i)
			n := nextSig(toks, i+1)
			if p >= 0 && objectKeywordPrefix[toks[p].upper()] && !(n < len(toks) && toks[n].is("(")) {
				expect = refObject
				if first == "DESCRIBE" || first == "DESC" {
					// DuckDB: DESCRIBE name (no TABLE keyword).
					edits = append(edits, tokenEdit{start: i, end: i + 1, text: ""})
				}
			}
		case "TRUNCATE":
			if n := nextSig(toks, i+1); n < len(toks) && toks[n].upper() != "TABLE" {
				expect = refObject
			}
		}
	}

	edits = append(edits, qualifiedColumnEdits(toks, edits, aliases)...)
	return applyTokenEdits(toks, edits)
}

// resolveRefAt tries to read an object name starting at toks[i]. It returns the
// index after the name (and alias, if one was added), an optional edit, and
// ok=false when toks[i] does not start an object reference.
//
//nolint:gocyclo // covers the forms an object reference can take
func resolveRefAt(toks []token, i int, kind refKind, first string, sc *SessionContext,
	exists objectLookup, ctes map[string]bool, aliases map[string]string) (int, *tokenEdit, bool) {
	if kind == refObject {
		i = skipIfExists(toks, i)
	}
	if i >= len(toks) {
		return 0, nil, false
	}
	t := toks[i]
	if t.kind != tkIdent && t.kind != tkQIdent {
		return 0, nil, false
	}
	if t.kind == tkIdent && resolverStopWords[t.upper()] {
		return 0, nil, false
	}

	// Read up to three dot-separated parts; "db..table" means schema PUBLIC.
	var parts []string
	start, last := i, i
	j := i
	for {
		if toks[j].kind != tkIdent && toks[j].kind != tkQIdent {
			break
		}
		parts = append(parts, identName(toks[j]))
		last = j
		d := nextSig(toks, j+1)
		if d >= len(toks) || !toks[d].is(".") || len(parts) == 3 {
			break
		}
		k := nextSig(toks, d+1)
		if k < len(toks) && toks[k].is(".") && len(parts) == 1 {
			parts = append(parts, "PUBLIC")
			k = nextSig(toks, k+1)
		}
		if k >= len(toks) {
			break
		}
		j = k
	}
	after := nextSig(toks, last+1)

	// FROM fn(...) / TABLE(...) / IDENTIFIER(...) are table functions, not objects.
	if (kind == refFrom || kind == refUpdate) && after < len(toks) && toks[after].is("(") {
		return 0, nil, false
	}
	if len(parts) == 1 && (ctes[parts[0]] || parts[0] == "DUAL") {
		return 0, nil, false
	}
	for _, p := range parts[:len(parts)-1] {
		switch strings.ToUpper(p) {
		case "INFORMATION_SCHEMA", "PG_CATALOG", "MAIN", "TEMP", "SYSTEM":
			return 0, nil, false
		}
	}

	db, schema, table := sc.Database, sc.Schema, parts[len(parts)-1]
	switch len(parts) {
	case 2:
		schema = parts[0]
	case 3:
		db, schema = parts[0], parts[1]
	}
	physSchema, physTable := db, schema+"_"+table

	creating := kind == refObject && first == "CREATE"
	rewrite := creating || exists(physSchema, physTable)
	if !rewrite {
		// Already-physical or DuckDB-native names (tests, internal tables) win.
		origExists := (len(parts) == 1 && exists("", parts[0])) || (len(parts) == 2 && exists(parts[0], parts[1]))
		rewrite = !origExists
	}
	if !rewrite {
		return last + 1, nil, true
	}

	text := renderIdent(physSchema) + "." + renderIdent(physTable)
	alias := table
	if kind == refFrom || kind == refUpdate {
		hasAlias := false
		if after < len(toks) {
			a := toks[after]
			switch {
			case a.upper() == "AS":
				if n := nextSig(toks, after+1); n < len(toks) {
					alias = identName(toks[n])
				}
				hasAlias = true
			case a.kind == tkQIdent, a.kind == tkIdent && !resolverStopWords[a.upper()]:
				alias = identName(a)
				hasAlias = true
			}
		}
		if !hasAlias {
			text += " AS " + renderIdent(table)
		}
	}
	aliases[db+"."+schema+"."+table] = alias
	return last + 1, &tokenEdit{start: start, end: last + 1, text: text}, true
}

// collectCTENames returns the (upper-cased) names defined by WITH clauses.
func collectCTENames(toks []token) map[string]bool {
	names := map[string]bool{}
	for i := 0; i < len(toks); i++ {
		if toks[i].upper() != "WITH" {
			continue
		}
		j := nextSig(toks, i+1)
		if j < len(toks) && toks[j].upper() == "RECURSIVE" {
			j = nextSig(toks, j+1)
		}
		for j < len(toks) && (toks[j].kind == tkIdent || toks[j].kind == tkQIdent) {
			name := identName(toks[j])
			k := nextSig(toks, j+1)
			if k < len(toks) && toks[k].is("(") { // column list
				if e := matchParen(toks, k); e > 0 {
					k = nextSig(toks, e+1)
				}
			}
			if k >= len(toks) || toks[k].upper() != "AS" {
				break
			}
			names[name] = true
			k = nextSig(toks, k+1)
			if k >= len(toks) || !toks[k].is("(") {
				break
			}
			e := matchParen(toks, k)
			if e < 0 {
				break
			}
			k = nextSig(toks, e+1)
			if k >= len(toks) || !toks[k].is(",") {
				break
			}
			j = nextSig(toks, k+1)
		}
	}
	return names
}

// qualifiedColumnEdits rewrites db.schema.table.column and schema.table.column
// references to alias.column for tables resolved in this statement.
func qualifiedColumnEdits(toks []token, edits []tokenEdit, aliases map[string]string) []tokenEdit {
	if len(aliases) == 0 {
		return nil
	}
	// "SCHEMA.TABLE" → alias, for the 2-part form (dropped when ambiguous).
	short := map[string]string{}
	for key, alias := range aliases {
		k := key[strings.Index(key, ".")+1:]
		if _, dup := short[k]; dup {
			short[k] = ""
			continue
		}
		short[k] = alias
	}
	covered := func(i int) bool {
		for _, e := range edits {
			if i >= e.start && i < e.end {
				return true
			}
		}
		return false
	}
	isName := func(t token) bool { return t.kind == tkIdent || t.kind == tkQIdent }
	var out []tokenEdit
	for i := 0; i < len(toks); i++ {
		if covered(i) || !isName(toks[i]) {
			continue
		}
		if p := prevSig(toks, i); p >= 0 && toks[p].is(".") {
			continue
		}
		// Read the dotted chain (no spaces inside), up to four names.
		idx := []int{i}
		for len(idx) < 4 {
			d := idx[len(idx)-1] + 1
			if d+1 >= len(toks) || !toks[d].is(".") || !isName(toks[d+1]) {
				break
			}
			idx = append(idx, d+1)
		}
		name := func(k int) string { return identName(toks[idx[k]]) }
		alias := ""
		switch len(idx) {
		case 4:
			alias = aliases[name(0)+"."+name(1)+"."+name(2)]
			if alias != "" {
				out = append(out, tokenEdit{start: idx[0], end: idx[3], text: renderIdent(alias) + "."})
			}
		case 3:
			alias = short[name(0)+"."+name(1)]
			if alias != "" {
				out = append(out, tokenEdit{start: idx[0], end: idx[2], text: renderIdent(alias) + "."})
			}
		}
		i = idx[len(idx)-1]
	}
	return out
}

// applyTokenEdits applies non-overlapping edits to the token stream.
func applyTokenEdits(toks []token, edits []tokenEdit) string {
	if len(edits) == 0 {
		return joinTokens(toks)
	}
	sort.Slice(edits, func(a, b int) bool { return edits[a].start < edits[b].start })
	var b strings.Builder
	pos := 0
	for _, e := range edits {
		if e.start < pos {
			continue
		}
		b.WriteString(joinTokens(toks[pos:e.start]))
		b.WriteString(e.text)
		pos = e.end
	}
	b.WriteString(joinTokens(toks[pos:]))
	return b.String()
}
