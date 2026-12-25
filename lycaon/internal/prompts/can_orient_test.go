package prompts

import (
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A reader with command alone can orient exactly when it can read workers. A
// profile or a rule withholds them from a coordinator without workers. A
// coordinator with workers and a running worker read them either way.
func TestCanOrientFollowsWorkersReach(t *testing.T) {
	session, coordination := recordrelations.SessionKind, recordrelations.CoordinationKind
	denied := map[recordrelations.Kind]bool{coordination: true}
	started := map[string]string{"worker": "worker-chat"}
	for name, tc := range map[string]struct {
		profile string
		records []recordrelations.Kind
		denied  map[recordrelations.Kind]bool
		workers map[string]string
		want    bool
	}{
		"coordinator":                           {CoordinatorProfileID, []recordrelations.Kind{session, coordination}, nil, nil, true},
		"coordinator without records":           {CoordinatorProfileID, []recordrelations.Kind{session}, nil, nil, false},
		"coordinator under a rule":              {CoordinatorProfileID, []recordrelations.Kind{session, coordination}, denied, nil, false},
		"coordinator with workers under a rule": {CoordinatorProfileID, []recordrelations.Kind{session, coordination}, denied, started, true},
		"worker without records":                {"limited", []recordrelations.Kind{session}, nil, nil, true},
		"worker under a rule":                   {"limited", []recordrelations.Kind{session, coordination}, denied, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			profile := sandbox.ToolProfile{ID: tc.profile, Tools: map[string]bool{"command": true}, Records: tc.records}
			reader, err := NewReader(
				HostFacts{Profiles: []sandbox.ToolProfile{profile}, RootCount: 1, DeniedRecordKinds: tc.denied, RecordTopology: recordrelations.Topology{ChildWorkerSessions: tc.workers}},
				TurnProjection{ProfileID: tc.profile, Offered: []string{"command"}, Declared: true},
			)
			testutil.FailErr(t, "read the profile", err)
			got, _ := reader.Facts()["can_orient"].(bool)
			if got != tc.want || reader.CanReadRecordRelation(recordrelations.Workers) != tc.want {
				t.Fatalf("can_orient = %v, reads workers = %v, want %v", got, reader.CanReadRecordRelation(recordrelations.Workers), tc.want)
			}
		})
	}
}
