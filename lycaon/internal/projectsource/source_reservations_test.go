package projectsource

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSourcePathsSharedReadReservationAllowsConcurrentReadersAndBlocksWrites(t *testing.T) {
	parentRoot := t.TempDir()
	childRoot := filepath.Join(parentRoot, "sub")
	var paths SourcePaths

	relA, err := paths.ReserveSourceRead(parentRoot, "sub/shared.txt")
	testutil.FailErr(t, "first shared read", err)

	relB, err := paths.ReserveSourceRead(childRoot, "shared.txt")
	testutil.FailErr(t, "second shared read on overlapping path", err)

	if _, err := paths.ReserveSourcePath(parentRoot, "sub/shared.txt"); !errors.Is(err, ErrSourceBusy) {
		t.Fatalf("write while shared reads held = %v, want ErrSourceBusy", err)
	}

	relA()
	relB()

	relWrite, err := paths.ReserveSourcePath(parentRoot, "sub/shared.txt")
	testutil.FailErr(t, "write after shared reads released", err)
	defer relWrite()

	if _, err := paths.ReserveSourceRead(childRoot, "shared.txt"); !errors.Is(err, ErrSourceBusy) {
		t.Fatalf("shared read while write held = %v, want ErrSourceBusy", err)
	}
}
