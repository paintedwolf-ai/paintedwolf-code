package repomap

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// Hold every host inside its child parse. No child should need another
// shared slot or source copy. Revoke one visitor while all peers are live.
func TestHostReservationIncludesSynchronousChild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var children, visits atomic.Int32
		entry := *grammars.DetectLanguageByName("html")
		ctx := WithAnalysisScope(tsparse.WithParseObserver(t.Context(), func(lang *gotreesitter.Language, _ []byte) {
			if lang != entry.Language() {
				children.Add(1)
				<-release
			}
		}), "v1")
		first, cancel := context.WithCancel(ctx)
		defer cancel()
		total := 0
		var results [maxAnalysisFiles]error
		for i := range results {
			input := []byte(strings.Repeat(" ", i) + "<script>function render(){ dispatch() }</script>")
			total += len(input)
			reader := ctx
			if i == 0 {
				reader = first
			}
			go func() {
				results[i] = BorrowFacts(reader, entry, input, NavigationFacts, func(_ *gotreesitter.Tree, f TreeFacts) error {
					visits.Add(1)
					for _, c := range f.Calls {
						if c.Name == "dispatch" && string(input[c.StartByte:c.StartByte+len(c.Name)]) == c.Name {
							return nil
						}
					}
					return errors.New("lost mapped call")
				})
			}()
		}
		synctest.Wait()
		g := ctx.Value(analysisKey{}).(*analysisScope)
		if g.bytes != total || g.active != maxAnalysisFiles || children.Load() != maxAnalysisFiles {
			t.Errorf("held %d bytes (want %d), %d hosts, %d children", g.bytes, total, g.active, children.Load())
		}
		cancel()
		synctest.Wait()
		close(release)
		synctest.Wait()
		if !errors.Is(results[0], context.Canceled) || visits.Load() != maxAnalysisFiles-1 {
			t.Errorf("canceled borrower returned %v, visits=%d", results[0], visits.Load())
		}
		for _, err := range results[1:] {
			testutil.FailErr(t, "independent host", err)
		}
		// The canceled child never transfers ownership from tsparse.
		requireDrained(t, ctx, maxAnalysisFiles*2-1)
	})
}

func TestStructuralBudgetDoesNotHideLateScript(t *testing.T) {
	for _, n := range []int{maxStructuralUnits - 1, maxStructuralUnits, maxStructuralUnits + 1} {
		src := []byte(strings.Repeat("<div>\nbody\n</div>\n", n) + "<script>late()</script>")
		out := TagsFromBytes(t.Context(), "example.html", src)
		if n > maxStructuralUnits {
			if out.Failure == nil || !out.Failure.Incomplete() || out.Failure.ResourceLimit != maxStructuralUnits || len(out.Calls)+len(out.Units) != 0 {
				t.Fatalf("overflow reported a successful or partial capture: %v", out.Failure)
			}
			continue
		}
		if out.Failure != nil || len(out.Units) != n || len(out.Calls) != 1 || out.Calls[0].Name != "late" || out.Calls[0].Line != n*3+1 {
			t.Fatalf("failed boundary %d: units=%d calls=%v failure=%v", n, len(out.Units), out.Calls, out.Failure)
		}
	}
}
