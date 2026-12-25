package resultrelations_test

import (
	"context"
	"maps"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/testutil"
)

// What a file marker follows says which files of a result somebody has to choose
// for, on the first plan after a start as on one published for a board.
func TestAFinishedResultSaysWhichFilesConflict(t *testing.T) {
	type outlook struct {
		refused  bool
		conflict string
	}
	h := newHost(t)
	clash := h.stage(t, "clash", nil, map[string]string{"main.go": "package main // clash\n", "own.go": "package own\n"})
	broken := h.stage(t, "broken", nil, map[string]string{"gone.go": "package gone\n\nfunc broken( {\n"})
	apart := h.stage(t, "apart", nil, map[string]string{"apart.go": "package apart\n"})
	write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main // project\n")

	var seen map[string]outlook
	waiting := false
	h.promotion.SetObserver(func(_ context.Context, _ string, plan overlayplan.Plan) {
		seen, waiting = map[string]outlook{}, false
		for _, entry := range plan.Entries {
			refused, conflicts, known := entry.Outlook()
			waiting = waiting || !known
			said := outlook{refused: refused}
			for _, path := range conflicts {
				said.conflict += path.RootID + "/" + path.Rel
			}
			seen[entry.JobID] = said
		}
	})
	for {
		testutil.FailErr(t, "announce", h.promotion.Announce(t.Context(), coordinator))
		if !waiting {
			break
		}
		<-h.republished
	}
	want := map[string]outlook{
		clash.task.ID:  {refused: true, conflict: "root-a/main.go"},
		broken.task.ID: {refused: true},
		apart.task.ID:  {},
	}
	if !maps.Equal(seen, want) {
		t.Fatalf("the open results stand as %+v, want %+v", seen, want)
	}
}
