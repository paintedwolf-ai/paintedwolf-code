package worker

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMergeResultRequiresCompatiblePathOrders(t *testing.T) {
	first := PromotePathOrder{Path: "a", Order: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{"one"}}
	for _, second := range []PromotePathOrder{
		{Path: "b", Order: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{"two"}},
		{Path: "b", Order: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: []string{"one"}},
		{Path: "b", Order: api.WorkerPromoteOrderSequential},
	} {
		for _, orders := range [][]PromotePathOrder{{first, second}, {second, first}} {
			var result api.WorkerMergeResult
			assessment := PromoteAssessment{CleanPaths: []string{"a", "b"}, PathOrders: orders}
			testutil.FailErr(t, "prepare merge result", fillMergeResult(t.Context(), &result, assessment, promoteOutputOpts{}))
			if result.PromoteOrder != api.WorkerPromoteOrderSequential || len(result.PromoteAfter)+len(result.BlockedBy) != 0 {
				t.Fatalf("orders %+v gave %+v", orders, result)
			}
		}
	}
}
