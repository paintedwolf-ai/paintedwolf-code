package sourceapi

import (
	"path/filepath"
	"testing"

	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerChangesKeepWhatTheListingAlreadyNamed(t *testing.T) {
	if got := appendLayeredWorkerDivergenceChanges(t.Context(), " ", "", nil); got != nil {
		t.Fatalf("no branch = %+v", got)
	}
	named := []wire.WorkerJobChangedFile{{RootID: "code", Path: "a.go", Op: "modify"}}
	if got := appendLayeredWorkerDivergenceChanges(t.Context(), filepath.Join(t.TempDir(), "unregistered"), "", named); len(got) != 1 {
		t.Fatalf("a branch with no engine changed the listing: %+v", got)
	}
}
