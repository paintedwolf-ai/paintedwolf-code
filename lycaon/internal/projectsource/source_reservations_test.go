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

	for _, tc := range []struct {
		name       string
		firstFirst bool
	}{
		{name: "release_first_then_second", firstFirst: true},
		{name: "release_second_then_first", firstFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths SourcePaths

			relA, err := paths.ReserveSourceRead(parentRoot, "sub/shared.txt")
			testutil.FailErr(t, "first shared read", err)

			relB, err := paths.ReserveSourceRead(childRoot, "shared.txt")
			testutil.FailErr(t, "second shared read on overlapping path", err)

			if _, err := paths.ReserveSourcePath(parentRoot, "sub/shared.txt"); !errors.Is(err, ErrSourceBusy) {
				t.Fatalf("write while shared reads held = %v, want ErrSourceBusy", err)
			}

			first, second := relA, relB
			if !tc.firstFirst {
				first, second = relB, relA
			}

			first()
			if _, err := paths.ReserveSourcePath(parentRoot, "sub/shared.txt"); !errors.Is(err, ErrSourceBusy) {
				t.Fatalf("write while one shared read still held = %v, want ErrSourceBusy", err)
			}

			second()

			relWrite, err := paths.ReserveSourcePath(parentRoot, "sub/shared.txt")
			testutil.FailErr(t, "write after shared reads released", err)
			defer relWrite()

			if _, err := paths.ReserveSourceRead(childRoot, "shared.txt"); !errors.Is(err, ErrSourceBusy) {
				t.Fatalf("shared read while write held = %v, want ErrSourceBusy", err)
			}
		})
	}
}
