// Package query provides SQL query execution and classification.
package query

import (
	"github.com/nnnkkk7/snowflake-emulator/pkg/config"
)

// StatementType represents the category of a SQL statement.
type StatementType int

// Statement types.
const (
	StatementTypeQuery       StatementType = iota // SELECT, WITH, SHOW, DESCRIBE, ...
	StatementTypeDML                              // INSERT, UPDATE, DELETE
	StatementTypeDDLCreate                        // CREATE TABLE, CREATE DATABASE, etc.
	StatementTypeDDLDrop                          // DROP TABLE, DROP DATABASE, etc.
	StatementTypeDDLAlter                         // ALTER TABLE, etc.
	StatementTypeCopy                             // COPY INTO
	StatementTypeMerge                            // MERGE INTO
	StatementTypeTransaction                      // BEGIN, COMMIT, ROLLBACK
	StatementTypeOther                            // USE, ALTER SESSION, GRANT, ...
)

// Classifier provides SQL statement classification functionality.
type Classifier struct{}

// NewClassifier creates a new SQL classifier.
func NewClassifier() *Classifier {
	return &Classifier{}
}

// ClassifyResult contains the classification result of a SQL statement.
type ClassifyResult struct {
	Type            StatementType
	StatementTypeID config.StatementTypeID
	IsQuery         bool
	IsDDL           bool
	IsDML           bool
}

// queryKeywords start statements that return a result set.
var queryKeywords = map[string]bool{
	"SELECT": true, "WITH": true, "SHOW": true, "DESCRIBE": true, "DESC": true,
	"EXPLAIN": true, "VALUES": true, "FROM": true,
}

// createModifiers may appear between CREATE and the object kind.
var createModifiers = map[string]bool{
	"OR": true, "REPLACE": true, "LOCAL": true, "GLOBAL": true, "TEMP": true, "TEMPORARY": true,
	"VOLATILE": true, "TRANSIENT": true, "SECURE": true, "RECURSIVE": true, "MATERIALIZED": true,
}

// Classify analyzes a SQL statement and returns its classification.
// Leading comments, whitespace and opening parentheses are ignored.
func (c *Classifier) Classify(sql string) ClassifyResult {
	kws := leadingKeywords(sql, 2)
	first := ""
	if len(kws) > 0 {
		first = kws[0]
	}

	switch {
	case queryKeywords[first]:
		return ClassifyResult{Type: StatementTypeQuery, StatementTypeID: config.StatementTypeSelect, IsQuery: true}
	case first == "CREATE":
		return ClassifyResult{Type: StatementTypeDDLCreate, StatementTypeID: config.StatementTypeDDL, IsDDL: true}
	case first == "DROP", first == "UNDROP":
		return ClassifyResult{Type: StatementTypeDDLDrop, StatementTypeID: config.StatementTypeDrop, IsDDL: true}
	case first == "ALTER" && len(kws) > 1 && kws[1] == "SESSION":
		return ClassifyResult{Type: StatementTypeOther, StatementTypeID: config.StatementTypeSCL}
	case first == "ALTER", first == "GRANT", first == "REVOKE", first == "COMMENT", first == "TRUNCATE":
		return ClassifyResult{Type: StatementTypeDDLAlter, StatementTypeID: config.StatementTypeDDL, IsDDL: true}
	case first == "USE":
		return ClassifyResult{Type: StatementTypeOther, StatementTypeID: config.StatementTypeSCL}
	case first == "COPY":
		return ClassifyResult{Type: StatementTypeCopy, StatementTypeID: config.StatementTypeInsert, IsDML: true}
	case first == "MERGE":
		return ClassifyResult{Type: StatementTypeMerge, StatementTypeID: config.StatementTypeMerge, IsDML: true}
	case c.isTransactionKeyword(first):
		return ClassifyResult{Type: StatementTypeTransaction, StatementTypeID: config.StatementTypeTransaction}
	case first == "INSERT", first == "UPSERT":
		return ClassifyResult{Type: StatementTypeDML, StatementTypeID: config.StatementTypeInsert, IsDML: true}
	case first == "UPDATE":
		return ClassifyResult{Type: StatementTypeDML, StatementTypeID: config.StatementTypeUpdate, IsDML: true}
	case first == "DELETE":
		return ClassifyResult{Type: StatementTypeDML, StatementTypeID: config.StatementTypeDelete, IsDML: true}
	}

	// Anything else (CALL, PUT, ...) is executed as a statement.
	return ClassifyResult{Type: StatementTypeDML, StatementTypeID: config.StatementTypeDML, IsDML: true}
}

func (c *Classifier) isTransactionKeyword(first string) bool {
	switch first {
	case "BEGIN", "START", "COMMIT", "ROLLBACK", "END":
		return true
	}
	return false
}

// createObjectKind returns the object kind of a CREATE statement (TABLE, VIEW,
// DATABASE, ...) skipping modifiers such as OR REPLACE / TEMPORARY, or "".
func createObjectKind(sql string) string {
	kws := leadingKeywords(sql, 8)
	if len(kws) == 0 || kws[0] != "CREATE" {
		return ""
	}
	for _, k := range kws[1:] {
		if !createModifiers[k] {
			return k
		}
	}
	return ""
}

// dropObjectKind returns the object kind of a DROP statement, or "".
func dropObjectKind(sql string) string {
	kws := leadingKeywords(sql, 2)
	if len(kws) < 2 || kws[0] != "DROP" {
		return ""
	}
	return kws[1]
}

// IsCreateTable checks if the SQL is a CREATE [OR REPLACE] [TEMPORARY|TRANSIENT] TABLE statement.
func (c *Classifier) IsCreateTable(sql string) bool { return createObjectKind(sql) == "TABLE" }

// IsDropTable checks if the SQL is a DROP TABLE statement.
func (c *Classifier) IsDropTable(sql string) bool { return dropObjectKind(sql) == "TABLE" }

// IsCreateDatabase checks if the SQL is a CREATE DATABASE statement.
func (c *Classifier) IsCreateDatabase(sql string) bool { return createObjectKind(sql) == "DATABASE" }

// IsDropDatabase checks if the SQL is a DROP DATABASE statement.
func (c *Classifier) IsDropDatabase(sql string) bool { return dropObjectKind(sql) == "DATABASE" }

// IsCreateSchema checks if the SQL is a CREATE SCHEMA statement.
func (c *Classifier) IsCreateSchema(sql string) bool { return createObjectKind(sql) == "SCHEMA" }

// IsDropSchema checks if the SQL is a DROP SCHEMA statement.
func (c *Classifier) IsDropSchema(sql string) bool { return dropObjectKind(sql) == "SCHEMA" }

// IsCopy checks if the SQL is a COPY INTO statement.
func (c *Classifier) IsCopy(sql string) bool { return hasLeading(sql, "COPY", "INTO") }

// DefaultClassifier is the default SQL classifier instance.
var DefaultClassifier = NewClassifier()

// ClassifySQL is a convenience function using the default classifier.
func ClassifySQL(sql string) ClassifyResult {
	return DefaultClassifier.Classify(sql)
}

// IsQuery is a convenience function to check if SQL is a query.
func IsQuery(sql string) bool {
	return DefaultClassifier.Classify(sql).IsQuery
}

// IsDDL is a convenience function to check if SQL is a DDL statement.
func IsDDL(sql string) bool {
	return DefaultClassifier.Classify(sql).IsDDL
}

// GetStatementTypeID is a convenience function to get the statement type ID.
func GetStatementTypeID(sql string) config.StatementTypeID {
	return DefaultClassifier.Classify(sql).StatementTypeID
}

// IsCopy is a convenience function to check if SQL is a COPY statement.
func IsCopy(sql string) bool {
	return DefaultClassifier.IsCopy(sql)
}

// IsMerge checks if the SQL is a MERGE INTO statement.
func (c *Classifier) IsMerge(sql string) bool { return hasLeading(sql, "MERGE") }

// IsUpsert checks if the SQL is an UPSERT statement (non-Snowflake dialect).
func (c *Classifier) IsUpsert(sql string) bool { return hasLeading(sql, "UPSERT") }

// IsTransaction checks if the SQL is a transaction control statement.
func (c *Classifier) IsTransaction(sql string) bool {
	kws := leadingKeywords(sql, 1)
	return len(kws) == 1 && c.isTransactionKeyword(kws[0])
}

// IsMerge is a convenience function to check if SQL is a MERGE statement.
func IsMerge(sql string) bool {
	return DefaultClassifier.IsMerge(sql)
}

// IsUpsert is a convenience function to check if SQL is an UPSERT statement.
func IsUpsert(sql string) bool {
	return DefaultClassifier.IsUpsert(sql)
}

// IsTransaction is a convenience function to check if SQL is a transaction statement.
func IsTransaction(sql string) bool {
	return DefaultClassifier.IsTransaction(sql)
}

// IsBegin checks if the SQL is a BEGIN/START TRANSACTION statement.
func IsBegin(sql string) bool {
	return hasLeading(sql, "BEGIN") || hasLeading(sql, "START", "TRANSACTION")
}

// IsCommit checks if the SQL is a COMMIT statement.
func IsCommit(sql string) bool {
	return hasLeading(sql, "COMMIT") || hasLeading(sql, "END")
}

// IsRollback checks if the SQL is a ROLLBACK statement.
func IsRollback(sql string) bool {
	return hasLeading(sql, "ROLLBACK")
}
