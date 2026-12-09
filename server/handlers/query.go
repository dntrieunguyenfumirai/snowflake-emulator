// Package handlers provides HTTP handlers for the Snowflake emulator API.
package handlers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/nnnkkk7/snowflake-emulator/pkg/config"
	"github.com/nnnkkk7/snowflake-emulator/pkg/query"
	"github.com/nnnkkk7/snowflake-emulator/pkg/session"
	"github.com/nnnkkk7/snowflake-emulator/server/apierror"
	"github.com/nnnkkk7/snowflake-emulator/server/types"
)

// QueryHandler handles query execution HTTP requests.
type QueryHandler struct {
	executor   *query.Executor
	sessionMgr *session.Manager
}

// NewQueryHandler creates a new query handler.
func NewQueryHandler(executor *query.Executor, sessionMgr *session.Manager) *QueryHandler {
	return &QueryHandler{
		executor:   executor,
		sessionMgr: sessionMgr,
	}
}

// ExecuteQuery handles query execution requests with gosnowflake protocol.
func (h *QueryHandler) ExecuteQuery(w http.ResponseWriter, r *http.Request) {
	token := extractToken(r)
	if token == "" {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeSessionNotFound, "Authorization token required"))
		return
	}

	sess, err := h.sessionMgr.ValidateSession(r.Context(), token)
	if err != nil {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeSessionExpired, "Session expired or invalid"))
		return
	}

	var req types.QueryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeInvalidParameter, "Invalid request body"))
		return
	}
	if req.SQLText == "" {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeInvalidParameter, "SQL text is required"))
		return
	}

	// The statement runs in the session's context; USE statements change it.
	sc := query.NewSessionContext(sess.Database, sess.CurrentSchema, sess.Role, sess.Warehouse, sess.Username)
	before := *sc
	ctx := query.WithSessionContext(r.Context(), sc)

	batch, err := convertQueryBindings(req.Bindings)
	if err != nil {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeInvalidParameter, err.Error()))
		return
	}

	queryID := generateQueryID()
	sessionID := fmt.Sprintf("%d", sess.ID)

	var data *types.QuerySuccessData
	if query.ClassifySQL(req.SQLText).IsQuery {
		data, err = h.runQuery(ctx, sessionID, queryID, req.SQLText, batch)
	} else {
		data, err = h.runStatement(ctx, sessionID, queryID, req.SQLText, batch)
	}
	if err != nil {
		sendError(w, apierror.WrapError(apierror.CodeSQLExecutionError, err.Error(), err))
		return
	}

	if *sc != before {
		_ = h.sessionMgr.UpdateSessionContext(ctx, token, sc.Database, sc.Schema)
		_ = h.sessionMgr.UpdateSessionRoleWarehouse(ctx, token, sc.Role, sc.Warehouse)
	}
	data.QueryID = queryID
	data.SQLState = apierror.SQLStateSuccess
	data.QueryResultFormat = config.QueryResultFormatJSON
	data.FinalDatabaseName = sc.Database
	data.FinalSchemaName = sc.Schema
	data.FinalRoleName = sc.Role
	data.FinalWarehouseName = sc.Warehouse

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(types.QueryResponse{Success: true, Data: data})
}

// runQuery executes a statement that returns rows.
func (h *QueryHandler) runQuery(ctx context.Context, sessionID, queryID, sqlText string,
	batch []map[string]*query.BindingValue) (*types.QuerySuccessData, error) {
	if len(batch) > 1 {
		return nil, fmt.Errorf("array binding is only supported for DML statements")
	}
	if len(batch) == 1 {
		bound, err := query.BindParameters(sqlText, batch[0])
		if err != nil {
			return nil, fmt.Errorf("binding error: %w", err)
		}
		sqlText = bound
	}

	result, err := h.executor.QueryWithHistory(ctx, sessionID, queryID, sqlText)
	if err != nil {
		return nil, err
	}
	n := int64(len(result.Rows))
	return &types.QuerySuccessData{
		StatementTypeID: int64(config.StatementTypeSelect),
		RowType:         result.ColumnTypes,
		RowSet:          query.EncodeRowSet(result.ColumnTypes, result.Rows),
		Total:           n,
		Returned:        n,
	}, nil
}

// runStatement executes a DML/DDL statement, once per binding row for array binding.
func (h *QueryHandler) runStatement(ctx context.Context, sessionID, queryID, sqlText string,
	batch []map[string]*query.BindingValue) (*types.QuerySuccessData, error) {
	var result *query.ExecResult
	if len(batch) == 0 {
		r, err := h.executor.ExecuteWithHistory(ctx, sessionID, queryID, sqlText)
		if err != nil {
			return nil, err
		}
		result = r
	} else {
		result = &query.ExecResult{}
		for i, bindings := range batch {
			bound, err := query.BindParameters(sqlText, bindings)
			if err != nil {
				return nil, fmt.Errorf("binding error: %w", err)
			}
			r, err := h.executor.ExecuteWithHistory(ctx, sessionID, queryID, bound)
			if err != nil {
				if len(batch) > 1 {
					return nil, fmt.Errorf("batch row %d: %w", i+1, err)
				}
				return nil, err
			}
			result.RowsAffected += r.RowsAffected
			result.RowsInserted += r.RowsInserted
			result.RowsUpdated += r.RowsUpdated
			result.RowsDeleted += r.RowsDeleted
			result.MergeActions = r.MergeActions
			result.Status = r.Status
		}
	}
	return execResultData(query.GetStatementTypeID(sqlText), result), nil
}

// execResultData builds the one-row result Snowflake returns for a statement:
// per-action row counts for DML (drivers sum the first row into the update
// count), a "status" message for everything else.
func execResultData(stmtType config.StatementTypeID, r *query.ExecResult) *types.QuerySuccessData {
	type col struct {
		name  string
		value int64
	}
	var counts []col
	switch stmtType {
	case config.StatementTypeInsert:
		counts = []col{{"number of rows inserted", r.RowsAffected}}
	case config.StatementTypeUpdate:
		counts = []col{{"number of rows updated", r.RowsAffected}, {"number of multi-joined rows updated", 0}}
	case config.StatementTypeDelete:
		counts = []col{{"number of rows deleted", r.RowsAffected}}
	case config.StatementTypeMerge:
		actions := r.MergeActions
		if len(actions) == 0 {
			actions = []string{"INSERT", "UPDATE", "DELETE"}
		}
		for _, a := range actions {
			switch a {
			case "INSERT":
				counts = append(counts, col{"number of rows inserted", r.RowsInserted})
			case "UPDATE":
				counts = append(counts, col{"number of rows updated", r.RowsUpdated})
			case "DELETE":
				counts = append(counts, col{"number of rows deleted", r.RowsDeleted})
			}
		}
	case config.StatementTypeDML:
		counts = []col{{"number of rows affected", r.RowsAffected}}
	}

	data := &types.QuerySuccessData{StatementTypeID: int64(stmtType), Total: 1, Returned: 1}
	if counts == nil {
		status := r.Status
		if status == "" {
			status = query.StatusSuccess
		}
		data.RowType = []types.ColumnMetadata{{Name: "status", Type: "text", Length: 16777216, ByteLength: 16777216, Nullable: true}}
		data.RowSet = [][]*string{{&status}}
		return data
	}

	row := make([]*string, len(counts))
	for i, c := range counts {
		data.RowType = append(data.RowType, types.ColumnMetadata{Name: c.name, Type: "fixed", Precision: 19, Nullable: false})
		v := strconv.FormatInt(c.value, 10)
		row[i] = &v
	}
	data.RowSet = [][]*string{row}
	return data
}

// convertQueryBindings turns request bindings into one binding map per row:
// a single map for scalar values, one per array element for array binding.
func convertQueryBindings(in map[string]types.QueryBinding) ([]map[string]*query.BindingValue, error) {
	if len(in) == 0 {
		return nil, nil
	}
	rows := 1
	for _, b := range in {
		if arr, ok := b.Value.([]interface{}); ok {
			if rows > 1 && len(arr) != rows && len(arr) != 0 {
				return nil, fmt.Errorf("array bindings have different lengths")
			}
			rows = len(arr)
		}
	}
	batch := make([]map[string]*query.BindingValue, rows)
	for i := range batch {
		batch[i] = make(map[string]*query.BindingValue, len(in))
	}
	for key, b := range in {
		for i := 0; i < rows; i++ {
			v := b.Value
			if arr, ok := v.([]interface{}); ok {
				v = nil
				if i < len(arr) {
					v = arr[i]
				}
			}
			batch[i][key] = bindingValue(b.Type, v)
		}
	}
	return batch, nil
}

func bindingValue(typ string, v interface{}) *query.BindingValue {
	switch x := v.(type) {
	case nil:
		return &query.BindingValue{Type: typ, Null: true}
	case string:
		return &query.BindingValue{Type: typ, Value: x}
	case float64:
		return &query.BindingValue{Type: typ, Value: strconv.FormatFloat(x, 'f', -1, 64)}
	default:
		if b, err := json.Marshal(x); err == nil {
			return &query.BindingValue{Type: typ, Value: string(b)}
		}
		return &query.BindingValue{Type: typ, Value: fmt.Sprint(x)}
	}
}

// AbortQuery handles query abort requests.
func (h *QueryHandler) AbortQuery(w http.ResponseWriter, r *http.Request) {
	var req types.AbortRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendError(w, apierror.NewSnowflakeError(apierror.CodeInvalidParameter, "Invalid request body"))
		return
	}

	// TODO: Implement query cancellation tracking
	resp := types.AbortResponse{
		Success: true,
		Message: "Query abort requested (not yet implemented)",
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// generateQueryID generates a unique query ID.
func generateQueryID() string {
	bytes := make([]byte, 8)
	if _, err := rand.Read(bytes); err != nil {
		// Fallback to timestamp-only ID if random generation fails
		return fmt.Sprintf("01%d-00000000", time.Now().Unix())
	}
	timestamp := time.Now().Unix()
	return fmt.Sprintf("01%d-%s", timestamp, hex.EncodeToString(bytes))
}
