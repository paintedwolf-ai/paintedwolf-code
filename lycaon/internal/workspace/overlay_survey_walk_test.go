package workspace

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

type partialIndexProvider struct {
	res consumer.SourceIndexResult
}

func (p partialIndexProvider) QueryIndex(_ context.Context, _ consumer.SourceIndexQuery) (consumer.SourceIndexResult, error) {
	return p.res, nil
}

func TestOverlaySurveyWalkNestedStopHaltsAllCallbacks(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"a/1.txt", "a/2.txt", "b/1.txt", "c/1.txt"} {
		full := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(full), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(rel), 0o644))
	}

	var seen []string
	err := OverlaySurveyWalk(t.Context(), root, sandbox.SurveyOptions{}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		seen = append(seen, entry.Rel)
		if entry.Rel == "a/1.txt" {
			return sandbox.SurveyStop, nil
		}
		return sandbox.SurveyContinue, nil
	})
	testutil.FailErr(t, "OverlaySurveyWalk", err)
	want := []string{"a", "a/1.txt"}
	if !slices.Equal(seen, want) {
		t.Fatalf("OverlaySurveyWalk visited %v after nested SurveyStop, want %v", seen, want)
	}
}

func TestOverlaySurveyWalkFallsBackOnPartialOrTruncatedIndex(t *testing.T) {
	for _, tc := range []struct {
		name      string
		coverage  consumer.IndexCoverage
		truncated bool
	}{
		{name: "partial_coverage", coverage: consumer.CoveragePartial, truncated: false},
		{name: "truncated_complete", coverage: consumer.CoverageComplete, truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trunk := t.TempDir()
			testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(trunk, "a.txt"), []byte("a"), 0o644))
			testutil.FailErr(t, "write b.txt", os.WriteFile(filepath.Join(trunk, "b.txt"), []byte("b"), 0o644))

			core, err := layeredfs.New(layeredfs.Config{
				ViewID:     "view-survey-" + tc.name,
				BackingDir: t.TempDir(),
				Roots:      []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}},
			})
			testutil.FailErr(t, "layeredfs.New", err)
			defer func() { _ = core.ReleaseView() }()

			// The index returns only a.txt (missing b.txt) with partial/truncated metadata.
			idx := partialIndexProvider{
				res: consumer.SourceIndexResult{
					Entries: []consumer.SourceIndexEntry{{
						Path:      layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"},
						Kind:      layeredfs.EntryRegular,
						Mode:      0o644,
						Size:      1,
						Freshness: consumer.IndexFreshness{ObservedAt: time.Now(), Coverage: tc.coverage},
					}},
					Coverage:  tc.coverage,
					Truncated: tc.truncated,
				},
			}
			eng, err := consumer.NewEngine(consumer.EngineConfig{
				ViewID:           "view-survey-" + tc.name,
				Core:             core,
				Roots:            []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}},
				LowerSourcePaths: map[string]string{"primary": trunk},
				Index:            idx,
			})
			testutil.FailErr(t, "consumer.NewEngine", err)
			branchRoot := t.TempDir()
			consumer.RegisterBranchEngine(branchRoot, eng)
			defer consumer.UnregisterEngine(eng)

			var seen []string
			err = OverlaySurveyWalk(t.Context(), branchRoot, sandbox.SurveyOptions{}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
				seen = append(seen, entry.Rel)
				return sandbox.SurveyContinue, nil
			})
			testutil.FailErr(t, "OverlaySurveyWalk", err)
			if !slices.Contains(seen, "a.txt") || !slices.Contains(seen, "b.txt") {
				t.Fatalf("%s: expected fallback walk to find both a.txt and b.txt, got %v", tc.name, seen)
			}
		})
	}
}
