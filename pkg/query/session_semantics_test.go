package query

import (
	"context"
	"strings"
	"testing"
)

// sessionCtx returns a context whose statements run as a Snowflake session.
func sessionCtx(sc *SessionContext) context.Context {
	return WithSessionContext(context.Background(), sc)
}

func mustExec(t *testing.T, e *Executor, ctx context.Context, sql string) *ExecResult {
	t.Helper()
	r, err := e.Execute(ctx, sql)
	if err != nil {
		t.Fatalf("Execute(%q) error = %v", sql, err)
	}
	return r
}

func queryStrings(t *testing.T, e *Executor, ctx context.Context, sql string) [][]string {
	t.Helper()
	res, err := e.Query(ctx, sql)
	if err != nil {
		t.Fatalf("Query(%q) error = %v", sql, err)
	}
	var out [][]string
	for _, row := range EncodeRowSet(res.ColumnTypes, res.Rows) {
		var r []string
		for _, v := range row {
			if v == nil {
				r = append(r, "NULL")
			} else {
				r = append(r, *v)
			}
		}
		out = append(out, r)
	}
	return out
}

func TestSession_NameResolutionAndUse(t *testing.T) {
	e, _ := setupTestExecutor(t)
	sc := NewSessionContext("", "", "", "", "")
	ctx := sessionCtx(sc)

	// CREATE DATABASE / SCHEMA switch the session, like Snowflake.
	mustExec(t, e, ctx, "CREATE DATABASE analytics")
	if sc.Database != "ANALYTICS" || sc.Schema != "PUBLIC" {
		t.Fatalf("after CREATE DATABASE: %s.%s", sc.Database, sc.Schema)
	}
	mustExec(t, e, ctx, "CREATE SCHEMA raw")
	if sc.Schema != "RAW" {
		t.Fatalf("after CREATE SCHEMA: %s.%s", sc.Database, sc.Schema)
	}

	// Unqualified names resolve against the current schema.
	r := mustExec(t, e, ctx, "CREATE TABLE events (id NUMBER(10,0), name VARCHAR)")
	if r.Status != "Table EVENTS successfully created." {
		t.Errorf("status = %q", r.Status)
	}
	mustExec(t, e, ctx, "INSERT INTO events VALUES (1, 'a'), (2, 'b')")
	if got := queryStrings(t, e, ctx, "SELECT COUNT(*) FROM analytics.raw.events"); got[0][0] != "2" {
		t.Errorf("3-part count = %v", got)
	}
	if got := queryStrings(t, e, ctx, "SELECT name FROM raw.events WHERE id = 2"); got[0][0] != "b" {
		t.Errorf("2-part select = %v", got)
	}

	// Same table name in another schema is a different table.
	mustExec(t, e, ctx, "USE SCHEMA analytics.public")
	mustExec(t, e, ctx, "CREATE TABLE events (x INT)")
	if got := queryStrings(t, e, ctx, "SELECT COUNT(*) FROM events"); got[0][0] != "0" {
		t.Errorf("public.events count = %v", got)
	}

	// Column references qualified with the table name keep working.
	if got := queryStrings(t, e, ctx, "SELECT raw.events.name FROM raw.events ORDER BY raw.events.id"); len(got) != 2 {
		t.Errorf("qualified columns = %v", got)
	}

	// CURRENT_* reflect the session.
	if got := queryStrings(t, e, ctx, "SELECT CURRENT_DATABASE(), CURRENT_SCHEMA(), CURRENT_ROLE()"); strings.Join(got[0], ",") != "ANALYTICS,PUBLIC,ACCOUNTADMIN" {
		t.Errorf("context functions = %v", got)
	}

	// USE of a missing object fails and leaves the session unchanged.
	if _, err := e.Execute(ctx, "USE DATABASE missing_db"); err == nil {
		t.Error("USE DATABASE missing_db should fail")
	}
	if sc.Database != "ANALYTICS" {
		t.Errorf("database changed to %s", sc.Database)
	}

	// CREATE TABLE on an existing table is an error unless IF NOT EXISTS / OR REPLACE.
	if _, err := e.Execute(ctx, "CREATE TABLE events (x INT)"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("duplicate CREATE TABLE error = %v", err)
	}
	if r := mustExec(t, e, ctx, "CREATE TABLE IF NOT EXISTS events (x INT)"); !strings.Contains(r.Status, "already exists") {
		t.Errorf("IF NOT EXISTS status = %q", r.Status)
	}
	mustExec(t, e, ctx, "CREATE OR REPLACE TABLE events (y VARCHAR, z INT)")

	// Tables in a database that does not exist are rejected.
	if _, err := e.Execute(ctx, "CREATE TABLE nodb.public.t (x INT)"); err == nil {
		t.Error("CREATE TABLE in a missing database should fail")
	}

	// DROP TABLE removes the table and errors when it is missing.
	mustExec(t, e, ctx, "DROP TABLE raw.events")
	if _, err := e.Execute(ctx, "DROP TABLE raw.events"); err == nil {
		t.Error("second DROP TABLE should fail")
	}
	mustExec(t, e, ctx, "DROP TABLE IF EXISTS raw.events")
}

func TestSession_WriteAllAccessControl(t *testing.T) {
	e, _ := setupTestExecutor(t)
	sc := NewSessionContext("", "", "", "", "alice")
	ctx := sessionCtx(sc)

	for _, sql := range []string{
		"GRANT ALL ON DATABASE test_db TO ROLE analyst",
		"REVOKE SELECT ON ALL TABLES IN SCHEMA public FROM ROLE analyst",
		"CREATE ROLE analyst",
		"CREATE OR REPLACE WAREHOUSE wh WITH WAREHOUSE_SIZE = 'XSMALL'",
		"ALTER SESSION SET TIMEZONE = 'UTC'",
		"DROP USER bob",
		"USE SECONDARY ROLES ALL",
	} {
		if r := mustExec(t, e, ctx, sql); r.Status != StatusSuccess {
			t.Errorf("%s: status %q", sql, r.Status)
		}
	}

	mustExec(t, e, ctx, "USE ROLE sysadmin")
	mustExec(t, e, ctx, "USE WAREHOUSE compute_wh")
	if sc.Role != "SYSADMIN" || sc.Warehouse != "COMPUTE_WH" {
		t.Errorf("role/warehouse = %s/%s", sc.Role, sc.Warehouse)
	}
	if got := queryStrings(t, e, ctx, "SELECT IS_ROLE_IN_SESSION('ACCOUNTADMIN')"); got[0][0] != "1" {
		t.Errorf("IS_ROLE_IN_SESSION = %v", got)
	}

	res, err := e.Query(ctx, "SHOW GRANTS")
	if err != nil {
		t.Fatalf("SHOW GRANTS error = %v", err)
	}
	if len(res.Rows) == 0 || res.Rows[0][1] != "ALL" || res.Rows[0][2] != "ACCOUNT" || res.Rows[0][5] != "SYSADMIN" {
		t.Errorf("SHOW GRANTS rows = %v", res.Rows)
	}
	res, err = e.Query(ctx, "SHOW ROLES")
	if err != nil || len(res.Rows) < 5 {
		t.Fatalf("SHOW ROLES = %v, %v", res, err)
	}
}

func TestSession_Bindings(t *testing.T) {
	e, _ := setupTestExecutor(t)
	ctx := sessionCtx(NewSessionContext("", "", "", "", ""))
	mustExec(t, e, ctx, "CREATE TABLE b (id INT, s VARCHAR, d DATE, ts TIMESTAMP_NTZ, ok BOOLEAN)")

	bindings := map[string]*BindingValue{
		"1": {Type: "FIXED", Value: "1"},
		"2": {Type: "TEXT", Value: `it's a \ path ? :2`},
		"3": {Type: "DATE", Value: "1704153600000"},                // 2024-01-02 in epoch millis
		"4": {Type: "TIMESTAMP_NTZ", Value: "1704153600123000000"}, // epoch nanos
		"5": {Type: "BOOLEAN", Null: true},
	}
	r, err := e.ExecuteWithBindings(ctx, "INSERT INTO b VALUES (?, ?, ?, ?, ?)", bindings)
	if err != nil {
		t.Fatalf("insert with bindings: %v", err)
	}
	if r.RowsAffected != 1 {
		t.Errorf("rows affected = %d", r.RowsAffected)
	}

	got := queryStrings(t, e, ctx, "SELECT s, d::VARCHAR, ts::VARCHAR, ok FROM b")
	want := []string{`it's a \ path ? :2`, "2024-01-02", "2024-01-02 00:00:00.123", "NULL"}
	if strings.Join(got[0], "|") != strings.Join(want, "|") {
		t.Errorf("row = %q, want %q", got[0], want)
	}

	// :N placeholders, and a '?' inside a literal is not a placeholder.
	res, err := e.QueryWithBindings(ctx, "SELECT '?' AS q, :1 AS n FROM b WHERE id = :1", map[string]*BindingValue{"1": {Type: "FIXED", Value: "1"}})
	if err != nil || len(res.Rows) != 1 {
		t.Fatalf(":N query = %v, %v", res, err)
	}
	if _, err := e.ExecuteWithBindings(ctx, "INSERT INTO b (id) VALUES (?)", map[string]*BindingValue{"1": {Type: "FIXED", Value: "1; DROP TABLE b"}}); err == nil {
		t.Error("non-numeric FIXED binding should be rejected")
	}
}

func TestSession_DMLCounts(t *testing.T) {
	e, _ := setupTestExecutor(t)
	ctx := sessionCtx(NewSessionContext("", "", "", "", ""))
	mustExec(t, e, ctx, "CREATE TABLE tgt (id INT, v VARCHAR)")
	mustExec(t, e, ctx, "CREATE TABLE src (id INT, v VARCHAR)")
	mustExec(t, e, ctx, "INSERT INTO tgt VALUES (1, 'a'), (2, 'b')")
	mustExec(t, e, ctx, "INSERT INTO src VALUES (2, 'B'), (3, 'C')")

	if r := mustExec(t, e, ctx, "UPDATE tgt t SET t.v = 'x' WHERE t.id = 1"); r.RowsAffected != 1 {
		t.Errorf("UPDATE rows = %d", r.RowsAffected)
	}

	r := mustExec(t, e, ctx, `MERGE INTO tgt t USING src s ON t.id = s.id
		WHEN MATCHED THEN UPDATE SET t.v = s.v
		WHEN NOT MATCHED THEN INSERT (id, v) VALUES (s.id, s.v)`)
	if r.RowsInserted != 1 || r.RowsUpdated != 1 || r.RowsDeleted != 0 {
		t.Errorf("MERGE counts = ins %d upd %d del %d", r.RowsInserted, r.RowsUpdated, r.RowsDeleted)
	}
	if strings.Join(r.MergeActions, ",") != "INSERT,UPDATE" {
		t.Errorf("MERGE actions = %v", r.MergeActions)
	}
	if got := queryStrings(t, e, ctx, "SELECT v FROM tgt ORDER BY id"); len(got) != 3 || got[1][0] != "B" {
		t.Errorf("after MERGE = %v", got)
	}

	if r := mustExec(t, e, ctx, "DELETE FROM tgt WHERE id > 1"); r.RowsAffected != 2 {
		t.Errorf("DELETE rows = %d", r.RowsAffected)
	}
}

func TestRewriteCreateTable(t *testing.T) {
	tests := map[string]string{
		"CREATE TRANSIENT TABLE t (id INT)":                         "CREATE  TABLE t (id INT)",
		"CREATE OR REPLACE TEMPORARY TABLE t (id INT)":              "CREATE OR REPLACE  TABLE t (id INT)",
		"CREATE TABLE t (id INT COMMENT 'pk', comment VARCHAR)":     "CREATE TABLE t (id INT , comment VARCHAR)",
		"CREATE TABLE t (id INT) COMMENT = 'x' CLUSTER BY (id)":     "CREATE TABLE t (id INT)  ",
		"CREATE TABLE t (id INT AUTOINCREMENT START 1 INCREMENT 1)": "CREATE TABLE t (id INT )",
		"CREATE TABLE t CLONE s":                                    "CREATE TABLE t  AS SELECT * FROM s",
		"CREATE TABLE t LIKE s":                                     "CREATE TABLE t  AS SELECT * FROM s LIMIT 0",
	}
	for in, want := range tests {
		if got := rewriteCreateTable(in); got != want {
			t.Errorf("rewriteCreateTable(%q) = %q, want %q", in, got, want)
		}
	}
}
