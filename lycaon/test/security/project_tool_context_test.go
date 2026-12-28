package security

import (
	"testing"

	"github.com/lycaon/lycaon/test/wiring"
)

func TestProjectToolContextForProjectDisambiguatesSharedRoot(t *testing.T) {
	t.Parallel()
	sharedDir := t.TempDir()
	h := wiring.BuildForTest(t)
	h.Start(t)

	first := CreateProjectHTTP(t, h.Server, sharedDir)
	second := CreateProjectHTTP(t, h.Server, sharedDir)
	if first.ID == "" || second.ID == "" || first.ID == second.ID {
		t.Fatalf("expected two distinct projects sharing %s, got first=%q second=%q", sharedDir, first.ID, second.ID)
	}

	gotSecond := ProjectToolContextForProject(t, h, second.ID, sharedDir, "sess-2", "coordinator")
	if gotSecond.Identity.ProjectID != second.ID {
		t.Fatalf("second ProjectToolContextForProject bound project %q, want %q (first=%q)",
			gotSecond.Identity.ProjectID, second.ID, first.ID)
	}
	if gotSecond.Identity.SessionID != "sess-2" || gotSecond.Source.ActiveRootID == "" {
		t.Fatalf("second ToolContext = %+v, want session sess-2 and non-empty active root", gotSecond)
	}

	gotFirst := ProjectToolContextForProject(t, h, first.ID, sharedDir, "sess-1", "coordinator")
	if gotFirst.Identity.ProjectID != first.ID {
		t.Fatalf("first ProjectToolContextForProject bound project %q, want %q",
			gotFirst.Identity.ProjectID, first.ID)
	}
	if gotFirst.Source.ActiveRootID == "" || gotFirst.Source.ActiveRootID == gotSecond.Source.ActiveRootID {
		t.Fatalf("expected distinct active root IDs for distinct projects, got first=%q second=%q",
			gotFirst.Source.ActiveRootID, gotSecond.Source.ActiveRootID)
	}
}
