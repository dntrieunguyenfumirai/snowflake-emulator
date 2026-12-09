package query

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/nnnkkk7/snowflake-emulator/pkg/connection"
	"github.com/nnnkkk7/snowflake-emulator/pkg/metadata"
)

// Executor executes SQL queries against DuckDB with Snowflake SQL translation.
//
// Every statement goes through the same pipeline: comments are stripped,
// object names are resolved against the session's current database/schema
// (see name_resolver.go), and the result is translated to DuckDB SQL. The
// session context travels in ctx (WithSessionContext); USE statements update it.
type Executor struct {
	mgr            *connection.Manager
	repo           *metadata.Repository
	translator     *Translator
	copyProcessor  *CopyProcessor
	mergeProcessor *MergeProcessor
}

// ExecutorOption configures an Executor.
type ExecutorOption func(*Executor)

// WithCopyProcessor sets the COPY processor for executing COPY INTO statements.
func WithCopyProcessor(processor *CopyProcessor) ExecutorOption {
	return func(e *Executor) {
		e.copyProcessor = processor
	}
}

// WithMergeProcessor sets the MERGE processor for executing MERGE INTO statements.
func WithMergeProcessor(processor *MergeProcessor) ExecutorOption {
	return func(e *Executor) {
		e.mergeProcessor = processor
	}
}

// NewExecutor creates a new query executor.
func NewExecutor(mgr *connection.Manager, repo *metadata.Repository, opts ...ExecutorOption) *Executor {
	e := &Executor{
		mgr:        mgr,
		repo:       repo,
		translator: NewTranslator(),
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// Configure applies options to an existing Executor.
// Use this to resolve circular dependencies when processors need the executor reference.
func (e *Executor) Configure(opts ...ExecutorOption) {
	for _, opt := range opts {
		opt(e)
	}
}

// normalizeStatement strips comments and trailing semicolons.
func normalizeStatement(sql string) string {
	return stripTrailingSemicolons(StripSQLComments(sql))
}

// objectLookup returns a lookup over the tables and views DuckDB currently has.
// The catalog is read lazily, at most once per call of objectLookup.
func (e *Executor) objectLookup(ctx context.Context) objectLookup {
	var set map[string]bool
	return func(schema, name string) bool {
		if set == nil {
			set = e.loadObjectSet(ctx)
		}
		if schema == "" {
			schema = "MAIN"
		}
		return set[strings.ToUpper(schema)+"."+strings.ToUpper(name)]
	}
}

func (e *Executor) loadObjectSet(ctx context.Context) map[string]bool {
	set := map[string]bool{}
	rows, err := e.mgr.Query(ctx, `SELECT schema_name, table_name FROM duckdb_tables() WHERE NOT internal
		UNION ALL SELECT schema_name, view_name FROM duckdb_views() WHERE NOT internal`)
	if err != nil {
		log.Printf("catalog lookup failed: %v", err)
		return set
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var s, n string
		if rows.Scan(&s, &n) == nil {
			set[strings.ToUpper(s)+"."+strings.ToUpper(n)] = true
		}
	}
	return set
}

// physicalExists reports whether the Snowflake object db.schema.name exists in DuckDB.
func (e *Executor) physicalExists(ctx context.Context, db, schema, name string) bool {
	return e.objectLookup(ctx)(db, schema+"_"+name)
}

// prepareSQL resolves object names against the session context and translates
// the statement to DuckDB SQL.
func (e *Executor) prepareSQL(ctx context.Context, sql string) (string, error) {
	sc := SessionFromContext(ctx)
	resolved := resolveObjectNames(sql, sc, e.objectLookup(ctx))
	if hasLeading(resolved, "UPDATE") || hasLeading(resolved, "MERGE") {
		resolved = unqualifySetTargets(resolved)
	}
	return e.translator.TranslateWithContext(resolved, sc)
}

// Query executes a statement that returns rows (SELECT, SHOW, DESCRIBE, ...).
func (e *Executor) Query(ctx context.Context, sql string) (*Result, error) {
	sql = normalizeStatement(sql)

	// Snowflake SHOW commands (JDBC DatabaseMetaData) are not valid DuckDB SQL.
	if IsShowCommand(sql) {
		return e.executeShow(ctx, sql)
	}

	translatedSQL, err := e.prepareSQL(ctx, sql)
	if err != nil {
		return nil, fmt.Errorf("translation error: %w", err)
	}
	return e.runQuery(ctx, translatedSQL)
}

// runQuery executes DuckDB SQL and collects all rows.
func (e *Executor) runQuery(ctx context.Context, duckSQL string) (*Result, error) {
	rows, err := e.mgr.Query(ctx, duckSQL)
	if err != nil {
		return nil, fmt.Errorf("query execution error: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return collectRows(rows)
}

func collectRows(rows *sql.Rows) (*Result, error) {
	columns, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("failed to get columns: %w", err)
	}

	// Capture column types before iterating (using TypeMapper)
	columnTypes := InferColumnMetadata(columns, rows)

	resultRows := [][]interface{}{}
	for rows.Next() {
		values := make([]interface{}, len(columns))
		valuePtrs := make([]interface{}, len(columns))
		for i := range values {
			valuePtrs[i] = &values[i]
		}
		if err := rows.Scan(valuePtrs...); err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}
		resultRows = append(resultRows, values)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating rows: %w", err)
	}

	return &Result{
		Columns:     columns,
		ColumnTypes: columnTypes,
		Rows:        resultRows,
	}, nil
}

// QueryWithBindings executes a query with parameter bindings and returns results.
// Bindings are keyed by position ("1", "2", ...) and replace ? and :N placeholders.
func (e *Executor) QueryWithBindings(ctx context.Context, sql string, bindings map[string]*QueryBindingValue) (*Result, error) {
	if len(bindings) == 0 {
		return e.Query(ctx, sql)
	}
	boundSQL, err := e.applyBindings(sql, bindings)
	if err != nil {
		return nil, fmt.Errorf("binding error: %w", err)
	}
	return e.Query(ctx, boundSQL)
}

// ExecuteWithBindings executes a non-query SQL statement with parameter bindings.
// Bindings are keyed by position ("1", "2", ...) and replace ? and :N placeholders.
func (e *Executor) ExecuteWithBindings(ctx context.Context, sql string, bindings map[string]*QueryBindingValue) (*ExecResult, error) {
	if len(bindings) == 0 {
		return e.Execute(ctx, sql)
	}
	boundSQL, err := e.applyBindings(sql, bindings)
	if err != nil {
		return nil, fmt.Errorf("binding error: %w", err)
	}
	return e.Execute(ctx, boundSQL)
}

// ExecuteBatch executes a statement once per binding row (array binding) and
// sums the affected row counts, like Snowflake's array-bound INSERT.
func (e *Executor) ExecuteBatch(ctx context.Context, sql string, batch []map[string]*QueryBindingValue) (*ExecResult, error) {
	total := &ExecResult{}
	for i, bindings := range batch {
		r, err := e.ExecuteWithBindings(ctx, sql, bindings)
		if err != nil {
			return nil, fmt.Errorf("batch row %d: %w", i+1, err)
		}
		total.RowsAffected += r.RowsAffected
		total.RowsInserted += r.RowsInserted
		total.RowsUpdated += r.RowsUpdated
		total.RowsDeleted += r.RowsDeleted
		total.MergeActions = r.MergeActions
		total.Status = r.Status
	}
	return total, nil
}

// Execute executes a non-query SQL statement (INSERT, UPDATE, DELETE, CREATE, DROP, USE, ...).
//
//nolint:gocyclo // dispatch over statement kinds
func (e *Executor) Execute(ctx context.Context, sql string) (*ExecResult, error) {
	sql = normalizeStatement(sql)
	if sql == "" {
		return nil, fmt.Errorf("empty SQL statement")
	}

	// UPSERT is not Snowflake SQL; map to DuckDB INSERT OR REPLACE for DBeaver/clients.
	if IsUpsert(sql) {
		sql = RewriteUpsertToInsertOrReplace(sql)
	}

	kws := leadingKeywords(sql, 5)
	if len(kws) > 0 && kws[0] == "USE" {
		return e.executeUse(ctx, sql)
	}
	if isAccessControlNoOp(kws) {
		return statusResult(StatusSuccess), nil
	}

	classifier := NewClassifier()
	switch {
	case classifier.IsCreateDatabase(sql):
		return e.executeCreateDatabase(ctx, sql)
	case classifier.IsDropDatabase(sql):
		return e.executeDropDatabase(ctx, sql)
	case classifier.IsCreateSchema(sql):
		return e.executeCreateSchema(ctx, sql)
	case classifier.IsDropSchema(sql):
		return e.executeDropSchema(ctx, sql)
	case classifier.IsCreateTable(sql):
		return e.executeCreateTable(ctx, sql)
	case classifier.IsDropTable(sql):
		return e.executeDropTable(ctx, sql)
	case IsTransaction(sql):
		return e.executeTransaction(ctx, sql)
	case IsCopy(sql):
		return e.executeCopy(ctx, sql)
	case IsMerge(sql):
		return e.executeMerge(ctx, sql)
	}

	result, err := e.executeRaw(ctx, sql)
	if err != nil {
		return nil, err
	}
	result.Status = statusMessageFor(sql)
	if len(kws) >= 2 && kws[0] == "ALTER" && kws[1] == "TABLE" {
		if db, schema, table, ok := e.objectNameAfter(ctx, sql, "TABLE"); ok {
			e.syncTableMetadata(ctx, db, schema, table)
		}
	}
	return result, nil
}

// executeRaw executes a SQL statement without classification or processor delegation.
// Use this from processors (COPY, MERGE) to avoid infinite recursion.
func (e *Executor) executeRaw(ctx context.Context, sql string) (*ExecResult, error) {
	translatedSQL, err := e.prepareSQL(ctx, sql)
	if err != nil {
		return nil, fmt.Errorf("translation error: %w", err)
	}

	result, err := e.mgr.Exec(ctx, translatedSQL)
	if err != nil {
		return nil, fmt.Errorf("execution error: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("failed to get rows affected: %w", err)
	}

	return &ExecResult{RowsAffected: rowsAffected}, nil
}

// executeTransaction handles transaction control statements (BEGIN, COMMIT, ROLLBACK).
func (e *Executor) executeTransaction(ctx context.Context, sql string) (*ExecResult, error) {
	var duckDBSQL string
	switch {
	case IsBegin(sql):
		duckDBSQL = "BEGIN TRANSACTION"
	case IsCommit(sql):
		duckDBSQL = "COMMIT"
	case IsRollback(sql):
		duckDBSQL = "ROLLBACK"
	default:
		return nil, fmt.Errorf("unknown transaction statement: %s", sql)
	}

	if _, err := e.mgr.Exec(ctx, duckDBSQL); err != nil {
		// Snowflake accepts COMMIT/ROLLBACK without an open transaction and
		// BEGIN inside one; DuckDB rejects them.
		msg := strings.ToLower(err.Error())
		if !strings.Contains(msg, "no transaction is active") && !strings.Contains(msg, "already in a transaction") &&
			!strings.Contains(msg, "within a transaction") {
			return nil, fmt.Errorf("transaction error: %w", err)
		}
	}
	return statusResult(StatusSuccess), nil
}

// executeCopy handles COPY INTO statements.
func (e *Executor) executeCopy(ctx context.Context, sql string) (*ExecResult, error) {
	if e.copyProcessor == nil {
		return nil, fmt.Errorf("COPY processor not configured")
	}

	stmt, err := e.copyProcessor.ParseCopyStatement(sql)
	if err != nil {
		return nil, fmt.Errorf("failed to parse COPY statement: %w", err)
	}

	// Unqualified targets resolve against the session, like any other name.
	sc := SessionFromContext(ctx)
	if stmt.TargetDatabase == "" {
		stmt.TargetDatabase = sc.Database
	}
	if stmt.TargetSchema == "" {
		stmt.TargetSchema = sc.Schema
	}

	db, err := e.repo.GetDatabaseByName(ctx, stmt.TargetDatabase)
	if err != nil {
		return nil, fmt.Errorf("database %s not found: %w", stmt.TargetDatabase, err)
	}
	schema, err := e.repo.GetSchemaByName(ctx, db.ID, stmt.TargetSchema)
	if err != nil {
		return nil, fmt.Errorf("schema %s not found in database %s: %w", stmt.TargetSchema, stmt.TargetDatabase, err)
	}

	result, err := e.copyProcessor.ExecuteCopyInto(ctx, stmt, schema.ID)
	if err != nil {
		return nil, fmt.Errorf("COPY INTO failed: %w", err)
	}

	return &ExecResult{RowsAffected: result.RowsLoaded, RowsInserted: result.RowsLoaded}, nil
}

// executeMerge handles MERGE INTO statements. DuckDB (1.4+) runs MERGE
// natively; RETURNING merge_action gives the per-action counts Snowflake
// reports. The decomposing MERGE processor is the fallback.
func (e *Executor) executeMerge(ctx context.Context, sql string) (*ExecResult, error) {
	actions := mergeActions(sql)
	translatedSQL, err := e.prepareSQL(ctx, sql)
	if err != nil {
		return nil, fmt.Errorf("translation error: %w", err)
	}

	if res, err := e.runQuery(ctx, translatedSQL+" RETURNING merge_action"); err == nil {
		out := &ExecResult{MergeActions: actions}
		for _, row := range res.Rows {
			switch strings.ToUpper(fmt.Sprint(row[0])) {
			case "INSERT":
				out.RowsInserted++
			case "UPDATE":
				out.RowsUpdated++
			case "DELETE":
				out.RowsDeleted++
			}
		}
		out.RowsAffected = out.RowsInserted + out.RowsUpdated + out.RowsDeleted
		return out, nil
	}
	// DuckDB versions without RETURNING on MERGE still run it natively.
	nativeRes, nativeErr := e.mgr.Exec(ctx, translatedSQL)
	if nativeErr == nil {
		n, _ := nativeRes.RowsAffected()
		return &ExecResult{RowsAffected: n, RowsUpdated: n, MergeActions: actions}, nil
	}

	if e.mergeProcessor == nil {
		return nil, fmt.Errorf("MERGE failed: %w", nativeErr)
	}
	resolved := unqualifySetTargets(resolveObjectNames(sql, SessionFromContext(ctx), e.objectLookup(ctx)))
	stmt, err := e.mergeProcessor.ParseMergeStatement(resolved)
	if err != nil {
		return nil, fmt.Errorf("failed to parse MERGE statement: %w", err)
	}
	result, err := e.mergeProcessor.ExecuteMerge(ctx, stmt)
	if err != nil {
		return nil, fmt.Errorf("MERGE failed: %w", err)
	}
	return &ExecResult{
		RowsAffected: result.RowsInserted + result.RowsUpdated + result.RowsDeleted,
		RowsInserted: result.RowsInserted,
		RowsUpdated:  result.RowsUpdated,
		RowsDeleted:  result.RowsDeleted,
		MergeActions: actions,
	}, nil
}

// mergeActions returns the actions a MERGE statement's WHEN clauses take, in
// Snowflake's result column order (inserted, updated, deleted).
func mergeActions(sql string) []string {
	seen := map[string]bool{}
	toks := tokenize(sql)
	for i, t := range toks {
		if t.upper() != "THEN" {
			continue
		}
		if n := nextSig(toks, i+1); n < len(toks) {
			seen[toks[n].upper()] = true
		}
	}
	var out []string
	for _, a := range []string{"INSERT", "UPDATE", "DELETE"} {
		if seen[a] {
			out = append(out, a)
		}
	}
	return out
}

// unqualifySetTargets removes qualifiers from SET assignment targets
// (UPDATE t SET t.col = 1): Snowflake accepts them, DuckDB does not.
func unqualifySetTargets(sql string) string {
	toks := tokenize(sql)
	var edits []tokenEdit
	depth := 0
	inSet := false
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		switch {
		case t.is("("):
			depth++
			continue
		case t.is(")"):
			depth--
			continue
		}
		if !t.significant() || depth != 0 {
			continue
		}
		switch t.upper() {
		case "SET":
			inSet = true
			continue
		case "WHEN", "FROM", "WHERE":
			inSet = false
			continue
		}
		if !inSet || (t.kind != tkIdent && t.kind != tkQIdent) {
			continue
		}
		p := prevSig(toks, i)
		if p < 0 || !(toks[p].upper() == "SET" || toks[p].is(",")) {
			continue
		}
		// Walk the dotted name; keep only its last part.
		last := i
		for {
			d := nextSig(toks, last+1)
			if d >= len(toks) || !toks[d].is(".") {
				break
			}
			k := nextSig(toks, d+1)
			if k >= len(toks) || (toks[k].kind != tkIdent && toks[k].kind != tkQIdent) {
				break
			}
			last = k
		}
		if last != i {
			edits = append(edits, tokenEdit{start: i, end: last, text: ""})
		}
		i = last
	}
	if len(edits) == 0 {
		return sql
	}
	return applyTokenEdits(toks, edits)
}

// ExecuteWithHistory wraps Execute with query history tracking.
func (e *Executor) ExecuteWithHistory(ctx context.Context, sessionID, queryID, sql string) (*ExecResult, error) {
	startTime := time.Now()

	entry, err := e.repo.RecordQueryStart(ctx, sessionID, queryID, sql)
	if err != nil {
		log.Printf("Failed to record query start: %v", err)
	}

	result, execErr := e.Execute(ctx, sql)

	executionTimeMs := time.Since(startTime).Milliseconds()
	if entry != nil {
		if execErr != nil {
			_ = e.repo.RecordQueryFailure(ctx, entry.ID, execErr.Error(), executionTimeMs)
		} else {
			_ = e.repo.RecordQuerySuccess(ctx, entry.ID, result.RowsAffected, executionTimeMs)
		}
	}

	return result, execErr
}

// QueryWithHistory wraps Query with query history tracking.
func (e *Executor) QueryWithHistory(ctx context.Context, sessionID, queryID, sql string) (*Result, error) {
	startTime := time.Now()

	entry, err := e.repo.RecordQueryStart(ctx, sessionID, queryID, sql)
	if err != nil {
		log.Printf("Failed to record query start: %v", err)
	}

	result, execErr := e.Query(ctx, sql)

	executionTimeMs := time.Since(startTime).Milliseconds()
	if entry != nil {
		if execErr != nil {
			_ = e.repo.RecordQueryFailure(ctx, entry.ID, execErr.Error(), executionTimeMs)
		} else {
			var rowCount int64
			if result != nil {
				rowCount = int64(len(result.Rows))
			}
			_ = e.repo.RecordQuerySuccess(ctx, entry.ID, rowCount, executionTimeMs)
		}
	}

	return result, execErr
}
