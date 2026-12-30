package worker

import (
	"testing"

	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestStoppedRoundsWithKeptChangesOpenAReadablePromotion(t *testing.T) {
	for _, status := range []api.WorkerStatus{api.WorkerStatusFailed, api.WorkerStatusCanceled} {
		t.Run(string(status), func(t *testing.T) {
			ctx := t.Context()
			f := newSettlementFixture(t, 1)
			claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}, nil)
			kept := keptChanges{checkpointID: "kept"}
			var won bool
			var err error
			if status == api.WorkerStatusFailed {
				won, _, err = f.q.store.FailJob(ctx, claimed, "boom", nil, kept, "")
			} else {
				won, err = f.q.store.CancelJob(ctx, claimed.ID, nil, kept)
			}
			if err != nil || !won {
				t.Fatalf("settle round = %v, %v", won, err)
			}
			tx, err := f.db.BeginTx(ctx, nil)
			testutil.FailErr(t, "read promotion", err)
			defer func() { _ = tx.Rollback() }()
			rc := questionrelations.ReaderContext{Tx: tx, Reach: recordrelations.Reach{
				Topology: recordrelations.Topology{SessionID: f.coord.SessionID},
				Kinds:    map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true},
			}}
			events, _, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{Equal: map[string]any{"kind": "promotion_opened"}})
			testutil.FailErr(t, "read promotions opened", err)
			if len(events) != 1 || events[0].RequirementId == nil {
				t.Fatalf("promotions opened = %+v, want one for the stopped round", events)
			}
			id := *events[0].RequirementId
			reqs, _, err := questionrelations.ReadRequirements(ctx, rc, recordrelations.Request{Equal: map[string]any{"id": id}})
			testutil.FailErr(t, "read requirement", err)
			if len(reqs) != 1 || reqs[0].State != string(questionledgers.ReqOpen) {
				t.Fatalf("requirement %s = %+v, want open", id, reqs)
			}
		})
	}
}
