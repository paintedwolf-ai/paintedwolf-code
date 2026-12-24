package sourceparse

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
)

type pinnedCapture struct {
	workspace
	lists, reads, checks int
	partial              bool
	revokeAt             int
}

func (v *pinnedCapture) Files(ctx context.Context, reads graph.Reads) ([]graph.File, error) {
	v.lists++
	files, err := v.workspace.Files(ctx, reads)
	if v.partial {
		return files, graph.ErrInventoryPartial
	}
	return files, err
}
func (v *pinnedCapture) Read(ctx context.Context, f graph.File) ([]byte, error) {
	v.reads++
	return v.workspace.Read(ctx, f)
}
func (v *pinnedCapture) Validate(ctx context.Context) error {
	v.checks++
	if v.revokeAt > 0 && v.checks >= v.revokeAt {
		return graph.ErrRevoked
	}
	return ctx.Err()
}

func targetFromCapture(t *testing.T, w workspace, path, name string) graph.CallTarget {
	t.Helper()
	text := []byte(w[path])
	spans, lang, _, err := repomap.DefinitionSpans(t.Context(), "", path, text)
	testutil.FailErr(t, "read capture declarations", err)
	for _, s := range spans {
		if s.Name == name {
			return graph.CallTarget{Path: path, Digest: fmt.Sprintf("%x", sha256.Sum256(text)), Name: name, Language: lang, StartByte: s.StartByte, EndByte: s.EndByte}
		}
	}
	t.Fatalf("missing captured declaration %s in %v", name, spans)
	return graph.CallTarget{}
}

func TestCapturedTargetsUseGraphBindings(t *testing.T) {
	ctx := t.Context()
	v := &pinnedCapture{workspace: workspace{
		"a.py":     "def helper(): return 1\n",
		"b.py":     "def helper(): return 2\n",
		"calls.py": "from a import helper as h\ndef run():\n    h()\n    return h()\n",
	}}
	a, b := targetFromCapture(t, v.workspace, "a.py", "helper"), targetFromCapture(t, v.workspace, "b.py", "helper")
	p, c := New(), graph.NewCacheWithBudget(nil)
	defer c.Close()
	s := graph.NewSourceWithBudget(c, v, p, nil)
	defer s.Close()
	id := v.Identity()
	lookup := func(target graph.CallTarget, n int) graph.CallResult {
		t.Helper()
		lists, reads, parses, work := v.lists, v.reads, p.ParseCount(), c.Stats()
		r, err := s.LookupCalls(ctx, id, target, n)
		testutil.FailErr(t, "lookup pinned calls", err)
		if v.lists != lists || v.reads != reads || p.ParseCount() != parses || work != c.Stats() {
			t.Fatal("foreground lookup did source work")
		}
		return r
	}
	if r := lookup(a, 5); r.Complete || r.Reason != "unprepared" {
		t.Fatal(r)
	}
	testutil.FailErr(t, "prepare call evidence", s.PrepareCalls(ctx))
	r := lookup(a, 5)
	if !r.Complete || r.Scope != id || len(r.Resolved) != 2 || r.TargetID == "" || r.Ambiguous || r.Truncated {
		t.Fatalf("unexpected binding evidence %+v", r)
	}
	for i, site := range r.Resolved {
		if site.ID == "" || site.CallerID == "" || site.TargetID != r.TargetID || site.Path != "calls.py" || site.Line != i+3 || site.Column != []int{5, 12}[i] || v.workspace[site.Path][site.StartByte:site.EndByte] != "h()" {
			t.Fatalf("wrong site %+v", site)
		}
	}
	r.Resolved[0].ID = ""
	if got := lookup(a, 1); got.Complete || !got.Truncated || len(got.Resolved) != 1 || got.Resolved[0].ID == "" {
		t.Fatal(got)
	}
	if got := lookup(b, 5); !got.Complete || got.TargetID == r.TargetID || len(got.Resolved) != 0 {
		t.Fatalf("same-name bleed %+v", got)
	}
	other := a
	other.EndByte--
	if got := lookup(other, 5); got.Complete || got.TargetID != "" {
		t.Fatal(got)
	}
	other = a
	other.Digest = strings.Repeat("a", 64)
	if got := lookup(other, 5); got.Complete || got.TargetID != "" {
		t.Fatal(got)
	}
	other.Language = "yaml"
	if got := lookup(other, 5); got.Complete || got.Reason != "unsupported" {
		t.Fatal(got)
	}
	for _, item := range []string{"root", "visibility", "snapshot"} {
		wrong := id
		switch item {
		case "root":
			wrong.RootID += "x"
		case "visibility":
			wrong.Visibility += "x"
		case "snapshot":
			wrong.SnapshotID += "x"
		}
		if _, err := s.LookupCalls(ctx, wrong, a, 1); !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("accepted changed %s: %v", item, err)
		}
	}
	if _, err := s.LookupCalls(ctx, id, a, graph.MaxCallSites+1); !errors.Is(err, graph.ErrLimit) {
		t.Fatal("accepted unbounded lookup")
	}
	testutil.FailErr(t, "revalidate before delivery", s.ValidateCalls(ctx, id))
	v.revokeAt = v.checks + 2
	if got, err := s.LookupCalls(ctx, id, a, 2); !errors.Is(err, graph.ErrRevoked) || got.TargetID != "" || len(got.Resolved) > 0 {
		t.Fatal("delivered after revocation")
	}
	if err := s.ValidateCalls(ctx, id); !errors.Is(err, graph.ErrRevoked) {
		t.Fatal("stale delivery accepted")
	}
}

func TestCapturedGapsAreNotCompleteZero(t *testing.T) {
	for _, kind := range []string{"inventory", "malformed", "dynamic"} {
		t.Run(kind, func(t *testing.T) {
			v := &pinnedCapture{workspace: workspace{"a.py": "def helper(): return 1\n"}}
			switch kind {
			case "inventory":
				v.partial = true
			case "malformed":
				v.workspace["other.py"] = "def broken(:\n"
			case "dynamic":
				v.workspace["other.py"] = "def call(x): return x()\n"
			}
			target := targetFromCapture(t, v.workspace, "a.py", "helper")
			cache := graph.NewCacheWithBudget(nil)
			s := graph.NewSourceWithBudget(cache, v, New(), nil)
			testutil.FailErr(t, "prepare incomplete graph", s.PrepareCalls(t.Context()))
			r, err := s.LookupCalls(t.Context(), v.Identity(), target, 1)
			testutil.FailErr(t, "read coverage", err)
			if r.Complete || r.Reason == "" || len(r.Resolved) > 0 {
				t.Fatal(r)
			}
			cache.Revoke(v.Identity().RootID)
			if err := s.ValidateCalls(t.Context(), v.Identity()); !errors.Is(err, graph.ErrRevoked) {
				t.Fatal("revoked capture remained valid")
			}
			testutil.FailErr(t, "release source", s.Close())
			testutil.FailErr(t, "release syntax", cache.Close())
			if cache.Stats().Bytes != 0 {
				t.Fatal("capture reservation leaked")
			}
		})
	}
}

func TestCallEvidenceAndRowDemandAreIndependent(t *testing.T) {
	for _, order := range []string{"rows-first", "evidence-first"} {
		t.Run(order, func(t *testing.T) {
			w := workspace{"one.py": "def g(): return 0\ndef f(): return g()\n"}
			target := targetFromCapture(t, w, "one.py", "g")
			c, p := graph.NewCacheWithBudget(nil), New()
			s := graph.NewSourceWithBudget(c, w, p, nil)
			defer c.Close()
			defer s.Close()
			load := func() [][]any {
				r, err := s.Load(t.Context(), []string{"calls"})
				testutil.FailErr(t, "load graph rows", err)
				return r.Tables["calls"]
			}
			if order == "rows-first" {
				if len(load()) != 1 {
					t.Fatal("missing direct call")
				}
				before, err := s.LookupCalls(t.Context(), w.Identity(), target, 1)
				testutil.FailErr(t, "unprepared lookup", err)
				if before.Reason != "unprepared" {
					t.Fatal("row-only demand also retained call projection")
				}
			}
			testutil.FailErr(t, "prepare graph calls", s.PrepareCalls(t.Context()))
			rows := load()
			baseline := c.Stats()
			testutil.FailErr(t, "repeat preparation", s.PrepareCalls(t.Context()))
			got, err := s.LookupCalls(t.Context(), w.Identity(), target, 1)
			testutil.FailErr(t, "lookup graph calls", err)
			if !got.Complete || len(got.Resolved) != 1 || len(rows) != 1 || rows[0][5] != got.Resolved[0].ID || rows[0][7] != got.TargetID {
				t.Fatalf("different projections %+v %+v", rows, got)
			}
			if baseline != c.Stats() || p.ParseCount() != 1 {
				t.Fatal("repeated source work")
			}
		})
	}
}

func TestCanceledCallPreparationCannotPublish(t *testing.T) {
	w := workspace{"one.py": "def g(): return 0\n"}
	target := targetFromCapture(t, w, "one.py", "g")
	c := graph.NewCacheWithBudget(nil)
	s := graph.NewSourceWithBudget(c, w, New(), nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.PrepareCalls(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("wanted cancellation: %v", err)
	}
	r, err := s.LookupCalls(t.Context(), w.Identity(), target, 1)
	testutil.FailErr(t, "read canceled evidence", err)
	if r.Complete || r.Reason != "unprepared" {
		t.Fatal(r)
	}
	testutil.FailErr(t, "release source", s.Close())
	testutil.FailErr(t, "release cache", c.Close())
	if c.Stats().Bytes != 0 {
		t.Fatal("preparation reservation leaked")
	}
}

func TestScopedAcquisitionRejectsEveryUnboundReader(t *testing.T) {
	v := &pinnedCapture{workspace: workspace{"one.py": "def f(): return 1\n"}}
	c, p := graph.NewCacheWithBudget(nil), New()
	defer c.Close()
	var attached int
	s := graph.NewScopedSource(c, v, p, nil, func(_ context.Context, id graph.Identity) (context.Context, error) {
		if id != v.Identity() {
			t.Fatalf("scope mismatch %v", id)
		}
		attached++
		return nil, graph.ErrRevoked
	})
	defer s.Close()
	ctx := t.Context()
	_, all := s.Load(ctx, []string{"calls"})
	_, path := s.LoadPath(ctx, []string{"definitions"}, "one.py")
	_, callee := s.LoadCallee(ctx, []string{"calls"}, "one.f")
	for _, err := range []error{all, path, callee, s.PrepareCalls(ctx)} {
		if !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("unbound reader: %v", err)
		}
	}
	if attached != 4 || p.ParseCount() != 0 || v.reads != 0 || v.lists != 0 {
		t.Fatal("acquisition escaped scope")
	}
}
