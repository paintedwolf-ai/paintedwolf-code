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

// A worker is sent one way to the detail of findings and to further ones: the
// findings tool when it has that, else the findings relation when it can read
// it, else none.
func TestPeerFindingsOfferOnlyReachableDetail(t *testing.T) {
	leg := inject.WorkerLegContext{
		LegID: "leg-1", RequiresIsolation: true, SiblingNotesMore: true, SiblingNotesAfter: 7,
		SiblingNotes: []inject.SiblingNote{{ID: 7, HasBody: true, Summary: "retained"}},
	}
	for name, tc := range map[string]struct {
		kind           recordrelations.Kind
		withheld       bool
		relation, tool bool
	}{
		"both":              {kind: recordrelations.CoordinationKind, tool: true},
		"findings relation": {kind: recordrelations.CoordinationKind, withheld: true, relation: true},
		"findings tool":     {kind: recordrelations.SessionKind, tool: true},
		"neither":           {kind: recordrelations.SessionKind, withheld: true},
	} {
		t.Run(name, func(t *testing.T) {
			reader := makeBoardScanReader(t, func(p *sandbox.ToolProfile) {
				p.Records = []recordrelations.Kind{tc.kind}
				if tc.withheld {
					p.DenyTools = append(p.DenyTools, "read_findings")
				}
			}, "", projectroot.RootRef{ID: "root", Label: "app", Variable: "app", Path: "/work/app"})
			block, err := inject.RenderWorkerLegInject(t.Context(), promptstest.InjectRenderer(t), reader, "sess", leg)
			testutil.FailErr(t, "render worker leg", err)
			if got := strings.Contains(block, string(recordrelations.SharedFindings)); got != tc.relation {
				t.Fatalf("relation offered=%v, want %v", got, tc.relation)
			}
			if got := strings.Contains(block, "read_findings"); got != tc.tool {
				t.Fatalf("tool offered=%v, want %v", got, tc.tool)
			}
		})
	}
}
