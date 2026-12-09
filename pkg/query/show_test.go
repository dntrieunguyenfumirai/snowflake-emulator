package query

import "testing"

func TestStripSQLComments(t *testing.T) {
	in := "show /* JDBC:DatabaseMetaData.getTables() */ objects in account"
	got := stripSQLComments(in)
	want := "show objects in account"
	if got != want {
		t.Fatalf("stripSQLComments() = %q, want %q", got, want)
	}
}

func TestIsShowCommand(t *testing.T) {
	if !IsShowCommand("show /* JDBC */ objects in account") {
		t.Fatal("expected SHOW command")
	}
	if IsShowCommand("SELECT 1") {
		t.Fatal("SELECT should not be SHOW")
	}
}

func TestParseShowScope(t *testing.T) {
	db, schema, table := parseShowScope(`show objects in account`)
	if db != "" || schema != "" || table != "" {
		t.Fatalf("account scope = (%q,%q,%q)", db, schema, table)
	}

	db, schema, table = parseShowScope(`show objects in database "TEST_DB"`)
	if db != "TEST_DB" || schema != "" {
		t.Fatalf("database scope = (%q,%q,%q)", db, schema, table)
	}

	db, schema, table = parseShowScope(`show objects in schema "TEST_DB"."PUBLIC"`)
	if db != "TEST_DB" || schema != "PUBLIC" {
		t.Fatalf("schema scope = (%q,%q,%q)", db, schema, table)
	}

	db, schema, table = parseShowScope(`SHOW COLUMNS IN TABLE STG.BRZ_JP_TQG.TRN_POS_ORDER`)
	if db != "STG" || schema != "BRZ_JP_TQG" || table != "TRN_POS_ORDER" {
		t.Fatalf("columns in table = (%q,%q,%q)", db, schema, table)
	}

	db, schema, table = parseShowScope(`SHOW COLUMNS IN STG.BRZ_JP_TQG.TRN_POS_ORDER`)
	if db != "STG" || schema != "BRZ_JP_TQG" || table != "TRN_POS_ORDER" {
		t.Fatalf("columns bare = (%q,%q,%q)", db, schema, table)
	}
}

func TestLikeMatch(t *testing.T) {
	if !likeMatch("USERS", "%") {
		t.Fatal("% should match")
	}
	if !likeMatch("USERS", "USER_") {
		t.Fatal("USER_ should match USERS")
	}
	if likeMatch("ORDERS", "USER%") {
		t.Fatal("USER% should not match ORDERS")
	}
}

func TestParseStoredColumnDefs_RepoFormat(t *testing.T) {
	raw := "SHOP_CD:VARCHAR:false:false:;REGISTER_NUM:INTEGER:false:false:;TAX_RATE:DECIMAL:true:false:"
	cols := parseStoredColumnDefs(raw)
	if len(cols) != 3 {
		t.Fatalf("got %d cols, want 3: %+v", len(cols), cols)
	}
	if cols[0].Name != "SHOP_CD" || cols[0].Type != "VARCHAR" || cols[0].Nullable {
		t.Fatalf("col0 = %+v", cols[0])
	}
	if cols[1].Name != "REGISTER_NUM" || cols[1].Type != "INTEGER" {
		t.Fatalf("col1 = %+v", cols[1])
	}
	if cols[2].Name != "TAX_RATE" || !cols[2].Nullable {
		t.Fatalf("col2 = %+v", cols[2])
	}
}
