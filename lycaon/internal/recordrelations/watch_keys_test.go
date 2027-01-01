package recordrelations

import (
	"reflect"
	"slices"
	"testing"
)

// Siblings share their parent and may share their content. A finding may
// recur in two scans, and a round may have zero or many messages.
func TestWatchKeysIdentifySiblingRows(t *testing.T) {
	siblings := map[Name][]row{
		"worker_rounds": {
			WorkerRoundsRow{WorkerId: "w", Round: new(int64(1)), Seq: new(int64(1))},
			WorkerRoundsRow{WorkerId: "w", Round: new(int64(1)), Seq: new(int64(2))},
			WorkerRoundsRow{WorkerId: "w", Round: new(int64(2))},
			WorkerRoundsRow{WorkerId: "w", Round: new(int64(3))},
			WorkerRoundsRow{WorkerId: "other", Round: new(int64(1)), Seq: new(int64(1))},
		},
		"git_refs":           {GitRefsRow{Name: "1"}, GitRefsRow{Name: "2"}},
		"git_status":         {GitStatusRow{Path: "1"}, GitStatusRow{Path: "2"}},
		"observed_files":     {ObservedFilesRow{Path: "1"}, ObservedFilesRow{Path: "2"}},
		"source_changes":     {SourceChangesRow{Epoch: "1", Seq: 1}, SourceChangesRow{Epoch: "2", Seq: 1}, SourceChangesRow{Epoch: "1", Seq: 2}},
		"workers":            {WorkersRow{WorkerId: "1"}, WorkersRow{WorkerId: "2"}},
		"shared_findings":    {SharedFindingsRow{FindingId: "1"}, SharedFindingsRow{FindingId: "2"}},
		"review_runs":        {ReviewRunsRow{RunId: "1"}, ReviewRunsRow{RunId: "2"}},
		"review_assignments": {ReviewAssignmentsRow{AssignmentId: "1"}, ReviewAssignmentsRow{AssignmentId: "2"}},
		"scan_requests":      {ScanRequestsRow{RequestId: "1"}, ScanRequestsRow{RequestId: "2"}},
		"process_details":    {ProcessDetailsRow{Id: "1"}, ProcessDetailsRow{Id: "2"}},
		"scan_runs":          {ScanRunsRow{ScanId: "1"}, ScanRunsRow{ScanId: "2"}},
		"scan_findings":      {ScanFindingsRow{ScanId: "1", Fingerprint: "1"}, ScanFindingsRow{ScanId: "2", Fingerprint: "1"}, ScanFindingsRow{ScanId: "1", Fingerprint: "2"}},
		"scan_groups":        {ScanGroupsRow{GroupId: "1"}, ScanGroupsRow{GroupId: "2"}},
		"command_results":    {CommandResultsRow{RerunKey: "1"}, CommandResultsRow{RerunKey: "2"}},
		"endpoint_readiness": {
			EndpointReadinessRow{Target: "localhost:8000", Protocol: "http", Method: "GET", ProbeGeneration: "1"},
			EndpointReadinessRow{Target: "localhost:8000", Protocol: "http", Method: "HEAD", ProbeGeneration: "1"},
			EndpointReadinessRow{Target: "localhost:8000", Protocol: "http", Method: "GET", ProbeGeneration: "2"},
			EndpointReadinessRow{Target: "localhost:8001", Protocol: "http", Method: "GET", ProbeGeneration: "1"},
			EndpointReadinessRow{Target: "localhost:8000", Protocol: "tcp", ProbeGeneration: "1"},
		},
		"tasks":             {TasksRow{Id: "1"}, TasksRow{Id: "2"}},
		"requirements":      {RequirementsRow{Id: "1"}, RequirementsRow{Id: "2"}},
		"worker_details":    {WorkerDetailsRow{Id: "1"}, WorkerDetailsRow{Id: "2"}},
		"scan_details":      {ScanDetailsRow{Id: "1"}, ScanDetailsRow{Id: "2"}},
		"instructions":      {InstructionsRow{InstructionId: "1"}, InstructionsRow{InstructionId: "2"}},
		"notes":             {NotesRow{NoteId: "1"}, NotesRow{NoteId: "2"}},
		"decision_requests": {DecisionRequestsRow{RequestId: "1"}, DecisionRequestsRow{RequestId: "2"}},
	}
	for _, rel := range All() {
		if rel.Watch == nil {
			continue
		}
		for _, key := range rel.Watch.Keys {
			rows := siblings[rel.Name]
			if len(rows) < 2 {
				t.Errorf("need sibling rows for %s", rel.Name)
			}
			var seen [][]any
			for _, r := range rows {
				var values []any
				for _, column := range key.Columns {
					i := slices.Index(rel.Columns, column)
					if i < 0 {
						t.Fatalf("%s has no %s", rel.Name, column)
					}
					values = append(values, r.values()[i])
				}
				for _, prior := range seen {
					if reflect.DeepEqual(prior, values) {
						t.Errorf("%s siblings share %v = %v", rel.Name, key.Columns, values)
					}
				}
				seen = append(seen, values)
			}
		}
	}
}
