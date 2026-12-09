package surface

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestTurnClassIsTheSurfaceDeclaration(t *testing.T) {
	catalog, err := surfacecatalog.Load()
	testutil.FailErr(t, "load coordinator surfaces", err)
	for _, id := range catalog.SurfaceIDs() {
		row, rowErr := catalog.Surface(id)
		testutil.FailErr(t, "surface", rowErr)
		got := TurnClass(id)
		if got != row.TurnClass {
			t.Fatalf("surface %q turn class %q, declared %q", id, got, row.TurnClass)
		}
		if id != surfacecatalog.NoFolderAllowlistID && !modelcall.ValidTurnClass(got) {
			t.Fatalf("surface %q has undeclared turn class %q", id, got)
		}
	}
	if got := TurnClass("not_a_surface"); got != "" {
		t.Fatalf("unknown surface turn class = %q, want none", got)
	}
}
