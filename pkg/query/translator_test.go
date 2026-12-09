package query

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// The translator works on tokens: it keeps the statement's text (spacing,
// literals, comments) and only rewrites what DuckDB reads differently.
// Unquoted identifiers are upper-cased, as Snowflake resolves them.

type translateCase struct {
	name, input, expected string
}

func runTranslateCases(t *testing.T, cases []translateCase) {
	t.Helper()
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NewTranslator().Translate(tt.input)
			if err != nil {
				t.Fatalf("Translate(%q) error = %v", tt.input, err)
			}
			if diff := cmp.Diff(tt.expected, got); diff != "" {
				t.Errorf("Translate(%q) mismatch (-want +got):\n%s", tt.input, diff)
			}
		})
	}
}

func TestTranslator_IFF(t *testing.T) {
	runTranslateCases(t, []translateCase{
		{"Simple", "SELECT IFF(age > 18, 'adult', 'minor') FROM users",
			"SELECT IF(AGE > 18, 'adult', 'minor') FROM USERS"},
		{"Nested", "SELECT IFF(x > 10, IFF(y > 5, 'A', 'B'), 'C') FROM test",
			"SELECT IF(X > 10, IF(Y > 5, 'A', 'B'), 'C') FROM TEST"},
		{"InWhere", "SELECT * FROM users WHERE IFF(active, 1, 0) = 1",
			"SELECT * FROM USERS WHERE IF(ACTIVE, 1, 0) = 1"},
		{"CaseInsensitiveName", "SELECT iff(col, 1, 0), Iff(col3, 3, 0) FROM test",
			"SELECT IF(COL, 1, 0), IF(COL3, 3, 0) FROM TEST"},
	})
}

func TestTranslator_NullFunctions(t *testing.T) {
	runTranslateCases(t, []translateCase{
		{"NVL", "SELECT NVL(email, 'none') FROM users", "SELECT COALESCE(EMAIL, 'none') FROM USERS"},
		{"IFNULL", "SELECT IFNULL(a, 0) FROM t", "SELECT COALESCE(A, 0) FROM T"},
		{"NVL2", "SELECT NVL2(end_date, 'done', 'open') FROM projects",
			"SELECT IF((END_DATE) IS NOT NULL, 'done', 'open') FROM PROJECTS"},
		{"Mixed", "SELECT IFF(NVL(a, 0) > 5, 'high', 'low') FROM test",
			"SELECT IF(COALESCE(A, 0) > 5, 'high', 'low') FROM TEST"},
	})
}

func TestTranslator_DateTimeFunctions(t *testing.T) {
	runTranslateCases(t, []translateCase{
		{"CurrentTimestampParens", "SELECT CURRENT_TIMESTAMP()", "SELECT CURRENT_TIMESTAMP"},
		{"CurrentDateParens", "SELECT CURRENT_DATE()", "SELECT CURRENT_DATE"},
		{"CurrentTimestampBare", "SELECT CURRENT_TIMESTAMP", "SELECT CURRENT_TIMESTAMP"},
		{"FromDual", "SELECT CURRENT_TIMESTAMP(), CURRENT_DATE() FROM dual",
			"SELECT CURRENT_TIMESTAMP, CURRENT_DATE"},
		{"DateaddDays", "SELECT DATEADD(day, 7, order_date) FROM orders",
			"SELECT (CAST(ORDER_DATE AS TIMESTAMP) + to_days(7)) FROM ORDERS"},
		{"DateaddMonths", "SELECT DATEADD(month, 1, start_date) FROM subscriptions",
			"SELECT (CAST(START_DATE AS TIMESTAMP) + to_months(1)) FROM SUBSCRIPTIONS"},
		{"DateaddHours", "SELECT DATEADD(hour, 24, created_at) FROM events",
			"SELECT (CAST(CREATED_AT AS TIMESTAMP) + to_hours(24)) FROM EVENTS"},
		{"DateaddKnownDate", "SELECT DATEADD(day, -30, CURRENT_DATE())",
			"SELECT CAST(CURRENT_DATE + to_days(-30) AS DATE)"},
		{"Datediff", "SELECT DATEDIFF(day, start_date, end_date) FROM events",
			"SELECT DATE_DIFF('day', CAST(START_DATE AS TIMESTAMP), CAST(END_DATE AS TIMESTAMP)) FROM EVENTS"},
	})
}

func TestTranslator_SemiStructured(t *testing.T) {
	runTranslateCases(t, []translateCase{
		{"ToVariant", "SELECT TO_VARIANT(data) FROM test", "SELECT CAST(DATA AS JSON) FROM TEST"},
		{"ParseJSON", "SELECT PARSE_JSON('{}')", "SELECT CAST('{}' AS JSON)"},
		{"ObjectConstruct", "SELECT OBJECT_CONSTRUCT('name', name, 'age', age) FROM users",
			"SELECT json_object('name', NAME, 'age', AGE) FROM USERS"},
		{"Flatten", "SELECT FLATTEN(array_col) FROM test", "SELECT UNNEST(ARRAY_COL) FROM TEST"},
		{"Listagg", "SELECT LISTAGG(name, ', ') FROM test GROUP BY category",
			"SELECT STRING_AGG(NAME, ', ') FROM TEST GROUP BY CATEGORY"},
	})
}

func TestTranslator_PreservesText(t *testing.T) {
	runTranslateCases(t, []translateCase{
		{"StringsWithFunctionNames", "SELECT 'IFF', 'NVL', 'CURRENT_TIMESTAMP' FROM test",
			"SELECT 'IFF', 'NVL', 'CURRENT_TIMESTAMP' FROM TEST"},
		{"Comments", "SELECT /* IFF comment */ id FROM test", "SELECT /* IFF comment */ ID FROM TEST"},
		{"QuotedIdentifierKeepsCase", `SELECT "mixedCase" FROM "Tbl"`, `SELECT "mixedCase" FROM "Tbl"`},
		{"StringSpacing", "SELECT 'a  --  b'", "SELECT 'a  --  b'"},
		{"Subquery", "SELECT * FROM (SELECT IFF(a, 1, 0) AS flag FROM test) WHERE flag = 1",
			"SELECT * FROM (SELECT IF(A, 1, 0) AS FLAG FROM TEST) WHERE FLAG = 1"},
		{"OrderBy", "SELECT * FROM users ORDER BY IFF(premium, 1, 2), NVL(name, 'ZZZ')",
			"SELECT * FROM USERS ORDER BY IF(PREMIUM, 1, 2), COALESCE(NAME, 'ZZZ')"},
		{"BackslashEscape", `SELECT 'it\'s'`, `SELECT 'it''s'`},
		{"DollarQuoted", "SELECT $$a'b$$", "SELECT 'a''b'"},
	})
}

func TestTranslator_Types(t *testing.T) {
	runTranslateCases(t, []translateCase{
		{"CastNumber", "SELECT 1::NUMBER(10,2)", "SELECT 1::DECIMAL(10, 2)"},
		{"CastVarchar", "SELECT CAST(x AS VARCHAR(10)) FROM t", "SELECT CAST(X AS VARCHAR(10)) FROM T"},
	})
}

func TestTranslator_ErrorCases(t *testing.T) {
	if _, err := NewTranslator().Translate(""); err == nil {
		t.Error("Translate(\"\") should fail")
	}
	got, err := NewTranslator().Translate("   \t\n   ")
	if err != nil || got != "" {
		t.Errorf("Translate(whitespace) = %q, %v; want empty", got, err)
	}
	// Invalid SQL is passed on for DuckDB to report.
	for _, in := range []string{"SELECT FROM", "THIS IS NOT SQL AT ALL", "SELECT IFF(age > 18, 'adult' FROM users"} {
		got, err := NewTranslator().Translate(in)
		if err != nil || !strings.EqualFold(got, in) {
			t.Errorf("Translate(%q) = %q, %v; want the statement unchanged", in, got, err)
		}
	}
}

func TestTranslator_ContextFunctions(t *testing.T) {
	sc := NewSessionContext("my_db", "raw", "sysadmin", "wh", "alice")
	tests := map[string]string{
		"SELECT CURRENT_DATABASE()":        "SELECT 'MY_DB'",
		"SELECT CURRENT_SCHEMA()":          "SELECT 'RAW'",
		"SELECT CURRENT_ROLE()":            "SELECT 'SYSADMIN'",
		"SELECT CURRENT_WAREHOUSE()":       "SELECT 'WH'",
		"SELECT CURRENT_USER()":            "SELECT 'ALICE'",
		"SELECT IS_ROLE_IN_SESSION('X')":   "SELECT TRUE",
		"SELECT CURRENT_AVAILABLE_ROLES()": `SELECT '["ACCOUNTADMIN","ORGADMIN","SECURITYADMIN","SYSADMIN","USERADMIN","PUBLIC"]'`,
	}
	for in, want := range tests {
		got, err := NewTranslator().TranslateWithContext(in, sc)
		if err != nil || got != want {
			t.Errorf("TranslateWithContext(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

// TestTranslator_ExecutesOnDuckDB checks translated Snowflake SQL produces
// Snowflake's results when DuckDB runs it.
func TestTranslator_ExecutesOnDuckDB(t *testing.T) {
	executor, _ := setupTestExecutor(t)
	ctx := context.Background()

	tests := []struct {
		sql  string
		want string
	}{
		{"SELECT IFF(1 > 0, 'yes', 'no')", "yes"},
		{"SELECT NVL(NULL, 'x')", "x"},
		{"SELECT NVL2(NULL, 'a', 'b')", "b"},
		{"SELECT DATEDIFF(day, '2024-01-01', '2024-03-01')", "60"},
		{"SELECT DATEDIFF(month, '2024-01-31', '2024-02-01')", "1"},
		{"SELECT DATEADD(month, 1, '2024-01-31'::DATE)::VARCHAR", "2024-02-29"},
		{"SELECT LISTAGG(x, '-') FROM (SELECT 'a' AS x UNION ALL SELECT 'b') ORDER BY 1", ""},
		{"SELECT 'a\\tb'", "a\tb"},
		{"SELECT 10::NUMBER(10,2) / 4", "2.5"},
	}
	for _, tt := range tests {
		t.Run(tt.sql, func(t *testing.T) {
			res, err := executor.Query(ctx, tt.sql)
			if err != nil {
				t.Fatalf("Query error = %v", err)
			}
			if tt.want == "" {
				return // only checks that DuckDB accepts the translation
			}
			got := *EncodeValue(res.ColumnTypes[0], res.Rows[0][0])
			if strings.TrimRight(strings.TrimRight(got, "0"), ".") != tt.want && got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// ExampleTranslator_Translate shows a typical translation.
func ExampleTranslator_Translate() {
	out, _ := NewTranslator().Translate("SELECT IFF(qty > 0, 'in stock', 'out') AS status FROM products")
	fmt.Println(out)
	// Output: SELECT IF(QTY > 0, 'in stock', 'out') AS STATUS FROM PRODUCTS
}
