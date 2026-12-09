package query

import (
	"context"
	"strings"

	"github.com/nnnkkk7/snowflake-emulator/pkg/config"
)

// SessionContext is the Snowflake session state a statement executes in.
// Unqualified object names resolve against Database/Schema, CURRENT_*()
// functions return these values, and USE statements update them in place.
type SessionContext struct {
	Database  string
	Schema    string
	Role      string
	Warehouse string
	User      string
}

// NewSessionContext builds a session context; empty values get the emulator
// defaults and names are normalized like Snowflake identifiers.
func NewSessionContext(database, schema, role, warehouse, user string) *SessionContext {
	sc := &SessionContext{
		Database:  normalizeIdent(database),
		Schema:    normalizeIdent(schema),
		Role:      normalizeIdent(role),
		Warehouse: normalizeIdent(warehouse),
		User:      normalizeIdent(user),
	}
	sc.applyDefaults()
	return sc
}

func (sc *SessionContext) applyDefaults() {
	if sc.Database == "" {
		sc.Database = config.DefaultDatabase
	}
	if sc.Schema == "" {
		sc.Schema = config.DefaultSchema
	}
	if sc.Role == "" {
		sc.Role = config.DefaultRole
	}
	if sc.User == "" {
		sc.User = config.DefaultUser
	}
}

// normalizeIdent applies Snowflake identifier rules to a name supplied outside
// SQL text (login request, REST body): "quoted" keeps its case, otherwise upper-case.
func normalizeIdent(name string) string {
	name = strings.TrimSpace(name)
	if len(name) >= 2 && strings.HasPrefix(name, `"`) && strings.HasSuffix(name, `"`) {
		return strings.ReplaceAll(name[1:len(name)-1], `""`, `"`)
	}
	return strings.ToUpper(name)
}

type sessionContextKey struct{}

// WithSessionContext attaches a session context to ctx. The executor mutates
// sc when it runs USE statements, so callers can persist the new state afterwards.
func WithSessionContext(ctx context.Context, sc *SessionContext) context.Context {
	return context.WithValue(ctx, sessionContextKey{}, sc)
}

// SessionFromContext returns the session context attached to ctx, or a default
// context (TEST_DB.PUBLIC) when none is attached. Missing fields get defaults.
func SessionFromContext(ctx context.Context) *SessionContext {
	sc, _ := ctx.Value(sessionContextKey{}).(*SessionContext)
	if sc == nil {
		sc = &SessionContext{}
	}
	sc.applyDefaults()
	return sc
}
