package migrations

import sqlite3 "modernc.org/sqlite/lib"

// BoundedRetainedStorage requires a measured route with reviewed sorter inputs.
func (p Plan) BoundedRetainedStorage() bool {
	return p.retainedStoragePrepared && p.reviewedRetainedRoute()
}

func (p Plan) reviewedRetainedRoute() bool {
	const sourceID = "2026-10-16 14:45:20 555e07ef33f69a0957d24d8e555b702464a131d6f1607f4c3c1e4551e8e6ca76"
	if sqlite3.SQLITE_SOURCE_ID != sourceID || p.Target != (Baseline{Revision: 5, Shape: "7cffb725d223d38da77df5a8516478ed4c9c1fafb106ec90a273e4245962562c"}) {
		return false
	}
	if p.Source != manifestLayoutSource || p.CopyPlan() == nil || len(p.steps) != 1 {
		return false
	}
	// Manifest inserts maintain their indexes incrementally. Receipt index
	// rebuilds use the measured receipt tree. The evidence, file edit,
	// worker record, and source file request rewrites use their declared
	// write estimates. Briefing and publication indexes start empty.
	// Dropping live_model_outputs and replacing the version reclaim trigger
	// do not rewrite rows. Workflow manifest storage adds an empty table
	// and a constant-default column. Watch and checkout usage storage start empty.
	return p.steps[0].ID == "source-manifests-and-command-records" &&
		p.steps[0].Checksum == "f24eb11c9ca5d04fde26a4238321bf0f85a0f6e1274009d888a6d3273f3bd7f0"
}
