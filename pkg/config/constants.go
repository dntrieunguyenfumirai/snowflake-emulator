// Package config provides configuration constants for the Snowflake emulator.
package config

// Default database and schema settings.
const (
	DefaultDatabase = "TEST_DB"
	DefaultSchema   = "PUBLIC"
)

// StatementTypeID represents Snowflake statement type identifiers.
type StatementTypeID int64

// Statement type IDs as returned by Snowflake (statementTypeId in query responses).
// Drivers depend on these ranges: gosnowflake and JDBC only compute the update
// count of a statement whose ID is in the DML range 0x3000-0x3500.
const (
	StatementTypeSelect      StatementTypeID = 0x1000
	StatementTypeDML         StatementTypeID = 0x3000
	StatementTypeInsert      StatementTypeID = 0x3100
	StatementTypeUpdate      StatementTypeID = 0x3200
	StatementTypeDelete      StatementTypeID = 0x3300
	StatementTypeMerge       StatementTypeID = 0x3400
	StatementTypeSCL         StatementTypeID = 0x4000 // USE, ALTER SESSION
	StatementTypeTransaction StatementTypeID = 0x5000 // BEGIN, COMMIT, ROLLBACK
	StatementTypeDDL         StatementTypeID = 0x6000
	StatementTypeDrop        StatementTypeID = 0x6000
)

// QueryResultFormat defines the format of query results.
const (
	QueryResultFormatJSON = "json"
)

// Session parameter defaults.
const (
	DefaultTimezone               = "UTC"
	DefaultTimestampOutputFormat  = "YYYY-MM-DD HH24:MI:SS"
	DefaultClientSessionKeepAlive = "false"
	DefaultQueryTag               = ""
	DefaultAutocommit             = "true"
	// DefaultRole is the role a session gets when the client names none.
	// The emulator has no access control: every role can read and write every
	// object, and ACCOUNTADMIN makes that explicit to clients that check.
	DefaultRole = "ACCOUNTADMIN"
	// DefaultUser is reported by CURRENT_USER() when the session has no user.
	DefaultUser = "EMULATOR_USER"
)

// AllRoles lists the system roles the emulator reports. Every session holds all
// of them (CURRENT_AVAILABLE_ROLES, SHOW ROLES), since access is never checked.
var AllRoles = []string{"ACCOUNTADMIN", "ORGADMIN", "SECURITYADMIN", "SYSADMIN", "USERADMIN", "PUBLIC"}

// SessionParameter represents a session parameter name.
type SessionParameter string

// Session parameter names.
const (
	ParamTimezone               SessionParameter = "TIMEZONE"
	ParamTimestampOutputFormat  SessionParameter = "TIMESTAMP_OUTPUT_FORMAT"
	ParamClientSessionKeepAlive SessionParameter = "CLIENT_SESSION_KEEP_ALIVE"
	ParamQueryTag               SessionParameter = "QUERY_TAG"
	ParamGoQueryResultFormat    SessionParameter = "GO_QUERY_RESULT_FORMAT"
	ParamAutocommit             SessionParameter = "AUTOCOMMIT"
)

// DefaultSessionParameters returns the default session parameters.
func DefaultSessionParameters() map[SessionParameter]string {
	return map[SessionParameter]string{
		ParamTimezone:               DefaultTimezone,
		ParamTimestampOutputFormat:  DefaultTimestampOutputFormat,
		ParamClientSessionKeepAlive: DefaultClientSessionKeepAlive,
		ParamQueryTag:               DefaultQueryTag,
		ParamGoQueryResultFormat:    QueryResultFormatJSON,
		// JDBC (DBeaver) requires AUTOCOMMIT in login response; missing value causes NPE.
		ParamAutocommit: DefaultAutocommit,
	}
}
