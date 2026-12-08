package api

import (
	"net/http"
	"runtime/metrics"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workcount"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// engineWorkFormat advances only when an existing name changes meaning or is
// removed; adding a name keeps it.
const engineWorkFormat = 1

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
	counters := workcount.Snapshot()
	counters["runtime"] = map[string]int64{
		"goroutines_created": int64(samples[1].Value.Uint64()),
		"gc_cycles":          int64(samples[2].Value.Uint64()),
	}
	counters["store"] = db.ProcessWork().Counters()
	return wire.EngineWork{
		Format:   engineWorkFormat,
		Counters: counters,
		Gauges: map[string]map[string]int64{
			"runtime": {"goroutines": int64(samples[0].Value.Uint64())},
		},
	}
}
