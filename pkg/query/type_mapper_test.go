package query

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestTypeMapper_MapDuckDBType(t *testing.T) {
	mapper := NewTypeMapper()

	testCases := []struct {
		duckType     string
		expectedType string
	}{
		{"BIGINT", "fixed"},
		{"INTEGER", "fixed"},
		{"INT", "fixed"},
		{"SMALLINT", "fixed"},
		{"DOUBLE", "real"},
		{"FLOAT", "real"},
		{"VARCHAR", "text"},
		{"TEXT", "text"},
		{"STRING", "text"},
		{"TIMESTAMP", "timestamp_ntz"},
		// DuckDB TIMESTAMPTZ is an instant shown in the session time zone: TIMESTAMP_LTZ.
		{"TIMESTAMPTZ", "timestamp_ltz"},
		{"TIMESTAMP WITH TIME ZONE", "timestamp_ltz"},
		{"DATE", "date"},
		{"TIME", "time"},
		{"BOOLEAN", "boolean"},
		{"BOOL", "boolean"},
		{"DECIMAL", "fixed"},
		{"DECIMAL(10,2)", "fixed"},
		{"BLOB", "binary"},
		{"JSON", "variant"},
		{"LIST", "array"},
		{"INTEGER[]", "array"},
		{"STRUCT", "object"},
		{"MAP", "object"},
		{"UNKNOWN_TYPE", "text"}, // fallback
	}

	for _, tc := range testCases {
		t.Run(tc.duckType, func(t *testing.T) {
			result := mapper.MapDuckDBType(tc.duckType)
			if diff := cmp.Diff(tc.expectedType, result); diff != "" {
				t.Errorf("MapDuckDBType(%s) mismatch (-want +got):\n%s", tc.duckType, diff)
			}
		})
	}
}

func TestInferColumnMetadata_WithoutRows(t *testing.T) {
	columns := []string{"id", "name", "created_at"}
	result := InferColumnMetadata(columns, nil)

	if len(result) != 3 {
		t.Fatalf("expected 3 columns, got %d", len(result))
	}

	// Without rows, all types default to TEXT
	for i, col := range result {
		if col.Name != columns[i] {
			t.Errorf("column %d: expected name %s, got %s", i, columns[i], col.Name)
		}
		if col.Type != "text" {
			t.Errorf("column %d: expected type text (default), got %s", i, col.Type)
		}
		if !col.Nullable {
			t.Errorf("column %d: expected nullable true, got false", i)
		}
	}
}
