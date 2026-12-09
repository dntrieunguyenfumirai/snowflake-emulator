// Package query provides SQL query execution and type mapping.
package query

import (
	"database/sql"
	"strconv"
	"strings"

	"github.com/nnnkkk7/snowflake-emulator/server/types"
)

// Type constants for Snowflake data types.
const (
	TypeText  = "TEXT"
	ValueNull = "NULL"
)

// Snowflake rowtype type names, as real Snowflake sends them (lower case).
// gosnowflake matches these case-sensitively; JDBC upper-cases them.
const (
	sfFixed        = "fixed"
	sfReal         = "real"
	sfText         = "text"
	sfBoolean      = "boolean"
	sfDate         = "date"
	sfTime         = "time"
	sfTimestampNTZ = "timestamp_ntz"
	sfTimestampLTZ = "timestamp_ltz"
	sfTimestampTZ  = "timestamp_tz"
	sfBinary       = "binary"
	sfVariant      = "variant"
	sfObject       = "object"
	sfArray        = "array"
)

// Snowflake limits reported in rowtype metadata.
const (
	maxTextLength   = 16777216
	maxBinaryLength = 8388608
)

// TypeMapper provides DuckDB to Snowflake type mapping functionality.
type TypeMapper struct {
	typeMapping map[string]string
}

// NewTypeMapper creates a new type mapper with default mappings.
func NewTypeMapper() *TypeMapper {
	return &TypeMapper{
		typeMapping: map[string]string{
			"BIGINT":       sfFixed,
			"INTEGER":      sfFixed,
			"INT":          sfFixed,
			"SMALLINT":     sfFixed,
			"TINYINT":      sfFixed,
			"HUGEINT":      sfFixed,
			"UBIGINT":      sfFixed,
			"UINTEGER":     sfFixed,
			"USMALLINT":    sfFixed,
			"UTINYINT":     sfFixed,
			"UHUGEINT":     sfFixed,
			"DECIMAL":      sfFixed,
			"NUMERIC":      sfFixed,
			"DOUBLE":       sfReal,
			"FLOAT":        sfReal,
			"REAL":         sfReal,
			"VARCHAR":      sfText,
			"TEXT":         sfText,
			"STRING":       sfText,
			"UUID":         sfText,
			"INTERVAL":     sfText,
			"ENUM":         sfText,
			"BIT":          sfText,
			"TIMESTAMP":    sfTimestampNTZ,
			"TIMESTAMP_NS": sfTimestampNTZ,
			"TIMESTAMP_MS": sfTimestampNTZ,
			"TIMESTAMP_S":  sfTimestampNTZ,
			"TIMESTAMPTZ":  sfTimestampLTZ,
			"DATE":         sfDate,
			"TIME":         sfTime,
			"BOOLEAN":      sfBoolean,
			"BOOL":         sfBoolean,
			"BLOB":         sfBinary,
			"BYTEA":        sfBinary,
			"JSON":         sfVariant,
			"VARIANT":      sfVariant,
			"LIST":         sfArray,
			"ARRAY":        sfArray,
			"STRUCT":       sfObject,
			"MAP":          sfObject,
			"UNION":        sfVariant,
		},
	}
}

// MapDuckDBType converts a DuckDB type name (as reported by the driver, e.g.
// "DECIMAL(10,2)", "INTEGER[]", "TIMESTAMP WITH TIME ZONE") to the Snowflake
// rowtype type name.
func (m *TypeMapper) MapDuckDBType(duckType string) string {
	t := strings.ToUpper(strings.TrimSpace(duckType))
	switch {
	case strings.HasSuffix(t, "]"):
		return sfArray
	case strings.HasPrefix(t, "TIMESTAMP WITH TIME ZONE"):
		return sfTimestampLTZ
	case strings.HasPrefix(t, "TIME WITH TIME ZONE"), t == "TIMETZ":
		return sfTime
	}
	if i := strings.IndexAny(t, "( "); i > 0 {
		t = t[:i]
	}
	if sfType, ok := m.typeMapping[t]; ok {
		return sfType
	}
	return sfText
}

// InferRowType generates column metadata from column names and optional sql.Rows.
func (m *TypeMapper) InferRowType(columns []string, rows *sql.Rows) []types.ColumnMetadata {
	rowType := make([]types.ColumnMetadata, len(columns))
	var columnTypes []*sql.ColumnType
	if rows != nil {
		columnTypes, _ = rows.ColumnTypes()
	}

	for i, col := range columns {
		meta := types.ColumnMetadata{Name: col, Type: sfText, Nullable: true}
		if i < len(columnTypes) {
			meta = m.columnMetadata(col, columnTypes[i])
		}
		rowType[i] = meta
	}
	return rowType
}

func (m *TypeMapper) columnMetadata(name string, ct *sql.ColumnType) types.ColumnMetadata {
	dbType := ct.DatabaseTypeName()
	meta := types.ColumnMetadata{Name: name, Type: m.MapDuckDBType(dbType), Nullable: true}
	if nullable, ok := ct.Nullable(); ok {
		meta.Nullable = nullable
	}

	switch meta.Type {
	case sfFixed:
		meta.Precision, meta.Scale = 38, 0
		if p, s, ok := ct.DecimalSize(); ok && p > 0 {
			meta.Precision, meta.Scale = p, s
		} else if p, s, ok := parseDecimalModifier(dbType); ok {
			meta.Precision, meta.Scale = p, s
		}
	case sfText:
		meta.Length, meta.ByteLength = maxTextLength, maxTextLength
	case sfBinary:
		meta.Length, meta.ByteLength = maxBinaryLength, maxBinaryLength
	case sfTime, sfTimestampNTZ, sfTimestampLTZ, sfTimestampTZ:
		meta.Precision, meta.Scale = 0, 9
	}
	return meta
}

// parseDecimalModifier extracts (p, s) from "DECIMAL(p,s)".
func parseDecimalModifier(t string) (int64, int64, bool) {
	open := strings.Index(t, "(")
	end := strings.LastIndex(t, ")")
	if open < 0 || end <= open {
		return 0, 0, false
	}
	parts := strings.Split(t[open+1:end], ",")
	p, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
	if err != nil {
		return 0, 0, false
	}
	var s int64
	if len(parts) > 1 {
		s, _ = strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	}
	return p, s, true
}

// defaultTypeMapper is the package-level type mapper instance.
// Prefer using convenience functions MapDuckDBTypeToSnowflake and InferColumnMetadata.
var defaultTypeMapper = NewTypeMapper()

// Deprecated: DefaultTypeMapper is exposed for backward compatibility.
// Use MapDuckDBTypeToSnowflake or InferColumnMetadata convenience functions instead.
var DefaultTypeMapper = defaultTypeMapper

// MapDuckDBTypeToSnowflake is a convenience function using the default mapper.
func MapDuckDBTypeToSnowflake(duckType string) string {
	return defaultTypeMapper.MapDuckDBType(duckType)
}

// InferColumnMetadata is a convenience function using the default mapper.
func InferColumnMetadata(columns []string, rows *sql.Rows) []types.ColumnMetadata {
	return defaultTypeMapper.InferRowType(columns, rows)
}
