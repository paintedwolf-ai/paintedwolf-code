package detect

import (
	"bytes"
	"math"
	"strings"
	"testing"
	"unicode/utf8"
	"unsafe"

	"github.com/zricethezav/gitleaks/v8/config"
	"github.com/zricethezav/gitleaks/v8/detect/budget"
)

func TestPrefilterFoldAdmitsOnlyItsBackingStore(t *testing.T) {
	for _, unit := range []string{"", "a", "F", "ſ", "�", "\xff", "a\xffΣ\xc3", "\xfflast", "first\xff"} {
		for _, size := range []int{1, 31, 32, 33, 1023, 1024, 1025, 65536} {
			raw := strings.Repeat(unit, size)
			want := config.FoldKeyword(raw)
			limit := int64(len(want))
			changed := raw != want
			if !changed {
				limit = 0
			}
			var charged int64
			meter := budget.New(t.Context(), budget.Limits{
				MaxAllocationBytes: limit,
				MaxWork:            math.MaxInt64,
				Reserve:            func(n int64) error { charged += n; return nil },
			})
			folded := foldedPrefilterText(raw, meter)
			if !bytes.Equal(folded, []byte(want)) || cap(folded) != len(want) || charged != limit {
				t.Fatalf("folding %q × %d: bytes %d, capacity %d, charged %d, want %d bytes with %d charged", unit, size, len(folded), cap(folded), charged, len(want), limit)
			}
			if !changed && len(raw) != 0 && unsafe.SliceData(folded) != unsafe.StringData(raw) {
				t.Fatalf("folding canonical %q × %d copied the input", unit, size)
			}
			meter.Limits.MaxAllocationBytes = math.MaxInt64
			allocs := testing.AllocsPerRun(3, func() { _ = foldedPrefilterText(raw, meter) })
			if (!changed && allocs != 0) || (changed && allocs != 1) {
				t.Fatalf("fold of %q × %d changed=%v used %g buffers", unit, size, changed, allocs)
			}
			if changed {
				refusing := budget.New(t.Context(), budget.Limits{MaxAllocationBytes: limit - 1, MaxWork: math.MaxInt64})
				// Refusal should allocate only the meter's terminal error.
				got := foldRefusalAllocs(t, limit, func() { _ = foldedPrefilterText(raw, refusing) })
				want := foldRefusalAllocs(t, limit, func() { refusing.Allocate(limit) })
				if got != want {
					t.Fatalf("fold of %q × %d allocated before admission", unit, size)
				}
			}
		}
	}
}

func foldRefusalAllocs(t *testing.T, bytes int64, attempt func()) float64 {
	t.Helper()
	return testing.AllocsPerRun(3, func() {
		var err error
		func() {
			defer budget.Recover(&err)
			attempt()
		}()
		refused, ok := err.(*budget.Error)
		if !ok || refused.Resource != "allocation_bytes" || refused.Observed != bytes {
			t.Fatalf("request for %d normalized bytes: unexpected refusal %v", bytes, err)
		}
	})
}

func TestFoldWidthFitsSliceCapacity(t *testing.T) {
	for width := 1; width <= utf8.UTFMax; width++ {
		if got := addFoldWidth(math.MaxInt-width, width, nil); got != math.MaxInt {
			t.Fatalf("at slice capacity: got %d", got)
		}
		func() {
			var err error
			defer func() {
				refused, ok := err.(*budget.Error)
				if !ok || refused.Resource != "allocation_bytes" || refused.Maximum != int64(width-1) || refused.Observed != int64(width) {
					t.Fatalf("unexpected capacity overflow outcome %v", err)
				}
			}()
			defer budget.Recover(&err)
			addFoldWidth(math.MaxInt-width+1, width, nil)
		}()
	}
}
