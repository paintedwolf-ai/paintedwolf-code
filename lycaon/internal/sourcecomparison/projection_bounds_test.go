package sourcecomparison

import (
	"errors"
	"math"
	"testing"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProjectionFrameRejectsOutOfRangeBounds(t *testing.T) {
	t.Parallel()

	doc, err := New(
		api.SourceComparisonSide{Content: "a\nb\nc\n"},
		api.SourceComparisonSide{Content: "a\nx\nc\n"},
		nil,
	)
	testutil.FailErr(t, "New", err)
	proj, err := doc.Project(t.Context(), "full", nil, nil)
	testutil.FailErr(t, "Project", err)

	// Negative: invalid offsets and limits must return pagedview.ErrRange before indexing.
	for _, tc := range []struct {
		name   string
		offset int64
		limit  int
	}{
		{"negative offset", -1, 1},
		{"zero limit", 0, 0},
		{"negative limit", 0, -5},
		{"limit past MaxRows", 0, pagedview.MaxRows + 1},
		{"offset past total", 100, 1},
		{"max int64 offset", math.MaxInt64, 1},
	} {
		if _, _, err := proj.Frame(t.Context(), tc.offset, tc.limit); !errors.Is(err, pagedview.ErrRange) {
			t.Fatalf("%s: err = %v, want pagedview.ErrRange", tc.name, err)
		}
	}

	// Positive control: valid offset/limit returns expected rows.
	rows, total, err := proj.Frame(t.Context(), 0, 10)
	testutil.FailErr(t, "valid Frame", err)
	if total == 0 || len(rows) == 0 || int64(len(rows)) != total {
		t.Fatalf("valid Frame: len=%d total=%d", len(rows), total)
	}
}
