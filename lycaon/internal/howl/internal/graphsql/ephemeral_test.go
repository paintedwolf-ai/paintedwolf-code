package graphsql

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/evidence"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

type ephemeralTestView struct {
	id     graph.Identity
	files  map[string]graph.File
	bodies map[string]string
	baseFn func(context.Context) (graph.View, error)
}

func newEphemeralTestView(snapID, src string) *ephemeralTestView {
	file := graph.File{
		Path:   "a.py",
		Lang:   "python",
		Size:   int64(len(src)),
		Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(src))),
	}
	return &ephemeralTestView{
		id:     graph.Identity{RootID: "root", SnapshotID: snapID, Label: "Draft", Visibility: "session"},
		files:  map[string]graph.File{"a.py": file},
		bodies: map[string]string{"a.py": src},
	}
}

func (v *ephemeralTestView) Identity() graph.Identity { return v.id }
func (v *ephemeralTestView) Files(context.Context, graph.Reads) ([]graph.File, error) {
	return []graph.File{v.files["a.py"]}, nil
}
func (v *ephemeralTestView) Read(_ context.Context, f graph.File) ([]byte, error) {
	return []byte(v.bodies[f.Path]), nil
}
func (v *ephemeralTestView) Validate(context.Context) error { return nil }
func (v *ephemeralTestView) PythonPackageMarker(context.Context, string) (graph.PackageMarker, error) {
	return graph.PackageMarkerAbsent, nil
}
func (v *ephemeralTestView) Base(ctx context.Context, _ graph.Reads) (graph.View, error) {
	return v.baseFn(ctx)
}

type ephemeralTestParser struct{}

func (ephemeralTestParser) Version() string { return "ephemeral-test-v1" }
func (ephemeralTestParser) Parse(_ context.Context, _ graph.File, b []byte) (graph.Syntax, error) {
	end := max(len(b), 1)
	return graph.Syntax{
		Nodes: []graph.Node{
			{Kind: "module", Line: 1, Column: 1, Start: 0, End: end, Parent: -1},
			{Kind: "function_definition", Line: 1, Column: 1, Start: 0, End: end, Parent: 0},
		},
		Declarations: []graph.Declaration{
			{Kind: "function", Name: "f", Start: 0, End: end},
		},
	}, nil
}

type sourceWithBudget struct {
	*graph.Source
	bytes int64
}

func (s *sourceWithBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	s.bytes += n
	released := false
	return func() {
		if !released {
			released = true
			s.bytes -= n
		}
	}, nil
}
func (s *sourceWithBudget) charged() int64 { return s.bytes }
func (s *sourceWithBudget) loaded() int    { return 0 }

func TestFailedHistoryReadIsNotReusedByNextStatement(t *testing.T) {
	live := newEphemeralTestView("live-snap", "def f(): return 2\n")
	base := newEphemeralTestView("base-snap", "def f(): return 1\n")
	attempt := 0
	live.baseFn = func(context.Context) (graph.View, error) {
		attempt++
		if attempt == 1 {
			return nil, errors.New("simulated history read failure")
		}
		return base, nil
	}

	cache := graph.NewCacheWithBudget(nil)
	t.Cleanup(func() { _ = cache.Close() })
	src := graph.NewSourceWithBudget(cache, live, ephemeralTestParser{}, nil)
	t.Cleanup(func() { _ = src.Close() })

	boundSrc := &sourceWithBudget{Source: src}
	m, conn := setup(t, boundSrc)

	queryChanges := func() ([]string, []string) {
		t.Helper()
		m.Begin(t.Context())
		defer m.End()
		if _, err := m.Load(t.Context(), "main", []string{"changes", "diagnostics"}, evidence.Scope{}); err != nil {
			t.Fatalf("Load(changes, diagnostics): %v", err)
		}
		rows, err := conn.QueryContext(t.Context(), `SELECT kind, name FROM changes`)
		if err != nil {
			t.Fatalf("query changes: %v", err)
		}
		defer func() { _ = rows.Close() }()
		var changes []string
		for rows.Next() {
			var kind, name string
			if err := rows.Scan(&kind, &name); err != nil {
				t.Fatalf("scan changes: %v", err)
			}
			changes = append(changes, kind+":"+name)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows changes: %v", err)
		}
		drows, err := conn.QueryContext(t.Context(), `SELECT DISTINCT reason FROM diagnostics WHERE stage = 'comparison'`)
		if err != nil {
			t.Fatalf("query diagnostics: %v", err)
		}
		defer func() { _ = drows.Close() }()
		var reasons []string
		for drows.Next() {
			var reason string
			if err := drows.Scan(&reason); err != nil {
				t.Fatalf("scan diagnostics: %v", err)
			}
			reasons = append(reasons, reason)
		}
		if err := drows.Err(); err != nil {
			t.Fatalf("rows diagnostics: %v", err)
		}
		slices.Sort(reasons)
		return changes, reasons
	}

	// Statement 1: history read fails -> empty changes + history_read_failed diagnostic.
	firstChanges, firstReasons := queryChanges()
	if len(firstChanges) != 0 || !slices.Equal(firstReasons, []string{"history_read_failed"}) {
		t.Fatalf("statement 1 = changes:%v reasons:%v, want empty + [history_read_failed]", firstChanges, firstReasons)
	}
	if boundSrc.charged() != 0 {
		t.Fatalf("ephemeral snapshot remained charged after End(): %d bytes", boundSrc.charged())
	}

	// Statement 2: same query in the same SQL session must not reuse the failed snapshot.
	secondChanges, secondReasons := queryChanges()
	if !slices.Equal(secondChanges, []string{"modified:a.f"}) {
		t.Fatalf("statement 2 changes = %v (reasons=%v), want [modified:a.f]", secondChanges, secondReasons)
	}
	if attempt != 2 {
		t.Fatalf("Base attempts = %d, want 2", attempt)
	}
}
