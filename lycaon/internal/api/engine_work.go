package api

import (
	"net/http"
	"runtime/metrics"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/exec"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	wire "github.com/lycaon/lycaon/pkg/api"
)

var engineWorkMetrics = []string{
	"/sched/goroutines:goroutines",
	"/sched/goroutines-created:goroutines",
	"/gc/cycles/total:gc-cycles",
}

func (s *Server) handleGetEngineWork(w http.ResponseWriter, _ *http.Request) {
	httpio.WriteJSON(w, http.StatusOK, readEngineWork())
}

func readEngineWork() wire.EngineWork {
	samples := make([]metrics.Sample, len(engineWorkMetrics))
	for i, name := range engineWorkMetrics {
		samples[i].Name = name
	}
	metrics.Read(samples)
	store := db.ProcessWork()
	flushes, paths := sourcefeed.ConvergedWork()
	return wire.EngineWork{
		Goroutines:           int64(samples[0].Value.Uint64()),
		GoroutinesCreated:    int64(samples[1].Value.Uint64()),
		GcCycles:             int64(samples[2].Value.Uint64()),
		ProcessLaunches:      exec.ProcessLaunches(),
		StoreStatements:      store.Statements,
		StoreTransactions:    store.Transactions,
		SourceChangeFlushes:  flushes,
		SourceChangesFlushed: paths,
		ScanDispatches:       scancadence.RootDispatches(),
	}
}
