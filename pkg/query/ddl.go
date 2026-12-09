package query

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/nnnkkk7/snowflake-emulator/pkg/metadata"
)

// Snowflake error texts the emulator reproduces.
const (
	errObjectNotExist = "SQL compilation error:\nObject does not exist, or operation cannot be performed."
)

func errDatabaseNotExist(db string) error {
	return fmt.Errorf("SQL compilation error:\nDatabase '%s' does not exist or not authorized.", db)
}

func errSchemaNotExist(db, schema string) error {
	return fmt.Errorf("SQL compilation error:\nSchema '%s.%s' does not exist or not authorized.", db, schema)
}

func errTableNotExist(db, schema, table string) error {
	return fmt.Errorf("SQL compilation error:\nTable '%s.%s.%s' does not exist or not authorized.", db, schema, table)
}

func errObjectExists(name string) error {
	return fmt.Errorf("SQL compilation error:\nObject '%s' already exists.", name)
}

// readObjectName reads a dotted object name starting at toks[j]. It returns
// the unquoted parts and the index after the name; "db..name" means schema PUBLIC.
func readObjectName(toks []token, j int) ([]string, int) {
	var parts []string
	end := j
	for j < len(toks) && (toks[j].kind == tkIdent || toks[j].kind == tkQIdent) {
		parts = append(parts, identName(toks[j]))
		end = j + 1
		d := nextSig(toks, j+1)
		if d >= len(toks) || !toks[d].is(".") || len(parts) == 3 {
			break
		}
		k := nextSig(toks, d+1)
		if k < len(toks) && toks[k].is(".") && len(parts) == 1 {
			parts = append(parts, "PUBLIC")
			k = nextSig(toks, k+1)
		}
		j = k
	}
	return parts, end
}

// parseNameAfter finds the first top-level keyword (TABLE, SCHEMA, ...) and
// reads the object name after it, skipping IF [NOT] EXISTS.
func parseNameAfter(sql, keyword string) (parts []string, ifClause bool) {
	toks := tokenize(sql)
	for i := 0; i < len(toks); i++ {
		if !toks[i].significant() || toks[i].upper() != keyword {
			continue
		}
		j := nextSig(toks, i+1)
		k := skipIfExists(toks, j)
		parts, _ = readObjectName(toks, k)
		return parts, k != j
	}
	return nil, false
}

// qualifyName completes a 1-3 part object name with the session's database and schema.
func qualifyName(parts []string, sc *SessionContext) (db, schema, name string) {
	db, schema = sc.Database, sc.Schema
	switch len(parts) {
	case 1:
		name = parts[0]
	case 2:
		schema, name = parts[0], parts[1]
	case 3:
		db, schema, name = parts[0], parts[1], parts[2]
	}
	return db, schema, name
}

// qualifySchema completes a 1-2 part schema name with the session's database.
func qualifySchema(parts []string, sc *SessionContext) (db, schema string) {
	switch len(parts) {
	case 1:
		return sc.Database, parts[0]
	case 2:
		return parts[0], parts[1]
	}
	return "", ""
}

// physicalName renders the DuckDB name of Snowflake object db.schema.name.
func physicalName(db, schema, name string) string {
	return renderIdent(db) + "." + renderIdent(schema+"_"+name)
}

// objectNameAfter parses the object after keyword and qualifies it with the session.
func (e *Executor) objectNameAfter(ctx context.Context, sql, keyword string) (db, schema, name string, ok bool) {
	parts, _ := parseNameAfter(sql, keyword)
	if len(parts) == 0 {
		return "", "", "", false
	}
	db, schema, name = qualifyName(parts, SessionFromContext(ctx))
	return db, schema, name, true
}

// accessControlObjects are object kinds whose DDL is accepted and ignored:
// the emulator grants every user full access, so roles, users, warehouses and
// integrations have no effect.
var accessControlObjects = map[string]bool{
	"ROLE": true, "USER": true, "WAREHOUSE": true, "RESOURCE": true, "NETWORK": true,
	"INTEGRATION": true, "SECURITY": true, "STORAGE": true, "API": true, "NOTIFICATION": true,
}

// isAccessControlNoOp reports whether a statement only changes privileges,
// roles, users, warehouses or session settings: these succeed without effect.
func isAccessControlNoOp(kws []string) bool {
	if len(kws) == 0 {
		return false
	}
	if len(kws) >= 3 && kws[1] == "DATABASE" && kws[2] == "ROLE" {
		return true // CREATE/DROP/ALTER DATABASE ROLE
	}
	switch kws[0] {
	case "GRANT", "REVOKE":
		return true
	case "CREATE":
		for _, k := range kws[1:] {
			if k == "OR" || k == "REPLACE" {
				continue
			}
			return accessControlObjects[k]
		}
	case "DROP", "ALTER":
		return len(kws) > 1 && (accessControlObjects[kws[1]] || kws[1] == "SESSION" || kws[1] == "ACCOUNT")
	}
	return false
}

// statusMessageFor returns the status text Snowflake reports for a statement
// that executed without returning rows or counts.
func statusMessageFor(sql string) string {
	kws := leadingKeywords(sql, 2)
	if len(kws) < 2 {
		return StatusSuccess
	}
	switch kws[0] {
	case "CREATE":
		kind := createObjectKind(sql)
		if kind == "" {
			return StatusSuccess
		}
		parts, _ := parseNameAfter(sql, kind)
		if len(parts) == 0 {
			return StatusSuccess
		}
		return fmt.Sprintf("%s %s successfully created.", titleWord(kind), parts[len(parts)-1])
	case "DROP":
		parts, _ := parseNameAfter(sql, kws[1])
		if len(parts) == 0 {
			return StatusSuccess
		}
		return fmt.Sprintf("%s successfully dropped.", parts[len(parts)-1])
	}
	return StatusSuccess
}

func titleWord(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + strings.ToLower(s[1:])
}

// executeUse handles USE [DATABASE|SCHEMA|ROLE|WAREHOUSE|SECONDARY ROLES] name.
// It validates the target and updates the session context in ctx.
func (e *Executor) executeUse(ctx context.Context, sql string) (*ExecResult, error) {
	toks := tokenize(sql)
	j := nextSig(toks, nextSig(toks, 0)+1)
	kind := ""
	if j < len(toks) {
		switch toks[j].upper() {
		case "DATABASE", "SCHEMA", "ROLE", "WAREHOUSE":
			kind = toks[j].upper()
			j = nextSig(toks, j+1)
		case "SECONDARY":
			return statusResult(StatusSuccess), nil
		}
	}
	parts, _ := readObjectName(toks, j)
	if len(parts) == 0 {
		return nil, fmt.Errorf("SQL compilation error:\nsyntax error: missing object name in USE")
	}

	sc := SessionFromContext(ctx)
	switch kind {
	case "ROLE":
		sc.Role = parts[0]
		return statusResult(StatusSuccess), nil
	case "WAREHOUSE":
		sc.Warehouse = parts[0]
		return statusResult(StatusSuccess), nil
	}

	if kind == "DATABASE" || (kind == "" && len(parts) == 1) {
		if _, err := e.repo.GetDatabaseByName(ctx, parts[0]); err != nil {
			return nil, fmt.Errorf("%s", errObjectNotExist)
		}
		sc.Database = parts[0]
		sc.Schema = "PUBLIC"
		return statusResult(StatusSuccess), nil
	}

	db, schema := qualifySchema(parts, sc)
	if db == "" {
		return nil, fmt.Errorf("%s", errObjectNotExist)
	}
	d, err := e.repo.GetDatabaseByName(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("%s", errObjectNotExist)
	}
	if _, err := e.repo.GetSchemaByName(ctx, d.ID, schema); err != nil {
		return nil, fmt.Errorf("%s", errObjectNotExist)
	}
	sc.Database, sc.Schema = db, schema
	return statusResult(StatusSuccess), nil
}

// executeCreateDatabase handles CREATE [OR REPLACE] DATABASE [IF NOT EXISTS] name.
// Like Snowflake, the new database (and its PUBLIC schema) becomes current.
func (e *Executor) executeCreateDatabase(ctx context.Context, sql string) (*ExecResult, error) {
	parts, ifNotExists := parseNameAfter(sql, "DATABASE")
	if len(parts) != 1 {
		return nil, fmt.Errorf("failed to parse DATABASE name from SQL")
	}
	name := parts[0]
	orReplace := hasLeading(sql, "CREATE", "OR", "REPLACE")

	if existing, err := e.repo.GetDatabaseByName(ctx, name); err == nil {
		switch {
		case orReplace:
			if err := e.repo.DropDatabase(ctx, existing.ID); err != nil {
				return nil, fmt.Errorf("drop database error: %w", err)
			}
		case ifNotExists:
			return statusResult(fmt.Sprintf("%s already exists, statement succeeded.", name)), nil
		default:
			return nil, errObjectExists(name)
		}
	}

	db, err := e.repo.CreateDatabase(ctx, name, "")
	if err != nil {
		return nil, fmt.Errorf("create database error: %w", err)
	}
	// Snowflake databases start with a PUBLIC schema.
	if _, err := e.repo.CreateSchema(ctx, db.ID, "PUBLIC", ""); err != nil && !strings.Contains(err.Error(), "already exists") {
		return nil, fmt.Errorf("create PUBLIC schema error: %w", err)
	}

	sc := SessionFromContext(ctx)
	sc.Database, sc.Schema = name, "PUBLIC"
	return statusResult(fmt.Sprintf("Database %s successfully created.", name)), nil
}

// executeDropDatabase handles DROP DATABASE [IF EXISTS] name.
func (e *Executor) executeDropDatabase(ctx context.Context, sql string) (*ExecResult, error) {
	parts, ifExists := parseNameAfter(sql, "DATABASE")
	if len(parts) != 1 {
		return nil, fmt.Errorf("failed to parse DATABASE name from SQL")
	}
	name := parts[0]

	db, err := e.repo.GetDatabaseByName(ctx, name)
	if err != nil {
		if ifExists {
			return statusResult(fmt.Sprintf("Drop statement executed successfully (%s already dropped).", name)), nil
		}
		return nil, errDatabaseNotExist(name)
	}
	if err := e.repo.DropDatabase(ctx, db.ID); err != nil {
		return nil, fmt.Errorf("drop database error: %w", err)
	}
	return statusResult(fmt.Sprintf("%s successfully dropped.", name)), nil
}

// executeCreateSchema handles CREATE [OR REPLACE] SCHEMA [IF NOT EXISTS] [db.]name.
// Like Snowflake, the new schema becomes current.
func (e *Executor) executeCreateSchema(ctx context.Context, sql string) (*ExecResult, error) {
	parts, ifNotExists := parseNameAfter(sql, "SCHEMA")
	sc := SessionFromContext(ctx)
	dbName, schemaName := qualifySchema(parts, sc)
	if schemaName == "" {
		return nil, fmt.Errorf("failed to parse SCHEMA name from SQL")
	}
	orReplace := hasLeading(sql, "CREATE", "OR", "REPLACE")

	db, err := e.repo.GetDatabaseByName(ctx, dbName)
	if err != nil {
		return nil, errDatabaseNotExist(dbName)
	}

	if existing, err := e.repo.GetSchemaByName(ctx, db.ID, schemaName); err == nil {
		switch {
		case orReplace:
			if err := e.dropSchema(ctx, db, existing); err != nil {
				return nil, err
			}
		case ifNotExists:
			return statusResult(fmt.Sprintf("%s already exists, statement succeeded.", schemaName)), nil
		default:
			return nil, errObjectExists(dbName + "." + schemaName)
		}
	}

	if _, err := e.repo.CreateSchema(ctx, db.ID, schemaName, ""); err != nil {
		return nil, fmt.Errorf("create schema error: %w", err)
	}
	sc.Database, sc.Schema = dbName, schemaName
	return statusResult(fmt.Sprintf("Schema %s successfully created.", schemaName)), nil
}

// executeDropSchema handles DROP SCHEMA [IF EXISTS] [db.]name, dropping its objects.
func (e *Executor) executeDropSchema(ctx context.Context, sql string) (*ExecResult, error) {
	parts, ifExists := parseNameAfter(sql, "SCHEMA")
	dbName, schemaName := qualifySchema(parts, SessionFromContext(ctx))
	if schemaName == "" {
		return nil, fmt.Errorf("failed to parse SCHEMA name from SQL")
	}
	dropped := statusResult(fmt.Sprintf("Drop statement executed successfully (%s already dropped).", schemaName))

	db, err := e.repo.GetDatabaseByName(ctx, dbName)
	if err != nil {
		if ifExists {
			return dropped, nil
		}
		return nil, errDatabaseNotExist(dbName)
	}
	sch, err := e.repo.GetSchemaByName(ctx, db.ID, schemaName)
	if err != nil {
		if ifExists {
			return dropped, nil
		}
		return nil, errSchemaNotExist(dbName, schemaName)
	}
	if err := e.dropSchema(ctx, db, sch); err != nil {
		return nil, err
	}
	return statusResult(fmt.Sprintf("%s successfully dropped.", schemaName)), nil
}

// dropSchema drops a schema's tables and views and its metadata.
func (e *Executor) dropSchema(ctx context.Context, db *metadata.Database, sch *metadata.Schema) error {
	// Objects are stored as DB.SCHEMA_NAME; another schema's name may share the
	// prefix (S and S_X), so an object belongs to the longest matching schema.
	schemas, err := e.repo.ListSchemas(ctx, db.ID)
	if err != nil {
		return fmt.Errorf("drop schema error: %w", err)
	}
	owner := func(object string) string {
		best := ""
		for _, s := range schemas {
			if strings.HasPrefix(strings.ToUpper(object), strings.ToUpper(s.Name)+"_") && len(s.Name) > len(best) {
				best = s.Name
			}
		}
		return best
	}

	rows, err := e.mgr.Query(ctx, `SELECT table_name, 'TABLE' FROM duckdb_tables() WHERE NOT internal AND upper(schema_name) = upper(?)
		UNION ALL SELECT view_name, 'VIEW' FROM duckdb_views() WHERE NOT internal AND upper(schema_name) = upper(?)`, db.Name, db.Name)
	if err != nil {
		return fmt.Errorf("drop schema error: %w", err)
	}
	type object struct{ name, kind string }
	var objects []object
	for rows.Next() {
		var o object
		if rows.Scan(&o.name, &o.kind) == nil && strings.EqualFold(owner(o.name), sch.Name) {
			objects = append(objects, o)
		}
	}
	_ = rows.Close()

	for _, o := range objects {
		stmt := fmt.Sprintf("DROP %s IF EXISTS %s.%s", o.kind, renderIdent(db.Name), renderIdent(o.name))
		if _, err := e.mgr.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("drop schema error: %w", err)
		}
	}
	if err := e.repo.DropSchema(ctx, sch.ID); err != nil {
		return fmt.Errorf("drop schema error: %w", err)
	}
	return nil
}

// ensureSchema checks that the database and schema of a new table exist.
// The session's current database/schema are created on demand (the emulator
// starts empty); anything else must exist, as in Snowflake.
func (e *Executor) ensureSchema(ctx context.Context, dbName, schemaName string) (*metadata.Schema, error) {
	sc := SessionFromContext(ctx)
	db, err := e.repo.GetDatabaseByName(ctx, dbName)
	if err != nil {
		if dbName != sc.Database {
			return nil, errDatabaseNotExist(dbName)
		}
		if db, err = e.repo.CreateDatabase(ctx, dbName, ""); err != nil {
			return nil, fmt.Errorf("create database error: %w", err)
		}
	}
	sch, err := e.repo.GetSchemaByName(ctx, db.ID, schemaName)
	if err != nil {
		if dbName != sc.Database || (schemaName != sc.Schema && schemaName != "PUBLIC") {
			return nil, errSchemaNotExist(dbName, schemaName)
		}
		if sch, err = e.repo.CreateSchema(ctx, db.ID, schemaName, ""); err != nil {
			return nil, fmt.Errorf("create schema error: %w", err)
		}
	}
	return sch, nil
}

// executeCreateTable handles CREATE TABLE: it checks the target like Snowflake,
// rewrites Snowflake-only clauses, creates the table and registers its columns.
func (e *Executor) executeCreateTable(ctx context.Context, sql string) (*ExecResult, error) {
	parts, ifNotExists := parseNameAfter(sql, "TABLE")
	if len(parts) == 0 {
		return e.executeRaw(ctx, sql)
	}
	dbName, schemaName, tableName := qualifyName(parts, SessionFromContext(ctx))
	orReplace := hasLeading(sql, "CREATE", "OR", "REPLACE")

	if _, err := e.ensureSchema(ctx, dbName, schemaName); err != nil {
		return nil, err
	}

	if e.physicalExists(ctx, dbName, schemaName, tableName) && !orReplace {
		if ifNotExists {
			return statusResult(fmt.Sprintf("%s already exists, statement succeeded.", tableName)), nil
		}
		return nil, errObjectExists(dbName + "." + schemaName + "." + tableName)
	}

	if _, err := e.executeRaw(ctx, rewriteCreateTable(sql)); err != nil {
		return nil, fmt.Errorf("create table execution error: %w", err)
	}
	e.syncTableMetadata(ctx, dbName, schemaName, tableName)
	return statusResult(fmt.Sprintf("Table %s successfully created.", tableName)), nil
}

// executeDropTable handles DROP TABLE [IF EXISTS] name and its metadata.
func (e *Executor) executeDropTable(ctx context.Context, sql string) (*ExecResult, error) {
	parts, ifExists := parseNameAfter(sql, "TABLE")
	if len(parts) == 0 {
		return e.executeRaw(ctx, sql)
	}
	dbName, schemaName, tableName := qualifyName(parts, SessionFromContext(ctx))

	if !e.physicalExists(ctx, dbName, schemaName, tableName) {
		// A DuckDB-native name (created outside the Snowflake namespace).
		lookup := e.objectLookup(ctx)
		if (len(parts) == 1 && lookup("", parts[0])) || (len(parts) == 2 && lookup(parts[0], parts[1])) {
			res, err := e.executeRaw(ctx, sql)
			if err != nil {
				return nil, err
			}
			res.Status = fmt.Sprintf("%s successfully dropped.", tableName)
			return res, nil
		}
		if ifExists {
			return statusResult(fmt.Sprintf("Drop statement executed successfully (%s already dropped).", tableName)), nil
		}
		return nil, errTableNotExist(dbName, schemaName, tableName)
	}

	if _, err := e.mgr.Exec(ctx, "DROP TABLE "+physicalName(dbName, schemaName, tableName)); err != nil {
		return nil, fmt.Errorf("drop table execution error: %w", err)
	}
	e.deleteTableMetadata(ctx, dbName, schemaName, tableName)
	return statusResult(fmt.Sprintf("%s successfully dropped.", tableName)), nil
}

// tableMetadata returns the schema and (if registered) table metadata of db.schema.table.
func (e *Executor) tableMetadata(ctx context.Context, dbName, schemaName, tableName string) (*metadata.Schema, *metadata.Table) {
	db, err := e.repo.GetDatabaseByName(ctx, dbName)
	if err != nil {
		return nil, nil
	}
	sch, err := e.repo.GetSchemaByName(ctx, db.ID, schemaName)
	if err != nil {
		return nil, nil
	}
	tbl, err := e.repo.GetTableByName(ctx, sch.ID, tableName)
	if err != nil {
		return sch, nil
	}
	return sch, tbl
}

// deleteTableMetadata removes a table's metadata row without touching DuckDB.
func (e *Executor) deleteTableMetadata(ctx context.Context, dbName, schemaName, tableName string) {
	if _, tbl := e.tableMetadata(ctx, dbName, schemaName, tableName); tbl != nil {
		if _, err := e.mgr.Exec(ctx, "DELETE FROM _metadata_tables WHERE id = ?", tbl.ID); err != nil {
			log.Printf("metadata delete %s.%s.%s: %v", dbName, schemaName, tableName, err)
		}
	}
}

// syncTableMetadata (re)registers a table's columns, read from DuckDB's catalog,
// so SHOW TABLES / SHOW COLUMNS match the real table (also after CTAS and ALTER).
func (e *Executor) syncTableMetadata(ctx context.Context, dbName, schemaName, tableName string) {
	rows, err := e.mgr.Query(ctx, `SELECT column_name, data_type, is_nullable FROM duckdb_columns()
		WHERE upper(schema_name) = upper(?) AND upper(table_name) = upper(?) ORDER BY column_index`,
		dbName, schemaName+"_"+tableName)
	if err != nil {
		log.Printf("metadata columns %s.%s.%s: %v", dbName, schemaName, tableName, err)
		return
	}
	var cols []metadata.ColumnDef
	for rows.Next() {
		var c metadata.ColumnDef
		if rows.Scan(&c.Name, &c.Type, &c.Nullable) == nil {
			cols = append(cols, c)
		}
	}
	_ = rows.Close()
	if len(cols) == 0 {
		return
	}

	sch, tbl := e.tableMetadata(ctx, dbName, schemaName, tableName)
	if sch == nil {
		return
	}
	if tbl != nil {
		e.deleteTableMetadata(ctx, dbName, schemaName, tableName)
	}
	if _, err := e.repo.CreateTable(ctx, sch.ID, tableName, cols, ""); err != nil {
		log.Printf("metadata register table %s.%s.%s: %v", dbName, schemaName, tableName, err)
	}
}

// tableOptionKeys are Snowflake "KEY = value" table properties DuckDB lacks.
var tableOptionKeys = map[string]bool{
	"COMMENT": true, "DATA_RETENTION_TIME_IN_DAYS": true, "MAX_DATA_EXTENSION_TIME_IN_DAYS": true,
	"CHANGE_TRACKING": true, "ENABLE_SCHEMA_EVOLUTION": true, "DEFAULT_DDL_COLLATION": true,
	"STAGE_FILE_FORMAT": true, "STAGE_COPY_OPTIONS": true,
}

// rewriteCreateTable turns Snowflake CREATE TABLE syntax into what DuckDB
// accepts: table kind modifiers (TEMPORARY, TRANSIENT, ...) are dropped (the
// table lives in its schema like any other), CLONE/LIKE become CTAS, and
// Snowflake-only column and table properties are removed.
//
//nolint:gocyclo // walks the parts of a CREATE TABLE statement
func rewriteCreateTable(sql string) string {
	toks := tokenize(sql)
	var edits []tokenEdit

	j := nextSig(toks, nextSig(toks, 0)+1)
	for j < len(toks) && toks[j].upper() != "TABLE" {
		switch toks[j].upper() {
		case "LOCAL", "GLOBAL", "TEMP", "TEMPORARY", "VOLATILE", "TRANSIENT":
			edits = append(edits, tokenEdit{start: j, end: j + 1, text: ""})
		}
		j = nextSig(toks, j+1)
	}
	if j >= len(toks) {
		return sql
	}
	_, j = readObjectName(toks, skipIfExists(toks, nextSig(toks, j+1)))

	n := nextSig(toks, j)
	if n < len(toks) && (toks[n].upper() == "CLONE" || toks[n].upper() == "LIKE") {
		src := nextSig(toks, n+1)
		_, end := readObjectName(toks, src)
		if end > src {
			text := " AS SELECT * FROM " + joinTokens(toks[src:end])
			if toks[n].upper() == "LIKE" {
				text += " LIMIT 0"
			}
			edits = append(edits, tokenEdit{start: n, end: len(toks), text: text})
			return applyTokenEdits(toks, edits)
		}
	}

	if n < len(toks) && toks[n].is("(") {
		if closeIdx := matchParen(toks, n); closeIdx > 0 {
			edits = append(edits, columnDefEdits(toks, n, closeIdx)...)
			j = closeIdx + 1
		}
	}

	for k := nextSig(toks, j); k < len(toks); k = nextSig(toks, k+1) {
		u := toks[k].upper()
		if u == "AS" {
			break
		}
		switch {
		case u == "CLUSTER":
			p := nextSig(toks, nextSig(toks, k+1)+1)
			if p < len(toks) && toks[p].is("(") {
				if e := matchParen(toks, p); e > 0 {
					edits = append(edits, tokenEdit{start: k, end: e + 1, text: ""})
					k = e
				}
			}
		case u == "COPY":
			if g := nextSig(toks, k+1); g < len(toks) && toks[g].upper() == "GRANTS" {
				edits = append(edits, tokenEdit{start: k, end: g + 1, text: ""})
				k = g
			}
		case tableOptionKeys[u]:
			eq := nextSig(toks, k+1)
			if eq >= len(toks) || !toks[eq].is("=") {
				continue
			}
			v := nextSig(toks, eq+1)
			if v >= len(toks) {
				continue
			}
			end := v
			if toks[v].is("(") {
				if e := matchParen(toks, v); e > 0 {
					end = e
				}
			}
			edits = append(edits, tokenEdit{start: k, end: end + 1, text: ""})
			k = end
		}
	}
	if len(edits) == 0 {
		return sql
	}
	return applyTokenEdits(toks, edits)
}

// columnDefEdits removes Snowflake-only column properties inside a column
// list: COMMENT '...', COLLATE '...', AUTOINCREMENT/IDENTITY [(s, i)] [START n] [INCREMENT n] [ORDER|NOORDER].
func columnDefEdits(toks []token, open, closeIdx int) []tokenEdit {
	var edits []tokenEdit
	depth := 0
	for k := open + 1; k < closeIdx; k++ {
		t := toks[k]
		switch {
		case t.is("("):
			depth++
			continue
		case t.is(")"):
			depth--
			continue
		}
		if depth != 0 || t.kind != tkIdent {
			continue
		}
		p := prevSig(toks, k)
		if p >= 0 && (toks[p].is("(") || toks[p].is(",")) {
			continue // a column name, not a property
		}
		switch t.upper() {
		case "COMMENT", "COLLATE":
			if s := nextSig(toks, k+1); s < closeIdx && toks[s].kind == tkString {
				edits = append(edits, tokenEdit{start: k, end: s + 1, text: ""})
				k = s
			}
		case "AUTOINCREMENT", "IDENTITY":
			end := k
			m := nextSig(toks, k+1)
			if m < closeIdx && toks[m].is("(") {
				if e := matchParen(toks, m); e > 0 {
					end = e
					m = nextSig(toks, e+1)
				}
			}
		props:
			for m < closeIdx {
				switch toks[m].upper() {
				case "START", "INCREMENT":
					if v := nextSig(toks, m+1); v < closeIdx && toks[v].kind == tkNumber {
						end = v
						m = nextSig(toks, v+1)
						continue
					}
				case "ORDER", "NOORDER":
					end = m
					m = nextSig(toks, m+1)
					continue
				}
				break props
			}
			edits = append(edits, tokenEdit{start: k, end: end + 1, text: ""})
			k = end
		}
	}
	return edits
}
