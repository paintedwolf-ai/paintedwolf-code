package coordinationrecords_test

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type reservationScopeStub struct {
	bySession map[string][]api.BoardReservationEntry
}

func (s reservationScopeStub) BoardWorkers(context.Context, string) ([]api.BoardWorker, error) {
	return nil, nil
}
func (s reservationScopeStub) BoardWorker(context.Context, string, string) (api.BoardWorker, bool, error) {
	return api.BoardWorker{}, false, nil
}
func (s reservationScopeStub) WorkerStates(context.Context, string) ([]coordinationrecords.WorkerStateRecord, error) {
	return nil, nil
}
func (s reservationScopeStub) WorkerState(context.Context, string, string) (coordinationrecords.WorkerStateRecord, bool, error) {
	return coordinationrecords.WorkerStateRecord{}, false, nil
}
func (s reservationScopeStub) WorkerTasks(context.Context, string) ([]api.WorkerTask, error) {
	return nil, nil
}
func (s reservationScopeStub) WorkerTasksForWorker(context.Context, string, string) ([]api.WorkerTask, error) {
	return nil, nil
}
func (s reservationScopeStub) WorkerRecords(context.Context, string) ([]workerrecords.Worker, error) {
	return nil, nil
}
func (s reservationScopeStub) WorkerRecord(context.Context, string, string) (workerrecords.Worker, bool, error) {
	return workerrecords.Worker{}, false, nil
}
func (s reservationScopeStub) WorkerRounds(context.Context, workerrecords.Actor, string) (workerrecords.WorkerSnapshot, error) {
	return workerrecords.WorkerSnapshot{}, nil
}
func (s reservationScopeStub) WorkerMessageCounts(context.Context, workerrecords.Actor, string) (workerrecords.MessageCounts, error) {
	return workerrecords.MessageCounts{}, nil
}
func (s reservationScopeStub) Reservations(_ context.Context, sessionID string) ([]api.BoardReservationEntry, error) {
	return s.bySession[sessionID], nil
}

func TestPathReservationsThreeLevelScope(t *testing.T) {
	src := reservationScopeStub{
		bySession: map[string][]api.BoardReservationEntry{
			"root": {
				{Path: "mid.go", JobID: "job-mid", LegLabel: "mid"},
				{Path: "peer0.go", JobID: "job-peer0", LegLabel: "peer0"},
			},
			"mid-sess": {
				{Path: "leafA.go", JobID: "job-leafA", LegLabel: "leafA"},
				{Path: "leafB.go", JobID: "job-leafB", LegLabel: "leafB"},
			},
		},
	}

	query := func(deps coordinationrecords.Deps) []string {
		t.Helper()
		var readers recordrelations.Readers
		coordinationrecords.Bind(&readers, deps)
		rows, _, err := readers.PathReservations(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "query path_reservations", err)
		var paths []string
		for _, r := range rows {
			paths = append(paths, r.Path)
		}
		return paths
	}

	// Level 0 (root chat): sees holds among its own workers only.
	rootPaths := query(coordinationrecords.Deps{
		SessionID: "root", RootSessionID: "root", Workers: src,
	})
	if want := []string{"mid.go", "peer0.go"}; !slices.Equal(rootPaths, want) {
		t.Fatalf("root path_reservations = %v, want %v", rootPaths, want)
	}

	// Level 1 (coordinating worker): sees holds among its own workers and those beside it under root.
	midPaths := query(coordinationrecords.Deps{
		SessionID: "mid-sess", ParentSessionID: "root", RootSessionID: "root", IsWorker: true, Workers: src,
	})
	if want := []string{"leafA.go", "leafB.go", "mid.go", "peer0.go"}; !slices.Equal(midPaths, want) {
		t.Fatalf("mid path_reservations = %v, want %v", midPaths, want)
	}

	// Level 2 (leaf worker): sees holds beside it under mid-sess, not root's holds.
	leafPaths := query(coordinationrecords.Deps{
		SessionID: "leafA-sess", ParentSessionID: "mid-sess", RootSessionID: "root", IsWorker: true, Workers: src,
	})
	if want := []string{"leafA.go", "leafB.go"}; !slices.Equal(leafPaths, want) {
		t.Fatalf("leaf path_reservations = %v, want %v", leafPaths, want)
	}
}
