package hoststate_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// A worker's prompt offers a session record exactly where its turn runs the
// query, with and without a review in its hands.
func TestWorkersAreOfferedTheRecordsTheirTurnCanRead(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	overlays, err := hoststate.DiscoverPackOverlays(t.Context())
	contractcheck.FailErr(t, "discover pack overlays", err)
	stock := overlays[0]
	offered := map[bool]int{}
	for _, agent := range stock.WorkerAgents {
		for _, mode := range api.AllSessionModeValues() {
			for _, held := range []bool{false, true} {
				auth, err := hoststate.FreezeWorkerAuthority(t.Context(), hoststate.WorkerState{
					Overlay: stock, AgentID: agent.ID, ToolProfile: agent.ToolProfile, Posture: api.SessionPostureBuild,
					ParentSessionMode: mode, RootCount: 1, HasGit: true, HasAnyGitRoot: true, WebSearch: true, HoldsReview: held,
				})
				contractcheck.FailErr(t, "freeze "+agent.ID, err)
				for _, rel := range recordrelations.All() {
					if rel.Database != recordrelations.RecordsDatabase || !recordrelations.IsQueryTable(string(rel.Name)) {
						continue
					}
					where := map[string]string{}
					if rel.Evidence.Carried() {
						for _, column := range rel.Evidence.Identity {
							where[column] = "1"
						}
					}
					for _, required := range rel.Requires {
						where[required.Column] = "1"
					}
					said := auth.Reader.CanQueryTable(string(rel.Name))
					runs := auth.Reach.ProgramInvocation(t.Context(), "sqlite3", "-readonly", `"$db/`+recordrelations.RecordsName+`"`, schema.RecordRead(rel.Name, where))
					if said != runs {
						t.Errorf("%s, parent %s, holds a review %t: %s is offered %t and runs %t", agent.ID, mode, held, rel.Name, said, runs)
					}
					if said && rel.Name == recordrelations.ReviewSubjects {
						offered[held]++
					}
				}
			}
		}
	}
	if offered[true] == 0 || offered[false] > 0 {
		t.Errorf("review_subjects is offered to %d workers that hold a review and %d that hold none", offered[true], offered[false])
	}
}
