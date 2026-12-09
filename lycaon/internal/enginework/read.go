// Package enginework reports the engine's counts of work it started, over the
// API and, when the profile opts in, as a snapshot file.
package enginework

import (
	"runtime/metrics"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workcount"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Format advances only when an existing name changes meaning or is removed;
// adding a name keeps it.
const Format = 1

var runtimeMetrics = []string{
	"/sched/goroutines:goroutines",
	"/sched/goroutines-created:goroutines",
	"/gc/cycles/total:gc-cycles",
}

// Read returns the current counts. Runtime and periodic loop counts are read
// now and do not advance Sequence; store statements and commits do.
func Read() wire.EngineWork {
	sequence := workcount.Sequence()
	samples := make([]metrics.Sample, len(runtimeMetrics))
	for i, name := range runtimeMetrics {
		samples[i].Name = name
	}
	metrics.Read(samples)
	counters := workcount.Snapshot()
	counters["runtime"] = map[string]int64{
		"goroutines_created": int64(samples[1].Value.Uint64()),
		"gc_cycles":          int64(samples[2].Value.Uint64()),
	}
	counters["store"] = db.ProcessWork().Counters()
	periods, peaks, statements := workcount.PeriodicGauges()
	return wire.EngineWork{
		Format:   Format,
		Sequence: sequence,
		Counters: counters,
		Gauges: map[string]map[string]int64{
			"runtime":                      {"goroutines": int64(samples[0].Value.Uint64())},
			"periodic_period_ms":           periods,
			"periodic_peak_instances":      peaks,
			"periodic_statements_per_wake": statements,
			"broker_capacity":              backgroundwork.Process().Capacity(),
			"declared_waits":               workcount.DeclaredWaits(),
		},
	}
}
