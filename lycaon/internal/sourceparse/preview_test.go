package sourceparse

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestVerifiedRenameRanges(t *testing.T) {
	for _, tc := range []struct {
		files      workspace
		name, next string
		markers    map[string][]string
	}{
		{workspace{"app.py": "from lib import old as h\ndef run():\n    return h()\n", "lib.py": "def old(): return 1\n"}, "old", "fresh", map[string][]string{"app.py": {"old as h"}, "lib.py": {"old()"}}},
		{workspace{"a.yaml": "x: &base 1\ny: *base\nz: \"*base\"\n"}, "base", "ref", map[string][]string{"a.yaml": {"base 1", "base\n"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := maps.Clone(tc.files)
			c, p := graph.NewCacheWithBudget(nil), New()
			ctx, parses := countParses(t.Context())
			s := graph.NewSourceWithBudget(c, tc.files, p, nil)
			defer s.Close()
			r, err := s.Load(ctx, []string{"definitions"})
			testutil.FailErr(t, "list definitions", err)
			var id string
			for _, row := range r.Tables["definitions"] {
				if row[1] == tc.name {
					id = row[0].(string)
				}
			}
			if id == "" {
				t.Fatalf("missing target: %v", r.Tables["definitions"])
			}
			in := relation.Intent{PlanID: "plan", OperationID: "op", RootID: "fixture", SnapshotID: "view", SourceDigests: tc.files.digests(t), Rename: []relation.Rename{{DefinitionID: id, NewName: tc.next}}}
			proposal, err := s.Preview(ctx, in)
			testutil.FailErr(t, "rename preview", err)
			if len(proposal.Digest) != 64 || len(proposal.Hunks) != 2 || proposal.Reason != "" {
				t.Fatalf("missing preview: %+v", proposal)
			}
			seen := map[string][]int{}
			for _, h := range proposal.Hunks {
				if h.EvidenceID == "" || h.Original != tc.name || h.Replacement != tc.next || h.End != h.Start+len(tc.name) || len(h.Digest) != 64 {
					t.Fatalf("invalid edit %+v", h)
				}
				seen[h.Path] = append(seen[h.Path], h.Start)
			}
			for path, markers := range tc.markers {
				var expected []int
				for _, m := range markers {
					expected = append(expected, strings.Index(tc.files[path], m))
				}
				if !reflect.DeepEqual(seen[path], expected) {
					t.Fatalf("unexpected edits: %v, want %v", seen, expected)
				}
			}
			again, err := s.Preview(ctx, in)
			testutil.FailErr(t, "repeated preview", err)
			if !reflect.DeepEqual(proposal, again) || !maps.Equal(tc.files, original) || int(parses.Load()) != 2*len(tc.files) {
				t.Fatalf("preview not repeatable or escaped overlay: %+v (%d parses)", again, parses.Load())
			}
			in.SourceDigests = nil
			refused, err := s.Preview(ctx, in)
			testutil.FailErr(t, "stale preview", err)
			if refused.Reason == "" || len(refused.Hunks) > 0 {
				t.Fatalf("accepted stale edit: %+v", refused)
			}
		})
	}
}

func TestRetargetRequiresExactOwnerAndArguments(t *testing.T) {
	const text = "def old(x): return x\ndef fresh(x): return x + 1\ndef mismatch(x,y): return x\ndef g(): return old(2)\n"
	w := workspace{"app.py": text}
	s := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), w, New(), nil)
	defer s.Close()
	r, err := s.Load(t.Context(), []string{"calls"})
	testutil.FailErr(t, "resolve calls", err)
	if len(r.Tables["calls"]) != 1 {
		t.Fatalf("calls %v", r.Tables["calls"])
	}
	byName := map[any]string{}
	for _, row := range r.Tables["definitions"] {
		byName[row[1]] = row[0].(string)
	}
	id := r.Tables["calls"][0][5].(string)
	for _, tc := range []struct {
		from, to           string
		duplicate, allowed bool
	}{{"old", "fresh", false, true}, {"old", "mismatch", false, false}, {"fresh", "old", false, false}, {"old", "fresh", true, false}} {
		change := relation.Retarget{SiteID: id, ExpectedCalleeID: byName[tc.from], ReplacementID: byName[tc.to]}
		req := relation.Intent{PlanID: "plan", OperationID: "op", RootID: "fixture", SnapshotID: "view", SourceDigests: w.digests(t), Retarget: []relation.Retarget{change}}
		if tc.duplicate {
			req.Retarget = append(req.Retarget, change)
		}
		proposal, err := s.Preview(t.Context(), req)
		testutil.FailErr(t, "retarget preview", err)
		if tc.allowed {
			if len(proposal.Hunks) != 1 || proposal.Hunks[0].Start != strings.LastIndex(text, "old(2)") || proposal.Hunks[0].Replacement != "fresh" {
				t.Fatalf("wrong retarget %+v", proposal)
			}
		} else if proposal.Reason == "" || len(proposal.Hunks) != 0 {
			t.Fatalf("unsafe selection %+v accepted: %+v", tc, proposal)
		}
	}
	if w["app.py"] != text {
		t.Fatal("preview changed source")
	}
}

// Renames of one request change their files together, or none of them.
func TestRenamesOfOneRequestStandOrFallTogether(t *testing.T) {
	w := workspace{
		"a.go": "package a\n\nfunc one() int { return two() }\nfunc two() int { return 1 }\nfunc three() int { return 3 }\n\nvar held = three\n",
		"b.go": "package a\n\nfunc four() int { return one() + two() }\n",
	}
	s := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), w, New(), nil)
	defer s.Close()
	r, err := s.Load(t.Context(), []string{"definitions"})
	testutil.FailErr(t, "definitions", err)
	ids := map[string]string{}
	for _, row := range r.Tables["definitions"] {
		ids[row[1].(string)] = row[0].(string)
	}
	for _, tc := range []struct {
		name    string
		renames [][2]string
		refused []string
		hunks   int
	}{
		{"same files", [][2]string{{"one", "uno"}, {"two", "dos"}}, nil, 5},
		{"one unsafe", [][2]string{{"one", "uno"}, {"three", "tres"}}, []string{"three"}, 0},
		{"one new name", [][2]string{{"one", "uno"}, {"two", "uno"}}, []string{"two"}, 0},
		{"swapped", [][2]string{{"one", "two"}, {"two", "one"}}, []string{"one", "two"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := relation.Intent{PlanID: "plan", OperationID: "op", RootID: "fixture", SnapshotID: "view", SourceDigests: w.digests(t)}
			next := map[string]string{}
			for _, change := range tc.renames {
				in.Rename = append(in.Rename, relation.Rename{DefinitionID: ids[change[0]], NewName: change[1]})
				next[change[0]] = change[1]
			}
			var refused []string
			for _, name := range tc.refused {
				refused = append(refused, ids[name])
			}
			plan, err := s.Preview(t.Context(), in)
			testutil.FailErr(t, "preview", err)
			if len(plan.Hunks) != tc.hunks || (plan.Reason == "") != (tc.refused == nil) || !slices.Equal(plan.RefusedTargets, refused) {
				t.Fatalf("plan %+v, want %d edits and refused %v", plan, tc.hunks, refused)
			}
			for _, h := range plan.Hunks {
				if h.Replacement != next[h.Original] {
					t.Errorf("%s becomes %s, want %s", h.Original, h.Replacement, next[h.Original])
				}
			}
		})
	}
}
