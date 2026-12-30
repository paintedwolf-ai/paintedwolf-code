package migrations

import (
	"bytes"

	sqlite3 "modernc.org/sqlite/lib"
)

// BoundedRetainedStorage requires a measured route with reviewed sorter inputs.
func (p Plan) BoundedRetainedStorage() bool {
	return p.retainedStoragePrepared && p.reviewedRetainedRoute()
}

func (p Plan) reviewedRetainedRoute() bool {
	const sourceID = "2026-10-16 14:45:20 555e07ef33f69a0957d24d8e555b702464a131d6f1607f4c3c1e4551e8e6ca76"
	if sqlite3.SQLITE_SOURCE_ID != sourceID {
		return false
	}
	if p.CopyPlan() == nil || len(p.steps) != 1 {
		return false
	}
	// Manifest inserts maintain their indexes incrementally. Receipt index
	// rebuilds use the measured receipt tree. Every other part of the step
	// adds empty storage or bounds its rewrite with a declared write estimate,
	// which Plan.WriteBytes charges separately.
	step := p.steps[0]
	return step.ID == "source-manifests-and-command-records" &&
		step.From == p.Source &&
		step.To == p.Target &&
		bytes.Equal(step.Source, Revision5().Source)
}
