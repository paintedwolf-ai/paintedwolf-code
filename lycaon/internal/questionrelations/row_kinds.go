package questionrelations

import (
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// rowKind is one value of a question relation's kind column.
type rowKind struct {
	name string
	// permission is the record kind that shows these rows.
	permission recordrelations.Kind
	// coordinatorOnly rows describe the whole session, so a worker has none.
	coordinatorOnly bool
}

var taskKinds = []rowKind{
	{name: "worker", permission: recordrelations.CoordinationKind},
	{name: "scan", permission: recordrelations.SessionKind},
	{name: progress.VerificationTask, permission: recordrelations.SessionKind},
}

var requirementKinds = []rowKind{
	{name: "workers_idle", permission: recordrelations.CoordinationKind, coordinatorOnly: true},
	{name: "scans_settled", permission: recordrelations.SessionKind},
	{name: "user_input", permission: recordrelations.CoordinationKind, coordinatorOnly: true},
	{name: "decision", permission: recordrelations.CoordinationKind},
	{name: "promotion", permission: recordrelations.CoordinationKind, coordinatorOnly: true},
	{name: planRequirement, permission: recordrelations.SessionKind, coordinatorOnly: true},
	{name: planItemRequirement, permission: recordrelations.SessionKind, coordinatorOnly: true},
	{name: checkRequirement, permission: recordrelations.SessionKind, coordinatorOnly: true},
}

var eventKinds = func() []rowKind {
	specs := questionledgers.EventKindSpecs()
	out := make([]rowKind, 0, len(specs))
	for _, name := range slices.Sorted(maps.Keys(specs)) {
		out = append(out, rowKind{name: name, permission: recordrelations.Kind(specs[name].PermissionKind)})
	}
	return out
}()

// wantedKinds returns the row kinds that filter leaves and the reader may see,
// and a gap for each record kind that withholds others. A filter that names no
// kind leaves none, like any value the column never holds.
func (rc ReaderContext) wantedKinds(kinds []rowKind, filter string) (map[string]bool, []recordrelations.Incomplete) {
	shown := map[string]bool{}
	var gaps []recordrelations.Incomplete
	for _, kind := range kinds {
		if (filter != "" && kind.name != filter) || (kind.coordinatorOnly && rc.isWorker()) {
			continue
		}
		if rc.Reach.AllowedKind(kind.permission) {
			shown[kind.name] = true
			continue
		}
		gap := recordrelations.Incomplete{Reason: recordrelations.ReasonWithheldKind, Subject: string(kind.permission), Count: 1}
		if !slices.Contains(gaps, gap) {
			gaps = append(gaps, gap)
		}
	}
	return shown, gaps
}

// gapsOfRead leaves out what is withheld when the read asked for one row by ID
// and has it.
func gapsOfRead(withheld, unreadable []recordrelations.Incomplete, idFilter string, rows int) []recordrelations.Incomplete {
	if idFilter != "" && rows > 0 {
		withheld = nil
	}
	return append(withheld, unreadable...)
}

func unreadableRecord(id string) recordrelations.Incomplete {
	return recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadable, Subject: id, Count: 1}
}
