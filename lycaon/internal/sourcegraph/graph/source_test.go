package graph

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

func TestMetadataAndInventoryDemand(t *testing.T) {
	c, p := NewCacheWithBudget(nil), &countedParser{}
	l := fixture(map[string]string{"a.py": "# no declarations"})
	s := NewSourceWithBudget(c, l, p, c.memory.external)
	for _, rel := range []string{"snapshot", "capabilities", "files"} {
		out, err := s.Load(t.Context(), []string{rel})
		if err != nil || len(out.Tables[rel]) == 0 || l.reads.Load() != 0 || p.calls.Load() != 0 {
			t.Fatalf("unexpected %s work: %v", rel, err)
		}
	}
	for range 2 {
		out, err := s.Load(t.Context(), []string{"calls"})
		if err != nil || len(out.Tables["calls"]) != 0 || l.reads.Load() != 1 || p.calls.Load() != 1 {
			t.Fatalf("unexpected call work: %v", err)
		}
	}
	l.revoked.Store(true)
	if _, err := s.Load(t.Context(), []string{"calls"}); !errors.Is(err, ErrRevoked) {
		t.Fatalf("revocation missed: %v", err)
	}
	s.Close()
	_ = c.Close()
	if c.Stats().Bytes != 0 {
		t.Fatalf("leak: %+v", c.Stats())
	}
}

type lowBudget struct{}

func (lowBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	if n > 1<<14 {
		return nil, ErrLimit
	}
	return func() {}, nil
}

func TestIncompleteInventoryAndResourceDenialRemainExplicit(t *testing.T) {
	l := fixture(map[string]string{"a.py": "# no declarations"})
	l.incomplete = true
	s := NewSourceWithBudget(NewCacheWithBudget(lowBudget{}), l, &countedParser{}, lowBudget{})
	defer s.Close()
	r, err := s.Load(t.Context(), []string{"calls"})
	if err != nil {
		t.Fatalf("partial evidence: %v", err)
	}
	gaps := map[string]bool{}
	for _, row := range r.Tables["coverage"] {
		if row[1] == "calls" && row[2] == int64(0) {
			gaps[row[0].(string)] = true
		}
	}
	if !gaps[""] || !gaps["a.py"] || l.reads.Load() != 0 {
		t.Fatalf("expected root and path gaps before reading: %v", gaps)
	}
}

func TestMixedRepeatedLoadsKeepOneSyntaxLease(t *testing.T) {
	v := fixture(map[string]string{"a.py": "# stable"})
	p, c := &countedParser{}, NewCacheWithBudget(nil)
	s := NewSourceWithBudget(c, v, p, c.memory.external)
	var previous Stats
	for trial := range 4 {
		for _, tables := range [][]string{{"calls"}, {"edges", "nodes"}, {"files", "definitions"}, {"calls", "refs"}, {"changes", "coverage"}} {
			r, err := s.Load(t.Context(), tables)
			if err != nil {
				t.Fatalf("load %v: %v", tables, err)
			}
			for _, name := range tables {
				if _, ok := r.Tables[name]; !ok {
					t.Errorf("missing %s", name)
				}
			}
		}
		after := c.Stats()
		if trial > 0 && (after.Bytes != previous.Bytes || after.HighWater != previous.HighWater) {
			t.Fatalf("held bytes accumulated: before %+v after %+v", previous, after)
		}
		previous = after
	}
	if p.calls.Load() != 1 || v.reads.Load() != 1 {
		t.Fatalf("repeated work: %+v", previous)
	}
	s.Close()
	_ = c.Close()
	if c.Stats().Bytes != 0 {
		t.Fatal("unit remained pinned")
	}
}

type limitedLease struct {
	*lease
	opened []string
}

func (l *limitedLease) Files(_ context.Context, _ Reads) ([]File, error) {
	return nil, errors.New("unexpected full enumeration")
}
func (l *limitedLease) Lists(string) bool { return true }
func (l *limitedLease) FilesAt(ctx context.Context, reads Reads, paths ...string) ([]File, error) {
	l.opened = append(l.opened, paths...)
	files, err := l.lease.Files(ctx, reads)
	return SelectFiles(files, paths), err
}
func TestPathDemandPreservesPinnedScope(t *testing.T) {
	v := &limitedLease{lease: fixture(map[string]string{"a.py": "one", "b.py": "two"})}
	c, p := NewCacheWithBudget(nil), &countedParser{}
	src := NewSourceWithBudget(c, v, p, c.memory.external)
	asked := []string{"a.py", "missing.py", "a.py", "b.py"}
	for _, name := range asked {
		out, err := src.LoadPath(t.Context(), []string{"nodes", "files", "definitions"}, name)
		if err != nil || out.ID != v.id.SnapshotID {
			t.Fatalf("path scan: %v", err)
		}
		for _, row := range out.Tables["nodes"] {
			if row[3] != name {
				t.Fatalf("leaked path %v", row)
			}
		}
	}
	if p.calls.Load() != 2 || v.reads.Load() != 2 || !slices.Equal(v.opened, asked) {
		t.Fatalf("speculative work: reads=%d, paths=%v", v.reads.Load(), v.opened)
	}
	if _, err := src.LoadPath(t.Context(), []string{"calls"}, "a.py"); err == nil {
		t.Fatal("cross-file query accepted a path-only universe")
	}
	v.revoked.Store(true)
	if _, err := src.LoadPath(t.Context(), []string{"nodes"}, "a.py"); !errors.Is(err, ErrRevoked) {
		t.Fatal("served after revocation")
	}
	src.Close()
	c.Close()
	if c.Stats().Bytes != 0 {
		t.Fatal("subset charges survived close")
	}
}

func TestContentDigestTracksOnlyCommittedInputs(t *testing.T) {
	v := fixture(map[string]string{"a.py": "first", "other.py": "second"})
	c := NewCacheWithBudget(nil)
	defer c.Close()
	p := &countedParser{}
	capture := func() [3]string {
		src := NewSourceWithBudget(c, v, p, c.memory.external)
		defer src.Close()
		meta, err := src.Load(t.Context(), []string{"snapshot"})
		if err != nil {
			t.Fatalf("metadata: %v", err)
		}
		path, err := src.LoadPath(t.Context(), []string{"definitions"}, "a.py")
		if err != nil {
			t.Fatalf("path: %v", err)
		}
		broad, err := src.Load(t.Context(), []string{"definitions"})
		if err != nil {
			t.Fatalf("broad: %v", err)
		}
		repeated, err := src.Load(t.Context(), []string{"snapshot"})
		if err != nil || repeated.ContentDigest != meta.ContentDigest || meta.ContentDigest == "" || path.ContentDigest == "" || broad.ContentDigest == "" {
			t.Fatalf("order or empty digest: %v", err)
		}
		return [3]string{meta.ContentDigest, path.ContentDigest, broad.ContentDigest}
	}
	first := capture()
	v.id.SnapshotID = "another"
	if next := capture(); next != first {
		t.Fatal("invocation identity entered the source digest")
	}
	v.data["other.py"] = "change"
	if next := capture(); next[0] != first[0] || next[1] != first[1] || next[2] == first[2] {
		t.Fatal("unrelated file changed a scoped digest or escaped full digest")
	}
	v.data["a.py"] = "other"
	if next := capture(); next[1] == first[1] {
		t.Fatal("same-length edit escaped digest")
	}
	v.data["a.py"] = "first"
	v.data["other.py"] = "second"
	v.incomplete = true
	if next := capture(); next[1] == first[1] || next[2] == first[2] {
		t.Fatal("partial inventory escaped digest")
	}
	v.incomplete = false
	v.id.Visibility = "worker"
	for i, digest := range capture() {
		if digest == first[i] {
			t.Fatalf("authority escaped digest %d", i)
		}
	}
}

func TestApprovalRejectsPriorBindingsButSharesSyntax(t *testing.T) {
	c, p := NewCacheWithBudget(nil), &countedParser{}
	defer c.Close()
	v := fixture(map[string]string{"module.py": "# unchanged"})
	for range 2 {
		s := NewSourceWithBudget(c, v, p, c.memory.external)
		snap, err := s.Load(t.Context(), []string{"calls"})
		if err != nil {
			t.Fatalf("load graph for approval: %v", err)
		}
		old := fingerprint("approved-inputs/v1", strconv.Itoa(relation.SchemaVersion), v.id.RootID, v.id.Visibility, v.id.Label, p.Version(), s.inventoryDigest, "live")
		if snap.ContentDigest == old || snap.ContentDigest == "" || s.version != p.Version() || p.calls.Load() != 1 {
			t.Fatalf("stale approval or extra parse: %q, %d parses", snap.ContentDigest, p.calls.Load())
		}
		if err := s.Close(); err != nil {
			t.Fatalf("close graph: %v", err)
		}
	}
}

// A prefix demand answers from matching files only, each prefix afresh,
// and a demand that needs the whole inventory is answered unscoped.
func TestPrefixDemandAnalyzesOnlyMatchingFiles(t *testing.T) {
	v := &cappedPrefixLease{cappedPathLease: &cappedPathLease{lease: fixture(map[string]string{"a/x.py": "one", "b/y.py": "two"})}}
	c, p := NewCacheWithBudget(nil), &countedParser{}
	src := NewSourceWithBudget(c, v, p, c.memory.external)
	paths := func(tables []string, prefix string) map[string]bool {
		t.Helper()
		out, err := src.LoadPrefix(t.Context(), tables, prefix)
		if err != nil {
			t.Fatalf("load %v %q: %v", tables, prefix, err)
		}
		seen := map[string]bool{}
		for _, name := range []string{"coverage", "files"} {
			for _, row := range out.Tables[name] {
				if path, _ := row[0].(string); path != "" {
					seen[path] = true
				}
			}
		}
		return seen
	}
	for _, step := range []struct {
		tables []string
		prefix string
		want   []string
	}{
		{[]string{"definitions"}, "A/", []string{"a/x.py"}},
		{[]string{"definitions"}, "b/", []string{"b/y.py"}},
		{[]string{"definitions"}, "A/", []string{"a/x.py"}},
		{[]string{"files", "definitions"}, "a/", []string{"a/x.py", "b/y.py"}},
	} {
		got := paths(step.tables, step.prefix)
		if len(got) != len(step.want) {
			t.Fatalf("%v %q: paths %v, want %v", step.tables, step.prefix, got, step.want)
		}
		for _, path := range step.want {
			if !got[path] {
				t.Fatalf("%v %q: paths %v, want %v", step.tables, step.prefix, got, step.want)
			}
		}
	}
	if p.calls.Load() != 2 {
		t.Fatalf("parsed %d times", p.calls.Load())
	}
	src.Close()
	c.Close()
	if c.Stats().Bytes != 0 {
		t.Fatal("prefix charges survived close")
	}
}

type comparedLease struct {
	*lease
	base *lease
}

func (l comparedLease) Base(context.Context, Reads) (View, error) { return l.base, nil }

// A comparison knows how much it left out exactly when it left out nothing.
func TestComparisonStatesWhatItOmits(t *testing.T) {
	for _, partial := range []bool{false, true} {
		live, base := fixture(map[string]string{"a.py": "after"}), fixture(map[string]string{"a.py": "before"})
		base.id.SnapshotID, base.incomplete = "zero", partial
		c := NewCacheWithBudget(nil)
		s := NewSourceWithBudget(c, comparedLease{live, base}, &countedParser{}, c.memory.external)
		r, err := s.Load(t.Context(), historical)
		if err != nil {
			t.Fatalf("compare: %v", err)
		}
		seen, known := 0, false
		for _, row := range r.Tables["coverage"] {
			if !slices.Contains(historical, row[1].(string)) {
				continue
			}
			seen++
			complete := row[2] == int64(1)
			known = known || complete
			if (row[4] == int64(0)) != complete || (row[4] == nil) == complete {
				t.Errorf("partial base %t: %v", partial, row)
			}
		}
		if seen != len(historical) || known == partial {
			t.Errorf("partial base %t: %d of %d relations covered, any complete %t", partial, seen, len(historical), known)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		c.Close()
	}
}

type unreadablePath struct{ *lease }

func (unreadablePath) FilesAt(context.Context, Reads, ...string) ([]File, error) {
	return nil, ErrInventoryPartial
}

func (u unreadablePath) Lists(path string) bool {
	_, ok := u.data[path]
	return ok
}

func TestPathDemandAfterAFullerInventory(t *testing.T) {
	for _, incomplete := range []bool{true, false} {
		t.Run("partial_listing="+strconv.FormatBool(incomplete), func(t *testing.T) {
			v := unreadablePath{fixture(map[string]string{"a.py": "one", "b.py": "two"})}
			v.incomplete = incomplete
			c := NewCacheWithBudget(nil)
			defer c.Close()
			src := NewSourceWithBudget(c, v, &countedParser{}, c.memory.external)
			defer src.Close()
			tables := []string{"files"}
			narrow, err := src.LoadPath(t.Context(), tables, "a.py")
			if err != nil || len(narrow.Tables["files"]) != 0 || len(narrow.Tables["diagnostics"]) == 0 {
				t.Fatalf("expected a gap on the first read, got %v, %v", narrow.Tables, err)
			}
			all, err := src.Load(t.Context(), tables)
			if err != nil || len(all.Tables["files"]) != 2 {
				t.Fatalf("expanded inventory = %v, %v", all.Tables, err)
			}
			again, err := src.LoadPath(t.Context(), tables, "a.py")
			rows := again.Tables["files"]
			if err != nil || len(rows) != 1 || rows[0][0] != "a.py" || rows[0][2] != all.Tables["files"][0][2] {
				t.Fatalf("path after expansion = %v, %v", again.Tables, err)
			}
		})
	}
}

func TestNodeIdentityAcrossReadings(t *testing.T) {
	cache := NewCacheWithBudget(nil)
	defer cache.Close()
	load := func(snapshot, content, visibility string) string {
		t.Helper()
		v := fixture(map[string]string{"a.py": content})
		v.id.SnapshotID, v.id.Visibility = snapshot, visibility
		src := NewSourceWithBudget(cache, v, &countedParser{}, cache.memory.external)
		defer src.Close()
		result, err := src.Load(t.Context(), []string{"nodes"})
		rows := result.Tables["nodes"]
		if err != nil || len(rows) != 1 || result.ID != snapshot {
			t.Fatalf("snapshot %s: %v, %v", snapshot, rows, err)
		}
		return rows[0][0].(string)
	}
	first := load("one", "abc", "owner")
	if load("two", "abc", "owner") != first || load("three", "def", "owner") == first || load("four", "abc", "worker") == first {
		t.Fatal("node identity must follow file contents and visibility across snapshots")
	}
}
