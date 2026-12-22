package worker

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
)

// Every field worker_history returns is a column of workers or worker_rounds or a recorded drop.
func TestWorkerHistoryIsAccountedByRecordRelations(t *testing.T) {
	recordtest.AccountFields(t,
		[]reflect.Type{
			reflect.TypeFor[workerHistoryResult](),
			reflect.TypeFor[workerHistoryRound](),
			reflect.TypeFor[workerHistoryMessage](),
		},
		recordtest.Rows{
			reflect.TypeFor[workerHistoryResult]():  recordrelations.Workers,
			reflect.TypeFor[workerHistoryRound]():   recordrelations.WorkerRounds,
			reflect.TypeFor[workerHistoryMessage](): recordrelations.WorkerRounds,
		},
		recordrelations.Workers,
		recordrelations.WorkerRounds,
	)
}
