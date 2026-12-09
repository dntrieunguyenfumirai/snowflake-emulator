package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/nnnkkk7/snowflake-emulator/pkg/config"
	"github.com/nnnkkk7/snowflake-emulator/pkg/metadata"
	"github.com/nnnkkk7/snowflake-emulator/pkg/session"
	"github.com/nnnkkk7/snowflake-emulator/server/apierror"
	"github.com/nnnkkk7/snowflake-emulator/server/types"
)

// SessionHandler handles session-related HTTP requests.
type SessionHandler struct {
	sessionMgr *session.Manager
	repo       *metadata.Repository
}

// RenewSessionRequest represents a session renewal request (legacy).
type RenewSessionRequest struct {
	Token string `json:"token"`
}

// RenewSessionResponse represents a session renewal response (legacy).
type RenewSessionResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
	Code    string `json:"code,omitempty"`
}

// LogoutRequest represents a logout request.
type LogoutRequest struct {
	Token string `json:"token"`
}

// LogoutResponse represents a logout response.
type LogoutResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
}

// UseContextRequest represents a USE DATABASE/SCHEMA request.
type UseContextRequest struct {
	Token    string `json:"token"`
	Database string `json:"database,omitempty"`
	Schema   string `json:"schema,omitempty"`
}

// UseContextResponse represents a USE context response.
type UseContextResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
}

// NewSessionHandler creates a new session handler.
func NewSessionHandler(sessionMgr *session.Manager, repo *metadata.Repository) *SessionHandler {
	return &SessionHandler{
		sessionMgr: sessionMgr,
		repo:       repo,
	}
}

// Login handles login requests with gosnowflake protocol.
func (h *SessionHandler) Login(w http.ResponseWriter, r *http.Request) {
	var req types.LoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeInvalidParameter, "Invalid request body"))
		return
	}

	// Validate required fields
	if req.Data.LoginName == "" || req.Data.Password == "" {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeAuthenticationFailed, "Username and password are required"))
		return
	}

	// Snowflake drivers (Python connector, JDBC, gosnowflake) pass databaseName,
	// schemaName, warehouse, and roleName as URL query parameters on login-request.
	// Fall back to query parameters when the JSON body omits them.
	q := r.URL.Query()
	database := normalizeLoginIdent(firstNonEmpty(req.Data.DatabaseName, q.Get("databaseName")))
	if database == "" {
		database = config.DefaultDatabase
	}

	schema := normalizeLoginIdent(firstNonEmpty(req.Data.SchemaName, q.Get("schemaName")))
	if schema == "" {
		schema = config.DefaultSchema
	}

	warehouse := normalizeLoginIdent(firstNonEmpty(req.Data.WarehouseName, q.Get("warehouse"), q.Get("warehouseName")))
	role := normalizeLoginIdent(firstNonEmpty(req.Data.RoleName, q.Get("roleName")))
	if role == "" {
		role = config.DefaultRole
	}

	ctx := r.Context()

	// Ensure database exists (try to get it, create if not found)
	_, err := h.repo.GetDatabaseByName(ctx, database)
	if err != nil {
		// Database doesn't exist, create it
		db, err := h.repo.CreateDatabase(ctx, database, "Auto-created database")
		if err != nil {
			sendError(w, apierror.NewSnowflakeError(apierror.CodeInternalError, "Failed to initialize database"))
			return
		}
		if _, err := h.repo.CreateSchema(ctx, db.ID, schema, ""); err != nil && !strings.Contains(err.Error(), "already exists") {
			sendError(w, apierror.NewSnowflakeError(apierror.CodeInternalError, "Failed to initialize schema"))
			return
		}
	} else {
		// Ensure requested schema exists for JDBC/DBeaver workflows.
		db, err := h.repo.GetDatabaseByName(ctx, database)
		if err == nil {
			if _, err := h.repo.GetSchemaByName(ctx, db.ID, schema); err != nil {
				_, _ = h.repo.CreateSchema(ctx, db.ID, schema, "Auto-created schema")
			}
		}
	}

	// Create session with master token support
	sess, err := h.sessionMgr.CreateSession(ctx, req.Data.LoginName, database, schema)
	if err != nil {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeInternalError, "Failed to create session"))
		return
	}

	// Build parameter bindings from default session parameters
	defaultParams := config.DefaultSessionParameters()
	parameters := make([]types.ParameterBinding, 0, len(defaultParams)+len(req.Data.SessionParams))
	for name, value := range defaultParams {
		parameters = append(parameters, types.ParameterBinding{Name: string(name), Value: value})
	}

	// Add user-provided session parameters
	for k, v := range req.Data.SessionParams {
		// Convert any type to string for the response
		var strValue string
		switch val := v.(type) {
		case string:
			strValue = val
		case bool:
			if val {
				strValue = "true"
			} else {
				strValue = "false"
			}
		default:
			strValue = fmt.Sprintf("%v", v)
		}
		parameters = append(parameters, types.ParameterBinding{Name: k, Value: strValue})
	}

	// Every role has full read/write access in the emulator; whatever the
	// client asks for is granted, ACCOUNTADMIN when it asks for none.
	_ = h.sessionMgr.UpdateSessionRoleWarehouse(ctx, sess.Token, role, warehouse)

	// Build success response
	resp := types.LoginResponse{
		Success: true,
		Data: &types.LoginSuccessData{
			Token:                   sess.Token,
			MasterToken:             sess.MasterToken,
			ValidityInSeconds:       sess.ValidityInSeconds,
			MasterValidityInSeconds: sess.MasterValidityInSeconds,
			SessionID:               sess.ID,
			Parameters:              parameters,
			SessionInfo: types.SessionInfo{
				DatabaseName:  database,
				SchemaName:    schema,
				WarehouseName: warehouse,
				RoleName:      role,
			},
		},
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// AuthenticatorRequest handles JDBC authenticator discovery (Okta/SSO probe).
// Newer Snowflake JDBC / DBeaver call POST /session/authenticator-request before
// login. Returning HTTP 404 breaks the connection; acknowledge the probe so
// clients that use authenticator=snowflake can proceed to login-request.
func (h *SessionHandler) AuthenticatorRequest(w http.ResponseWriter, _ *http.Request) {
	resp := map[string]any{
		"success": true,
		"data": map[string]any{
			"tokenUrl": "",
			"ssoUrl":   "",
		},
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// TokenRequest handles token renewal with master token.
// Snowflake JDBC sends master token in Authorization header and
// {oldSessionToken, requestType} in the JSON body.
func (h *SessionHandler) TokenRequest(w http.ResponseWriter, r *http.Request) {
	var req types.TokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeInvalidParameter, "Invalid request body"))
		return
	}

	masterToken := req.MasterToken
	if masterToken == "" {
		masterToken = extractToken(r)
	}
	if masterToken == "" {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeInvalidParameter, "Master token is required"))
		return
	}

	ctx := r.Context()

	// Renew session token using master token
	sess, newToken, err := h.sessionMgr.RenewToken(ctx, masterToken)
	if err != nil {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeSessionExpired, "Master token is invalid or expired"))
		return
	}

	resp := types.TokenResponse{
		Success: true,
		Data: &types.TokenSuccessData{
			SessionToken:      newToken,
			MasterToken:       sess.MasterToken,
			ValidityInSeconds: sess.ValidityInSeconds,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// Heartbeat handles session keep-alive requests.
func (h *SessionHandler) Heartbeat(w http.ResponseWriter, r *http.Request) {
	token := extractToken(r)
	if token == "" {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeSessionNotFound, "Authorization token required"))
		return
	}

	ctx := r.Context()

	// Update last accessed time
	if err := h.sessionMgr.UpdateLastAccessed(ctx, token); err != nil {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeSessionNotFound, "Session not found"))
		return
	}

	resp := types.HeartbeatResponse{
		Success: true,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// RenewSession handles session renewal requests (legacy - delegates to TokenRequest).
func (h *SessionHandler) RenewSession(w http.ResponseWriter, r *http.Request) {
	h.TokenRequest(w, r)
}

// Logout handles logout requests.
func (h *SessionHandler) Logout(w http.ResponseWriter, r *http.Request) {
	var req LogoutRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeInvalidParameter, "Invalid request body"))
		return
	}

	ctx := r.Context()

	// Close session
	if err := h.sessionMgr.CloseSession(ctx, req.Token); err != nil {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeInternalError, "Failed to close session"))
		return
	}

	// Write success response
	resp := LogoutResponse{
		Success: true,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// UseContext handles USE DATABASE/SCHEMA requests.
func (h *SessionHandler) UseContext(w http.ResponseWriter, r *http.Request) {
	var req UseContextRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeInvalidParameter, "Invalid request body"))
		return
	}

	ctx := r.Context()

	// Update session context
	if err := h.sessionMgr.UpdateSessionContext(ctx, req.Token, req.Database, req.Schema); err != nil {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeInvalidParameter, "Failed to update session context"))
		return
	}

	// Write success response
	resp := UseContextResponse{
		Success: true,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// sendError sends an error response using gosnowflake protocol.
func sendError(w http.ResponseWriter, err *apierror.SnowflakeError) {
	resp := apierror.ErrorResponse{
		Success:  false,
		Message:  err.Message,
		Code:     err.Code,
		SQLState: err.SQLState,
		Data:     err.Data,
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK) // Snowflake returns 200 even for errors
	_ = json.NewEncoder(w).Encode(resp)
}

// CloseSession handles POST /session?delete=true from gosnowflake/JDBC.
func (h *SessionHandler) CloseSession(w http.ResponseWriter, r *http.Request) {
	// Only close when explicitly requested; ignore other POST /session probes.
	if r.URL.Query().Get("delete") != "true" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"data":    nil,
		})
		return
	}

	token := extractToken(r)
	if token == "" {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeSessionNotFound, "Authorization token required"))
		return
	}

	ctx := r.Context()

	// Close session
	if err := h.sessionMgr.CloseSession(ctx, token); err != nil {
		// Session might already be closed, treat as success
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"data":    nil,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"data":    nil,
	})
}

// extractToken extracts the session token from Authorization header.
// Supports multiple formats:
// - Snowflake Token="xxx" (gosnowflake format)
// - Bearer xxx (standard format)
func extractToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if auth == "" {
		return ""
	}

	auth = strings.TrimSpace(auth)

	// Parse "Snowflake Token="xxx"" (case-insensitive for "Snowflake")
	if len(auth) >= 17 && strings.EqualFold(auth[:10], "Snowflake ") {
		rest := auth[10:]
		if strings.HasPrefix(rest, "Token=\"") && strings.HasSuffix(rest, "\"") {
			return rest[7 : len(rest)-1]
		}
		// Handle without quotes: Snowflake Token=xxx
		if strings.HasPrefix(rest, "Token=") {
			return rest[6:]
		}
	}

	// Parse "Bearer xxx" (case-insensitive)
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}

	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// normalizeLoginIdent applies Snowflake identifier rules to login parameters:
// double-quoted identifiers preserve case (with outer quotes stripped), while
// unquoted identifiers are upper-cased.
func normalizeLoginIdent(name string) string {
	name = strings.TrimSpace(name)
	if len(name) >= 2 && strings.HasPrefix(name, `"`) && strings.HasSuffix(name, `"`) {
		return strings.ReplaceAll(name[1:len(name)-1], `""`, `"`)
	}
	return strings.ToUpper(name)
}
