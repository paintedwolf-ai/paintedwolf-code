package assembly

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
)

func TestRenderPeerNotesDataGatedBySharedFindingsReach(t *testing.T) {
	notes := []inject.SiblingNote{
		{ID: 7, Agent: "worker-1", Summary: "auth token rotates", Ref: "src/auth.go", HasBody: true},
	}

	reachable := renderPeerNotesData(notes, true)
	if !strings.Contains(reachable, `SELECT * FROM shared_findings WHERE seq = 7`) {
		t.Fatalf("reachable reader missing shared_findings detail query: %q", reachable)
	}
	if strings.Contains(reachable, "read_findings") {
		t.Fatalf("reachable reader must not name retired read_findings: %q", reachable)
	}

	unreachable := renderPeerNotesData(notes, false)
	if strings.Contains(unreachable, "shared_findings") || strings.Contains(unreachable, "[detail:") {
		t.Fatalf("unreachable reader must omit detail pointer: %q", unreachable)
	}
	if !strings.Contains(unreachable, "auth token rotates") {
		t.Fatalf("unreachable reader should still receive peer summary: %q", unreachable)
	}
}
