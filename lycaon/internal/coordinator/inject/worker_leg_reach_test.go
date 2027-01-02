package inject_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A worker that can read the findings relation is sent there for the detail of a
// finding and, with a strict cursor, for further ones. Another is sent nowhere.
func TestPeerFindingsOfferOnlyReachableDetail(t *testing.T) {
	leg := inject.WorkerLegContext{
		LegID: "leg-1", RequiresIsolation: true, SiblingNotesMore: true, SiblingNotesAfter: 7,
		SiblingNotes: []inject.SiblingNote{
			{ID: 6, HasBody: true, Summary: "first detail note"},
			{ID: 7, HasBody: false, Summary: "cursor boundary note"},
		},
	}
	for name, tc := range map[string]struct {
		kind     recordrelations.Kind
		relation bool
	}{
		"readable": {kind: recordrelations.CoordinationKind, relation: true},
		"withheld": {kind: recordrelations.SessionKind},
	} {
		t.Run(name, func(t *testing.T) {
			reader := makeBoardScanReader(t, func(p *sandbox.ToolProfile) {
				p.Records = []recordrelations.Kind{tc.kind}
			}, "", projectroot.RootRef{ID: "root", Label: "app", Variable: "app", Path: "/work/app"})
			block, err := inject.RenderWorkerLegInject(t.Context(), promptstest.InjectRenderer(t), reader, "sess", leg)
			testutil.FailErr(t, "render worker leg", err)
			if !strings.Contains(block, "Finding 6:") || !strings.Contains(block, "Finding 7:") {
				t.Fatalf("expected both sibling notes 6 and 7 in block:\n%s", block)
			}
			if got := strings.Contains(block, string(recordrelations.SharedFindings)); got != tc.relation {
				t.Fatalf("relation offered=%v, want %v:\n%s", got, tc.relation, block)
			}
			if got := strings.Contains(block, "WHERE seq > 7 ORDER BY seq"); got != tc.relation {
				t.Fatalf("relation strict continuation cursor (seq > 7) offered=%v, want %v:\n%s", got, tc.relation, block)
			}
			if strings.Contains(block, "WHERE seq >= 7") {
				t.Fatalf("relation continuation cursor must be strict (> 7), not inclusive (>= 7):\n%s", block)
			}
			if got := strings.Contains(block, "SELECT body FROM shared_findings WHERE seq = 1"); got != tc.relation {
				t.Fatalf("relation detail lookup offered=%v, want %v:\n%s", got, tc.relation, block)
			}
		})
	}
}
