package prompts

import (
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A reader with command alone can orient exactly when it can read workers. A
// coordinator needs the coordination records for that, and a running worker
// keeps them whatever its profile or a rule says.
func TestCanOrientFollowsWorkersReach(t *testing.T) {
	session, coordination := recordrelations.SessionKind, recordrelations.CoordinationKind
	denied := map[recordrelations.Kind]bool{coordination: true}
	for name, tc := range map[string]struct {
		profile string
		records []recordrelations.Kind
		denied  map[recordrelations.Kind]bool
		want    bool
	}{
		"coordinator":                 {CoordinatorProfileID, []recordrelations.Kind{session, coordination}, nil, true},
		"coordinator without records": {CoordinatorProfileID, []recordrelations.Kind{session}, nil, false},
		"coordinator under a rule":    {CoordinatorProfileID, []recordrelations.Kind{session, coordination}, denied, false},
		"worker without records":      {"limited", []recordrelations.Kind{session}, nil, true},
		"worker under a rule":         {"limited", []recordrelations.Kind{session, coordination}, denied, true},
	} {
		t.Run(name, func(t *testing.T) {
			profile := sandbox.ToolProfile{ID: tc.profile, Tools: map[string]bool{"command": true}, Records: tc.records}
			reader, err := NewReader(
				HostFacts{Profiles: []sandbox.ToolProfile{profile}, RootCount: 1, DeniedRecordKinds: tc.denied},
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
