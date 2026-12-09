// Package query provides SQL query execution against DuckDB with Snowflake SQL translation.
package query

import (
	"regexp"
	"strings"
)

// Snowflake uses database.schema.table (3-part). DuckDB stores tables as database.schema_table.
var (
	unquotedThreePartRe = regexp.MustCompile(`(?i)\b([A-Za-z_][\w$]*)\s*\.\s*([A-Za-z_][\w$]*)\s*\.\s*([A-Za-z_][\w$]*)\b`)
	quotedThreePartRe   = regexp.MustCompile(`(?i)"([^"]+)"\s*\.\s*"([^"]+)"\s*\.\s*"([^"]+)"`)
)

// DefaultTableNamer implements TableNamer interface with Snowflake naming conventions.
type DefaultTableNamer struct{}

// NewTableNamer creates a new table namer.
func NewTableNamer() *DefaultTableNamer {
	return &DefaultTableNamer{}
}

// BuildDuckDBTableName constructs a DuckDB table name from Snowflake components.
// Pattern: DATABASE.SCHEMA_TABLE (per CLAUDE.md convention)
//
// Examples:
//   - BuildDuckDBTableName("TEST_DB", "PUBLIC", "USERS") -> "TEST_DB.PUBLIC_USERS"
//   - BuildDuckDBTableName("", "PUBLIC", "USERS") -> "PUBLIC_USERS"
//   - BuildDuckDBTableName("", "", "USERS") -> "USERS"
func (n *DefaultTableNamer) BuildDuckDBTableName(database, schema, table string) string {
	// Normalize to uppercase (Snowflake convention for unquoted identifiers)
	database = strings.ToUpper(strings.TrimSpace(database))
	schema = strings.ToUpper(strings.TrimSpace(schema))
	table = strings.ToUpper(strings.TrimSpace(table))

	// Build name based on available components
	if database != "" && schema != "" {
		// Fully qualified: DATABASE.SCHEMA_TABLE
		return database + "." + schema + "_" + table
	}
	if schema != "" {
		// Schema qualified: SCHEMA_TABLE
		return schema + "_" + table
	}
	// Table only
	return table
}

// ParseTableReference parses a table reference into database, schema, and table components.
// Handles formats: table, schema.table, database.schema.table
func (n *DefaultTableNamer) ParseTableReference(ref string) (database, schema, table string) {
	ref = strings.TrimSpace(ref)
	parts := strings.Split(ref, ".")

	switch len(parts) {
	case 1:
		return "", "", strings.ToUpper(parts[0])
	case 2:
		return "", strings.ToUpper(parts[0]), strings.ToUpper(parts[1])
	case 3:
		return strings.ToUpper(parts[0]), strings.ToUpper(parts[1]), strings.ToUpper(parts[2])
	default:
		// For invalid formats, return as table name
		return "", "", strings.ToUpper(ref)
	}
}

// defaultTableNamer is the package-level instance for convenience functions.
var defaultTableNamer = NewTableNamer()

// BuildTableName is a convenience function that uses the default table namer.
func BuildTableName(database, schema, table string) string {
	return defaultTableNamer.BuildDuckDBTableName(database, schema, table)
}

// ParseTableRef is a convenience function that uses the default table namer.
func ParseTableRef(ref string) (database, schema, table string) {
	return defaultTableNamer.ParseTableReference(ref)
}

// RewriteSnowflakeQualifiedNames rewrites Snowflake 3-part names (db.schema.table)
// to DuckDB names (db.schema_table). String literals are left unchanged.
func RewriteSnowflakeQualifiedNames(sql string) string {
	if sql == "" || !strings.Contains(sql, ".") {
		return sql
	}

	var b strings.Builder
	b.Grow(len(sql))
	i := 0
	for i < len(sql) {
		ch := sql[i]
		switch ch {
		case '\'':
			// Copy single-quoted string (Snowflake/DuckDB string literal).
			start := i
			i++
			for i < len(sql) {
				if sql[i] == '\'' {
					i++
					if i < len(sql) && sql[i] == '\'' {
						i++ // escaped ''
						continue
					}
					break
				}
				i++
			}
			b.WriteString(sql[start:i])
		default:
			// Rewrite the next chunk up to the next quote (or end).
			start := i
			for i < len(sql) && sql[i] != '\'' {
				i++
			}
			b.WriteString(rewriteThreePartIdents(sql[start:i]))
		}
	}
	return b.String()
}

var upsertIntoRe = regexp.MustCompile(`(?i)^\s*UPSERT\s+INTO\b`)

// RewriteUpsertToInsertOrReplace maps UPSERT INTO → INSERT OR REPLACE INTO (DuckDB).
// Requires a PRIMARY KEY / UNIQUE constraint for conflict replacement.
func RewriteUpsertToInsertOrReplace(sql string) string {
	return upsertIntoRe.ReplaceAllString(strings.TrimSpace(sql), "INSERT OR REPLACE INTO")
}

func rewriteThreePartIdents(chunk string) string {
	chunk = quotedThreePartRe.ReplaceAllStringFunc(chunk, func(m string) string {
		parts := quotedThreePartRe.FindStringSubmatch(m)
		if len(parts) != 4 {
			return m
		}
		return BuildTableName(parts[1], parts[2], parts[3])
	})
	chunk = unquotedThreePartRe.ReplaceAllStringFunc(chunk, func(m string) string {
		parts := unquotedThreePartRe.FindStringSubmatch(m)
		if len(parts) != 4 {
			return m
		}
		return BuildTableName(parts[1], parts[2], parts[3])
	})
	return chunk
}
