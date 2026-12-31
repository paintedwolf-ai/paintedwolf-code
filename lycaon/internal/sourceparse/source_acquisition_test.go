package sourceparse

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
)

// recordedView counts source access and can report an incomplete inventory.
type recordedView struct {
	workspace
	lists, reads int
	partial      bool
}

func (v *recordedView) Files(ctx context.Context, reads graph.Reads) ([]graph.File, error) {
	v.lists++
	files, err := v.workspace.Files(ctx, reads)
	if v.partial {
		return files, graph.ErrInventoryPartial
	}
	return files, err
}

func (v *recordedView) Read(ctx context.Context, f graph.File) ([]byte, error) {
	v.reads++
	return v.workspace.Read(ctx, f)
}

func TestScopedAcquisitionRejectsEveryUnboundReader(t *testing.T) {
	v := &recordedView{workspace: workspace{"one.py": "def f(): return 1\n"}}
	c := graph.NewCacheWithBudget(nil)
	defer c.Close()
	attached := 0
	s := graph.NewScopedSource(c, v, New(), nil, func(_ context.Context, id graph.Identity) (context.Context, error) {
		if id != v.Identity() {
			t.Fatalf("scope mismatch %v", id)
		}
		attached++
		return nil, graph.ErrRevoked
	})
	defer s.Close()
	ctx, parses := countParses(t.Context())
	_, all := s.Load(ctx, []string{"calls"})
	_, path := s.LoadPath(ctx, []string{"definitions"}, "one.py")
	_, prefix := s.LoadPrefix(ctx, []string{"calls"}, "one")
	for _, err := range []error{all, path, prefix} {
		if !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("unbound reader: %v", err)
		}
	}
	if attached != 3 || parses.Load() != 0 || v.reads != 0 || v.lists != 0 {
		t.Fatalf("acquisition escaped scope: attached=%d parses=%d reads=%d lists=%d", attached, parses.Load(), v.reads, v.lists)
	}
}

// A missing Go file can declare a conflicting package-level helper, so its
// calls stay unresolved. Python and JavaScript helpers are file-local.
func TestPartialInventoryResolvesOnlyFileLocalCalls(t *testing.T) {
	for _, tc := range []struct {
		path, source   string
		partialResolve int
	}{
		{"p.py", "def helper(): return 0\ndef f():\n    helper()\n    return helper()\n", 2},
		{"p.go", "package p\nfunc helper() int{return 0}\nfunc f()int{helper();return helper()}\n", 0},
		{"p.js", "function helper(){return 0}\nfunction f(){helper(); return helper()}\n", 2},
	} {
		for _, partial := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/partial=%t", tc.path, partial), func(t *testing.T) {
				want := 2
				if partial {
					want = tc.partialResolve
				}
				c := graph.NewCacheWithBudget(nil)
				defer c.Close()
				s := graph.NewSourceWithBudget(c, &recordedView{workspace: workspace{tc.path: tc.source}, partial: partial}, New(), nil)
				defer s.Close()
				got, err := s.Load(t.Context(), []string{"calls"})
				testutil.FailErr(t, "load calls", err)
				if len(got.Tables["calls"]) != want {
					t.Fatalf("resolved %d calls, want %d: %v", len(got.Tables["calls"]), want, got.Tables["calls"])
				}
				incomplete := false
				for _, row := range got.Tables["coverage"] {
					incomplete = incomplete || row[1] == "calls" && row[2] == int64(0)
				}
				if partial && !incomplete || !partial && incomplete {
					t.Fatalf("partial=%t but coverage is %v", partial, got.Tables["coverage"])
				}
			})
		}
	}
}
