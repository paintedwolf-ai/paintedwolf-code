package sourcecomparison

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every display mode lays out rows exactly as its declared entry says.
func TestEveryDisplayModeFollowsItsDeclaredLayout(t *testing.T) {
	before := strings.Repeat("same\n", 40) + "old\n" + strings.Repeat("same\n", 40)
	after := strings.Repeat("same\n", 40) + "new\n" + strings.Repeat("same\n", 40)
	d, err := New(api.SourceComparisonSide{Path: "a.txt", Content: before}, api.SourceComparisonSide{Path: "a.txt", Content: after}, nil)
	testutil.FailErr(t, "prepare comparison", err)
	for _, mode := range api.AllSourceComparisonDisplayModeValues() {
		spec, ok := displayModes[mode]
		if !ok {
			t.Fatalf("display mode %s has no declared layout", mode)
		}
		var gaps, peers, inserts, deletes int
		for _, row := range frameForTest(t, d, 0, 200, mode).Rows {
			switch row.Kind {
			case api.SourceReaderRowKindGap:
				gaps++
			case api.SourceReaderRowKindInsert:
				inserts++
			case api.SourceReaderRowKindDelete:
				deletes++
			case api.SourceReaderRowKindEqual:
				// Equal rows contribute to none of the difference counts.
			}
			if row.Peer != nil {
				peers++
			}
			if spec.Side == api.SourceComparisonLineSideBefore && row.Kind != api.SourceReaderRowKindGap && row.BeforeLine == 0 ||
				spec.Side == api.SourceComparisonLineSideAfter && row.Kind != api.SourceReaderRowKindGap && row.AfterLine == 0 {
				t.Errorf("%s shows a row without a %s line: %+v", mode, spec.Side, row)
			}
		}
		if (gaps > 0) != spec.Folds {
			t.Errorf("%s folded %d runs, declared folds %v", mode, gaps, spec.Folds)
		}
		if (peers > 0) != spec.Paired {
			t.Errorf("%s paired %d rows, declared paired %v", mode, peers, spec.Paired)
		}
		if spec.Paired && inserts > 0 {
			t.Errorf("%s shows paired insertions on their own rows", mode)
		}
		if spec.Side == "" && !spec.Paired && (inserts != 1 || deletes != 1) {
			t.Errorf("%s shows %d insertions and %d deletions, want both sides", mode, inserts, deletes)
		}
	}
}
