package recordcommitstest

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// Row is one change that a test makes to a record.
type Row struct {
	// Operation is the declared operation, such as workers.insert.
	Operation string
	// Values are the columns. Lists and objects are written as JSON text.
	Values map[string]any
	// Before is the row that an update or delete changes.
	Before map[string]any
	Copied bool
}

// Request builds the request that the host builds from the operation's declaration.
func (r Row) Request(t testing.TB) recordrelations.WriteRequest {
	t.Helper()
	for _, relation := range recordrelations.All() {
		if relation.Write == nil {
			continue
		}
		op, ok := relation.Write.OperationByID(r.Operation)
		if !ok {
			continue
		}
		request := recordrelations.WriteRequest{Op: requestOp(op), Values: map[string]any{}, Before: r.Before, Copied: r.Copied}
		for name, value := range r.Values {
			switch v := value.(type) {
			case []any, map[string]any:
				raw, err := json.Marshal(value)
				testutil.FailErr(t, "encode "+name, err)
				value = string(raw)
			case int:
				value = int64(v)
			}
			request.Values[name] = value
			if request.Op == recordrelations.RequestUpdate {
				request.Columns = append(request.Columns, name)
			}
		}
		return op.Request(relation.Name, request)
	}
	t.Fatalf("no relation declares %s", r.Operation)
	return recordrelations.WriteRequest{}
}

// Authorize decides on the row as the database does before it stages a
// statement's row, for an actor whose profile grants the operation.
func (r Row) Authorize(t testing.TB, actor recordrelations.Topology) error {
	t.Helper()
	request := r.Request(t)
	relations := recordrelations.All()
	i := slices.IndexFunc(relations, func(rel recordrelations.Relation) bool { return rel.Name == request.Relation })
	attempt := recordrelations.WriteAttempt{
		Form: recordrelations.WriteFormInsert, Columns: slices.Sorted(maps.Keys(r.Values)),
		Values: request.Values, TargetRow: request.Values,
		Context: recordrelations.WriteContextForegroundSQLite, Mode: recordrelations.WriteModeNormal,
	}
	switch request.Op {
	case recordrelations.RequestUpdate:
		attempt.Form, attempt.Before, attempt.TargetRow = recordrelations.WriteFormUpdate, r.Before, r.Before
	case recordrelations.RequestDelete:
		attempt.Form, attempt.Before, attempt.TargetRow = recordrelations.WriteFormDelete, r.Before, r.Before
	}
	reach := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(), WriteOperations: map[string]bool{r.Operation: true}, Topology: actor,
	}
	return reach.AuthorizeWrite(relations[i], attempt).Refusal
}

// Write commits the rows as one statement of the call and returns their
// results, or the refusal as the rejection that the model's call ends in.
func Write(t testing.TB, store *recordcommits.Store, session, call string, admission recordcommits.Admission, rows ...Row) ([]recordcommits.RowResult, error) {
	t.Helper()
	requests := make([]recordrelations.WriteRequest, len(rows))
	for i, row := range rows {
		requests[i] = row.Request(t)
	}
	c := store.Begin(session, call, "coordinator")
	proposal, err := c.Propose(t.Context(), "op-"+call, requests, admission)
	var record recordcommits.Record
	if err == nil {
		record, err = c.Commit(t.Context(), proposal)
		_, endErr := c.End(t.Context())
		err = errors.Join(err, record.Err(), endErr)
	}
	var refused *recordrelations.RequestRefusedError
	if errors.As(err, &refused) {
		return nil, &toolrejection.ToolReject{Code: refused.Code, Data: refused.Data}
	}
	if err != nil {
		return nil, err
	}
	return record.CommitOutcome.Rows, nil
}

func requestOp(op recordrelations.WriteOperation) recordrelations.RequestOp {
	for _, form := range op.Forms {
		switch form.Kind {
		case recordrelations.WriteFormUpdate:
			return recordrelations.RequestUpdate
		case recordrelations.WriteFormDelete:
			return recordrelations.RequestDelete
		}
	}
	return recordrelations.RequestInsert
}
