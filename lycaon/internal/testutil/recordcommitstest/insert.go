package recordcommitstest

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Service prepares and applies the rows of one relation.
type Service interface {
	recordcommits.Service
	recordcommits.Preparer
}

// Insert commits one row for a tool call as its command does, and ends that
// command. Values that are not text go in as JSON. It returns the row's id and
// the records of the command, or why the row was refused.
func Insert(t testing.TB, database db.Handle, service Service, session, toolCall, principal string, relation recordrelations.Name, values map[string]any) (string, []recordcommits.Record, error) {
	t.Helper()
	declared, _ := recordrelations.Lookup(string(relation))
	op, ok := declared.Write.OperationByID(string(relation) + ".insert")
	if !ok {
		t.Fatalf("%s takes no row", relation)
	}
	row := make(map[string]any, len(values))
	for column, value := range values {
		if text, isText := value.(string); isText {
			row[column] = text
			continue
		}
		raw, err := json.Marshal(value)
		testutil.FailErr(t, "encode "+column, err)
		row[column] = string(raw)
	}
	id := uuid.NewString()
	request := op.Request(relation, recordrelations.WriteRequest{Op: recordrelations.RequestInsert, ID: id, Values: row})
	store := recordcommits.New(database, db.New(database), recordcommits.Options{Services: map[string]recordcommits.Service{op.Service: service}})
	call := store.Begin(session, toolCall, principal)
	proposal, err := call.Propose(t.Context(), toolCall, []recordrelations.WriteRequest{request}, recordcommits.Admission{
		Admit: func(context.Context, []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
			return map[string]recordcommits.Preparer{op.Service: service}, nil
		},
	})
	if err != nil {
		return "", nil, err
	}
	if _, err := call.Commit(t.Context(), proposal); err != nil {
		return "", nil, err
	}
	records, err := call.End(t.Context())
	testutil.FailErr(t, "end the command", err)
	return id, records, nil
}
