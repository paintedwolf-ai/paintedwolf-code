package recall_test

import (
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func (tr *transcript) say(t *testing.T, sessionID string, msg api.Message, at ...api.NavigationTarget) string {
	t.Helper()
	msg.ID, msg.SourceContext = uuid.NewString(), &api.SourceContext{Locations: at}
	testutil.FailErr(t, "append message", tr.st.Transcript.AppendMessages(t.Context(), sessionID, msg))
	return msg.ID
}

// A shown record gives back the locations it was observed at: not those of a
// later message about the same file, not those of files it does not show, and
// none in a folder that the reader does not see.
func TestShownRecordsKeepTheirSourceLocations(t *testing.T) {
	at := func(root, path string) api.NavigationTarget {
		return api.NavigationTarget{ProjectID: projectID, RootID: root, Path: path, EntryKind: api.NavigationEntryKindFile}
	}
	observed, later, other, hidden := at("root-a", "notes.txt"), at("root-b", "notes.txt"), at("root-a", "other.go"), at("hidden", "notes.txt")
	for _, session := range []string{coordinatorSession, workerSession} {
		t.Run(session, func(t *testing.T) {
			tr := newTranscript(t)
			handle, patched, err := tr.st.Evidence.CommitEvidenceToolOutput(t.Context(), session, tr.dataDir, "read", map[string]any{"path": "notes.txt"}, evidence.ToolOutput{Body: "alpha"}, "", nil)
			testutil.FailErr(t, "record a read", err)
			tr.say(t, session, api.Message{
				Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted,
				Content: patched, EvidenceHandles: []string{handle},
				ToolResult: &api.ToolResult{Tool: "read", ToolCallID: uuid.NewString(), Content: patched, Outcome: api.ToolResultOutcomeCompleted},
			}, observed, other, hidden)
			reply := tr.say(t, session, api.Message{Role: api.MessageRoleAssistant, Content: "See notes.txt."}, later, other)

			var recordedIn string
			testutil.FailErr(t, "read the folder of the record", tr.db.QueryRowContext(t.Context(), `SELECT root_id FROM evidence_records WHERE session_id = ? AND handle = ?`, session, handle).Scan(&recordedIn))
			top := coordinator()
			top.VisibleRoots = map[string]bool{recordedIn: true, "root-a": true, "root-b": true}
			line := evidence.ShownRecord{Relation: string(recordrelations.ObservationLines), Identity: []string{session, handle, "1"}, Text: "alpha"}
			said := evidence.ShownRecord{Relation: string(recordrelations.Messages), Identity: []string{reply}, Text: "See notes.txt."}
			for name, tc := range map[string]struct {
				rows []evidence.ShownRecord
				want []api.NavigationTarget
			}{
				"lines":            {[]evidence.ShownRecord{line, line}, []api.NavigationTarget{observed}},
				"message":          {[]evidence.ShownRecord{said}, []api.NavigationTarget{later}},
				"both":             {[]evidence.ShownRecord{line, said}, []api.NavigationTarget{observed, later}},
				"another relation": {[]evidence.ShownRecord{{Relation: string(recordrelations.ScanFindings), Identity: []string{reply, "1"}, Text: "notes.txt"}}, nil},
			} {
				got, err := tr.svc.SourcesShown(t.Context(), recall.RelationCaller{ProjectID: projectID, Topology: top}, tc.rows)
				testutil.FailErr(t, name, err)
				if !slices.Equal(got.Locations, tc.want) {
					t.Errorf("%s: locations = %+v, want %+v", name, got.Locations, tc.want)
				}
			}
		})
	}
}
