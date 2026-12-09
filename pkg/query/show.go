package query

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/nnnkkk7/snowflake-emulator/pkg/config"
	"github.com/nnnkkk7/snowflake-emulator/pkg/metadata"
	"github.com/nnnkkk7/snowflake-emulator/server/types"
)

var showLikeRe = regexp.MustCompile(`(?i)\bLIKE\s+'([^']*)'`)

// stripSQLComments removes comments (outside literals) and collapses whitespace,
// for the text matching SHOW parsing does.
func stripSQLComments(sql string) string {
	return strings.Join(strings.Fields(StripSQLComments(sql)), " ")
}

// IsShowCommand reports whether SQL is a Snowflake SHOW statement.
func IsShowCommand(sql string) bool {
	return hasLeading(sql, "SHOW")
}

// executeShow handles Snowflake SHOW commands (also used by JDBC DatabaseMetaData).
func (e *Executor) executeShow(ctx context.Context, sql string) (*Result, error) {
	cleaned := stripSQLComments(stripTrailingSemicolons(sql))
	kws := leadingKeywords(cleaned, 4)
	what := ""
	for _, k := range kws[1:] {
		if k != "TERSE" {
			what = k
			break
		}
	}
	sc := SessionFromContext(ctx)

	switch what {
	case "DATABASES":
		return e.showDatabases(ctx, cleaned, sc)
	case "SCHEMAS":
		return e.showSchemas(ctx, cleaned, sc)
	case "OBJECTS", "TABLES", "VIEWS":
		kindFilter := ""
		switch what {
		case "TABLES":
			kindFilter = "TABLE"
		case "VIEWS":
			kindFilter = "VIEW"
		}
		return e.showObjects(ctx, cleaned, kindFilter, sc)
	case "COLUMNS":
		return e.showColumns(ctx, cleaned, sc)
	case "ROLES":
		return showRoles(cleaned, sc), nil
	case "GRANTS":
		return e.showGrants(ctx, cleaned, sc)
	case "PRIMARY", "IMPORTED", "EXPORTED", "UNIQUE":
		return emptyShowResult([]string{
			"created_on", "database_name", "schema_name", "table_name",
			"column_name", "key_sequence", "constraint_name", "rely", "comment",
		}), nil
	default:
		// Unsupported SHOW: return empty rather than DuckDB parser errors for JDBC.
		return emptyShowResult([]string{"created_on", "name"}), nil
	}
}

func emptyShowResult(columns []string) *Result {
	r := resultFromCols(columns, nil)
	r.Rows = [][]interface{}{}
	return r
}

// yn renders a Snowflake Y/N flag.
func yn(b bool) string {
	if b {
		return "Y"
	}
	return "N"
}

// ownerOr returns the stored owner, or the session role (which owns everything
// the session creates: every role has full access in the emulator).
func ownerOr(owner string, sc *SessionContext) string {
	if owner != "" {
		return owner
	}
	return sc.Role
}

// scopeDatabase returns the database a SHOW statement is limited to. Without
// an IN clause Snowflake shows the current database's objects.
func scopeDatabase(sql, parsed string, sc *SessionContext) string {
	if parsed != "" {
		return parsed
	}
	upper := strings.ToUpper(sql)
	if strings.Contains(upper, " IN ACCOUNT") {
		return ""
	}
	return sc.Database
}

func (e *Executor) showDatabases(ctx context.Context, sql string, sc *SessionContext) (*Result, error) {
	dbs, err := e.repo.ListDatabases(ctx)
	if err != nil {
		return nil, err
	}
	cols := []string{
		"created_on", "name", "is_default", "is_current", "origin",
		"owner", "comment", "options", "retention_time", "kind",
	}
	like := parseShowLike(sql)
	rows := make([][]interface{}, 0, len(dbs))
	for _, db := range dbs {
		if like != "" && !likeMatch(db.Name, like) {
			continue
		}
		rows = append(rows, []interface{}{
			createdOn(db.CreatedAt), db.Name, "N", yn(strings.EqualFold(db.Name, sc.Database)), "",
			ownerOr(db.Owner, sc), db.Comment, "", "1", "STANDARD",
		})
	}
	return resultFromCols(cols, rows), nil
}

func (e *Executor) showSchemas(ctx context.Context, sql string, sc *SessionContext) (*Result, error) {
	cols := []string{
		"created_on", "name", "is_default", "is_current", "database_name",
		"owner", "comment", "options", "retention_time",
	}
	dbName, _, _ := parseShowScope(sql)
	dbName = scopeDatabase(sql, dbName, sc)
	like := parseShowLike(sql)

	rows := [][]interface{}{}
	dbs, err := e.repo.ListDatabases(ctx)
	if err != nil {
		return nil, err
	}
	for _, db := range dbs {
		if dbName != "" && !strings.EqualFold(db.Name, dbName) {
			continue
		}
		schemas, err := e.repo.ListSchemas(ctx, db.ID)
		if err != nil {
			return nil, err
		}
		for _, sch := range schemas {
			if like != "" && !likeMatch(sch.Name, like) {
				continue
			}
			current := strings.EqualFold(db.Name, sc.Database) && strings.EqualFold(sch.Name, sc.Schema)
			rows = append(rows, []interface{}{
				createdOn(sch.CreatedAt), sch.Name, "N", yn(current), db.Name,
				ownerOr(sch.Owner, sc), sch.Comment, "", "1",
			})
		}
	}
	return resultFromCols(cols, rows), nil
}

func (e *Executor) showObjects(ctx context.Context, sql, kindFilter string, sc *SessionContext) (*Result, error) {
	cols := []string{
		"created_on", "name", "database_name", "schema_name", "kind",
		"comment", "cluster_by", "rows", "bytes", "owner", "retention_time",
		"owner_role_type", "is_hybrid", "is_dynamic", "is_iceberg",
	}
	dbName, schemaName, _ := parseShowScope(sql)
	if schemaName != "" && dbName == "" {
		dbName = sc.Database
	}
	dbName = scopeDatabase(sql, dbName, sc)
	like := parseShowLike(sql)

	rows := [][]interface{}{}
	dbs, err := e.repo.ListDatabases(ctx)
	if err != nil {
		return nil, err
	}
	for _, db := range dbs {
		if dbName != "" && !strings.EqualFold(db.Name, dbName) {
			continue
		}
		schemas, err := e.repo.ListSchemas(ctx, db.ID)
		if err != nil {
			return nil, err
		}
		for _, sch := range schemas {
			if schemaName != "" && !strings.EqualFold(sch.Name, schemaName) {
				continue
			}
			tables, err := e.repo.ListTables(ctx, sch.ID)
			if err != nil {
				return nil, err
			}
			for _, tbl := range tables {
				kind := "TABLE"
				if strings.Contains(strings.ToUpper(tbl.TableType), "VIEW") {
					kind = "VIEW"
				}
				if kindFilter != "" && kind != kindFilter {
					continue
				}
				if like != "" && !likeMatch(tbl.Name, like) {
					continue
				}
				rows = append(rows, []interface{}{
					createdOn(tbl.CreatedAt), tbl.Name, db.Name, sch.Name, kind,
					tbl.Comment, "", e.tableRowCount(ctx, db.Name, sch.Name, tbl.Name), int64(0),
					ownerOr(tbl.Owner, sc), "1", "ROLE", "N", "N", "N",
				})
			}
		}
	}
	return resultFromCols(cols, rows), nil
}

// tableRowCount returns the live row count of a table (0 if unavailable).
func (e *Executor) tableRowCount(ctx context.Context, db, schema, table string) int64 {
	var n int64
	if err := e.mgr.QueryRow(ctx, "SELECT COUNT(*) FROM "+physicalName(db, schema, table)).Scan(&n); err != nil {
		return 0
	}
	return n
}

func (e *Executor) showColumns(ctx context.Context, sql string, sc *SessionContext) (*Result, error) {
	cols := []string{
		"table_name", "schema_name", "column_name", "data_type", "null?",
		"default", "kind", "expression", "comment", "database_name", "autoincrement",
	}
	dbName, schemaName, tableName := parseShowScope(sql)
	if tableName != "" && schemaName == "" {
		schemaName = sc.Schema
	}
	if schemaName != "" && dbName == "" {
		dbName = sc.Database
	}
	dbName = scopeDatabase(sql, dbName, sc)
	like := parseShowLike(sql)

	rows := [][]interface{}{}
	dbs, err := e.repo.ListDatabases(ctx)
	if err != nil {
		return nil, err
	}
	for _, db := range dbs {
		if dbName != "" && !strings.EqualFold(db.Name, dbName) {
			continue
		}
		schemas, err := e.repo.ListSchemas(ctx, db.ID)
		if err != nil {
			return nil, err
		}
		for _, sch := range schemas {
			if schemaName != "" && !strings.EqualFold(sch.Name, schemaName) {
				continue
			}
			tables, err := e.repo.ListTables(ctx, sch.ID)
			if err != nil {
				return nil, err
			}
			for _, tbl := range tables {
				if tableName != "" && !strings.EqualFold(tbl.Name, tableName) {
					continue
				}
				for _, col := range parseStoredColumnDefs(tbl.ColumnDefinitions) {
					if like != "" && !likeMatch(col.Name, like) {
						continue
					}
					defVal := ""
					if col.Default != nil {
						defVal = *col.Default
					}
					rows = append(rows, []interface{}{
						tbl.Name, sch.Name, col.Name, snowflakeColumnTypeJSON(col), yn(col.Nullable),
						defVal, "COLUMN", "", "", db.Name, "",
					})
				}
			}
		}
	}
	return resultFromCols(cols, rows), nil
}

// sessionRoles returns every role the session holds: all system roles plus
// the current role (which may be a custom one set with USE ROLE).
func sessionRoles(sc *SessionContext) []string {
	roles := append([]string{}, config.AllRoles...)
	for _, r := range roles {
		if r == sc.Role {
			return roles
		}
	}
	return append(roles, sc.Role)
}

func showRoles(sql string, sc *SessionContext) *Result {
	cols := []string{
		"created_on", "name", "is_default", "is_current", "is_inherited",
		"assigned_to_users", "granted_to_roles", "granted_roles", "owner", "comment",
	}
	like := parseShowLike(sql)
	rows := [][]interface{}{}
	for _, r := range sessionRoles(sc) {
		if like != "" && !likeMatch(r, like) {
			continue
		}
		rows = append(rows, []interface{}{
			createdOn(time.Time{}), r, yn(r == config.DefaultRole), yn(r == sc.Role), "N",
			int64(1), int64(0), int64(0), "", "",
		})
	}
	return resultFromCols(cols, rows)
}

// showGrants reports that the current role owns everything (the emulator
// grants every user full read/write access).
func (e *Executor) showGrants(ctx context.Context, sql string, sc *SessionContext) (*Result, error) {
	upper := strings.ToUpper(sql)
	if strings.Contains(upper, " TO USER") || strings.Contains(upper, " OF ROLE") {
		cols := []string{"created_on", "role", "granted_to", "grantee_name", "granted_by"}
		rows := [][]interface{}{}
		for _, r := range sessionRoles(sc) {
			rows = append(rows, []interface{}{createdOn(time.Time{}), r, "USER", sc.User, ""})
		}
		return resultFromCols(cols, rows), nil
	}

	cols := []string{
		"created_on", "privilege", "granted_on", "name", "granted_to",
		"grantee_name", "grant_option", "granted_by",
	}
	rows := [][]interface{}{}
	grant := func(privilege, on, name string) {
		rows = append(rows, []interface{}{createdOn(time.Time{}), privilege, on, name, "ROLE", sc.Role, "true", sc.Role})
	}
	// Every role holds every privilege on the account and owns every object.
	grant("ALL", "ACCOUNT", "EMULATOR")
	dbs, err := e.repo.ListDatabases(ctx)
	if err != nil {
		return nil, err
	}
	for _, db := range dbs {
		grant("OWNERSHIP", "DATABASE", db.Name)
		schemas, err := e.repo.ListSchemas(ctx, db.ID)
		if err != nil {
			return nil, err
		}
		for _, sch := range schemas {
			grant("OWNERSHIP", "SCHEMA", db.Name+"."+sch.Name)
			tables, err := e.repo.ListTables(ctx, sch.ID)
			if err != nil {
				return nil, err
			}
			for _, tbl := range tables {
				grant("OWNERSHIP", "TABLE", db.Name+"."+sch.Name+"."+tbl.Name)
			}
		}
	}
	return resultFromCols(cols, rows), nil
}

func parseStoredColumnDefs(raw string) []metadata.ColumnDef {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	// Prefer JSON if present.
	var cols []metadata.ColumnDef
	if strings.HasPrefix(raw, "[") {
		if err := json.Unmarshal([]byte(raw), &cols); err == nil {
			return cols
		}
	}
	// Repository format: name:type:nullable:primarykey:default;...
	if strings.Contains(raw, ":") {
		for _, part := range strings.Split(raw, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			fields := strings.SplitN(part, ":", 5)
			if len(fields) < 2 || fields[0] == "" {
				continue
			}
			col := metadata.ColumnDef{
				Name:     fields[0],
				Type:     strings.ToUpper(fields[1]),
				Nullable: true,
			}
			if len(fields) >= 3 {
				col.Nullable = strings.EqualFold(fields[2], "true")
			}
			if len(fields) >= 4 {
				col.PrimaryKey = strings.EqualFold(fields[3], "true")
			}
			if len(fields) >= 5 && fields[4] != "" {
				def := fields[4]
				col.Default = &def
			}
			cols = append(cols, col)
		}
		if len(cols) > 0 {
			return cols
		}
	}
	// Fallback: "NAME TYPE, NAME TYPE NULL"
	parts := strings.Split(raw, ",")
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		fields := strings.Fields(p)
		if len(fields) == 0 {
			continue
		}
		col := metadata.ColumnDef{Name: fields[0], Type: "TEXT", Nullable: true}
		if len(fields) > 1 {
			col.Type = strings.ToUpper(fields[1])
		}
		upper := strings.ToUpper(p)
		if strings.Contains(upper, "NOT NULL") {
			col.Nullable = false
		}
		cols = append(cols, col)
	}
	return cols
}

// snowflakeColumnTypeJSON renders the data_type JSON of SHOW COLUMNS.
func snowflakeColumnTypeJSON(col metadata.ColumnDef) string {
	sf := MapDuckDBTypeToSnowflake(col.Type)
	switch strings.ToUpper(col.Type) { // Snowflake type names in older metadata
	case "NUMBER", "NUMERIC", "FIXED":
		sf = sfFixed
	case "STRING", "TEXT", "VARCHAR", "CHAR":
		sf = sfText
	}
	switch sf {
	case sfFixed:
		p, s := int64(38), int64(0)
		if pp, ss, ok := parseDecimalModifier(col.Type); ok {
			p, s = pp, ss
		}
		return fmt.Sprintf(`{"type":"FIXED","precision":%d,"scale":%d,"nullable":%t}`, p, s, col.Nullable)
	case sfText:
		return fmt.Sprintf(`{"type":"TEXT","length":%d,"byteLength":%d,"nullable":%t,"fixed":false}`,
			maxTextLength, maxTextLength, col.Nullable)
	case sfBinary:
		return fmt.Sprintf(`{"type":"BINARY","length":%d,"byteLength":%d,"nullable":%t,"fixed":false}`,
			maxBinaryLength, maxBinaryLength, col.Nullable)
	case sfTime, sfTimestampNTZ, sfTimestampLTZ, sfTimestampTZ:
		return fmt.Sprintf(`{"type":"%s","precision":0,"scale":9,"nullable":%t}`, strings.ToUpper(sf), col.Nullable)
	default:
		return fmt.Sprintf(`{"type":"%s","nullable":%t}`, strings.ToUpper(sf), col.Nullable)
	}
}

func parseShowLike(sql string) string {
	m := showLikeRe.FindStringSubmatch(sql)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

// parseShowScope extracts database/schema/table from IN clauses.
func parseShowScope(sql string) (database, schema, table string) {
	upper := strings.ToUpper(sql)
	idx := strings.LastIndex(upper, " IN ")
	if idx < 0 {
		return "", "", ""
	}
	rest := strings.TrimSpace(sql[idx+4:])
	restUpper := strings.ToUpper(rest)

	switch {
	case strings.HasPrefix(restUpper, "ACCOUNT"):
		return "", "", ""
	case strings.HasPrefix(restUpper, "DATABASE"):
		name := strings.TrimSpace(rest[len("DATABASE"):])
		return strings.ToUpper(unquoteIdent(firstIdent(name))), "", ""
	case strings.HasPrefix(restUpper, "SCHEMA"):
		name := strings.TrimSpace(rest[len("SCHEMA"):])
		parts := splitQualified(name)
		switch len(parts) {
		case 2:
			return parts[0], parts[1], ""
		case 1:
			return "", parts[0], ""
		}
		return "", "", ""
	case strings.HasPrefix(restUpper, "TABLE"), strings.HasPrefix(restUpper, "VIEW"):
		name := strings.TrimSpace(rest[strings.Index(restUpper, " ")+1:])
		return splitScopeName(name)
	default:
		// Bare name: db.schema.table | schema.table | table
		return splitScopeName(rest)
	}
}

func splitScopeName(name string) (database, schema, table string) {
	parts := splitQualified(name)
	switch len(parts) {
	case 3:
		return parts[0], parts[1], parts[2]
	case 2:
		return "", parts[0], parts[1]
	case 1:
		return "", "", parts[0]
	}
	return "", "", ""
}

func firstIdent(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	parts := splitQualified(s)
	if len(parts) == 0 {
		return ""
	}
	return parts[0]
}

func splitQualified(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var parts []string
	var cur strings.Builder
	inQuote := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch == '"':
			inQuote = !inQuote
		case ch == '.' && !inQuote:
			parts = append(parts, strings.ToUpper(unquoteIdent(cur.String())))
			cur.Reset()
		case ch == ' ' && !inQuote:
			// stop at trailing clauses
			if cur.Len() > 0 {
				parts = append(parts, strings.ToUpper(unquoteIdent(cur.String())))
				return parts
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if cur.Len() > 0 {
		parts = append(parts, strings.ToUpper(unquoteIdent(cur.String())))
	}
	return parts
}

func unquoteIdent(s string) string {
	return strings.Trim(strings.TrimSpace(s), `"`)
}

func likeMatch(value, pattern string) bool {
	// Snowflake LIKE: % and _ wildcards, case-insensitive for SHOW.
	re := regexp.QuoteMeta(strings.ToUpper(pattern))
	re = strings.ReplaceAll(re, "%", ".*")
	re = strings.ReplaceAll(re, "_", ".")
	matched, _ := regexp.MatchString("^"+re+"$", strings.ToUpper(value))
	return matched
}

// createdOn returns a SHOW created_on value (a TIMESTAMP_LTZ in Snowflake).
func createdOn(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

// showColumnType is the Snowflake type of a SHOW result column.
func showColumnType(name string) string {
	switch name {
	case "created_on":
		return sfTimestampLTZ
	case "rows", "bytes", "assigned_to_users", "granted_to_roles", "granted_roles":
		return sfFixed
	}
	return sfText
}

func resultFromCols(cols []string, rows [][]interface{}) *Result {
	metas := make([]types.ColumnMetadata, len(cols))
	for i, c := range cols {
		meta := types.ColumnMetadata{Name: c, Type: showColumnType(c), Nullable: true}
		switch meta.Type {
		case sfText:
			meta.Length, meta.ByteLength = maxTextLength, maxTextLength
		case sfFixed:
			meta.Precision = 38
		case sfTimestampLTZ:
			meta.Scale = 3
		}
		metas[i] = meta
	}
	if rows == nil {
		rows = [][]interface{}{}
	}
	return &Result{Columns: cols, ColumnTypes: metas, Rows: rows}
}
