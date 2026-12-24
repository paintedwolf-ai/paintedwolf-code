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

// A worker is offered the shared findings relation only when it can read it.
func TestPeerFindingsOfferOnlyReadableRelation(t *testing.T) {
	leg := inject.WorkerLegContext{
		LegID: "leg-1", LegTools: []string{"read"},
		SiblingNotes: []inject.SiblingNote{{ID: 7, Agent: "worker-1", Summary: "auth token rotates", Ref: "src/auth.go", HasBody: true}},
	}
	for kind, readable := range map[recordrelations.Kind]bool{
		recordrelations.CoordinationKind: true,
		recordrelations.SessionKind:      false,
	} {
		reader := makeBoardScanReader(t, func(p *sandbox.ToolProfile) {
			p.Records = []recordrelations.Kind{kind}
		}, "", projectroot.RootRef{ID: "root", Label: "app", Variable: "app", Path: "/work/app"})
		block, err := inject.RenderWorkerLegInject(t.Context(), promptstest.InjectRenderer(t), reader, "sess", leg)
		testutil.FailErr(t, "render worker leg", err)
		if !strings.Contains(block, leg.SiblingNotes[0].Summary) {
			t.Fatalf("%s: peer finding missing from %q", kind, block)
		}
		if got := strings.Contains(block, string(recordrelations.SharedFindings)); got != readable {
			t.Fatalf("%s: relation offered=%v, want %v", kind, got, readable)
		}
	}
}
