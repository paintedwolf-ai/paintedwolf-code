package worker

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromotionAdviceAgainstLanding(t *testing.T) {
	const path = "shared.txt"
	type edit struct{ id, base, result string }
	own := edit{"a", "base", "mine"}
	restore := edit{"c", "now", "base"}
	rival := edit{"b", "now", "rival"}
	for _, tc := range []struct {
		name, project string
		changes       []edit
		want          api.WorkerPromoteOrderKind
	}{
		{"one", "base", []edit{own}, ""},
		{"restores_base", "now", []edit{own, restore}, api.WorkerPromoteOrderCleanAfter},
		{"both_replace", "now", []edit{rival, restore}, api.WorkerPromoteOrderCleanIfFirst},
		{"commute", "head\nmiddle\nend", []edit{{"a", "head\nmiddle\nend", "mine\nmiddle\nend"}, {"b", "head\nmiddle\nend", "head\nmiddle\ntheirs"}}, api.WorkerPromoteOrderIndependent},
		{"only_last_restores_base", "now", []edit{own, rival, restore}, api.WorkerPromoteOrderSequential},
		{"three_clean_alone", "now", []edit{{"a", "now", "mine"}, rival, restore}, api.WorkerPromoteOrderSequential},
		{"cannot_read_text", "now", []edit{own, {"b", "now", "\x00\x01\x00"}}, api.WorkerPromoteOrderSequential},
		{"both_conflict", "now", []edit{own, {"b", "base", "theirs"}}, api.WorkerPromoteOrderSequential},
		{"no_change_to_primary", "now", []edit{own, {"b", "base", "now"}, restore}, api.WorkerPromoteOrderCleanAfter},
	} {
		orders := [][]int{{0}}
		if len(tc.changes) == 2 {
			orders = [][]int{{0, 1}, {1, 0}}
		}
		if len(tc.changes) == 3 {
			orders = [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
		}
		for _, order := range orders {
			var steps []string
			for _, i := range order {
				steps = append(steps, tc.changes[i].id)
			}
			t.Run(tc.name+"/"+strings.Join(steps, "-"), func(t *testing.T) {
				ctx := t.Context()
				files := func(s string) map[string][]byte { return map[string][]byte{path: []byte(s + "\n")} }
				f := overlayNewSQLFixture(t, nil)
				for _, e := range tc.changes {
					overlayWriteFiles(t, f.primary, files(e.base))
					f.seedPendingWorker(t, e.id, []string{path}, files(e.result), nil)
				}
				overlayWriteFiles(t, f.primary, files(tc.project))
				f.merge.Sessions = overlayPendingSessionLister{queue: f.svcs.Queue, ids: steps}
				first := tc.changes[0].id
				advice, err := f.merge.previewForSession(ctx, f.parent, first, "summary", nil)
				testutil.FailErr(t, "preview first worker", err)
				got := advice.PromoteOrder
				if len(advice.PathStatus) == 1 && got == "" {
					got = advice.PathStatus[0].PromoteOrder
				}
				if got != tc.want {
					t.Errorf("order %q, want %q, paths %+v", got, tc.want, advice.PathStatus)
				}
				switch tc.want {
				case api.WorkerPromoteOrderCleanAfter:
					if !slices.Equal(advice.PromoteAfter, []string{restore.id}) {
						t.Errorf("promote after %v", advice.PromoteAfter)
					}
				case api.WorkerPromoteOrderCleanIfFirst:
					if !slices.Equal(advice.BlockedBy, []string{restore.id}) {
						t.Errorf("blocked by %v", advice.BlockedBy)
					}
				case api.WorkerPromoteOrderSequential:
					if len(advice.PromoteAfter)+len(advice.BlockedBy) > 0 {
						t.Errorf("sequential advice implies proven order: after %v blocked by %v", advice.PromoteAfter, advice.BlockedBy)
					}
				}
				for step, id := range steps {
					before, err := os.ReadFile(filepath.Join(f.primary, path))
					testutil.FailErr(t, "read before promotion", err)
					out, err := f.merge.PromoteOverlay(ctx, f.parent, id, api.PromoteOverlayInput{})
					if err != nil {
						overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
						after, err := os.ReadFile(filepath.Join(f.primary, path))
						testutil.FailErr(t, "read after conflict", err)
						if string(before) != string(after) {
							t.Fatal("conflict changed primary")
						}
						if got == api.WorkerPromoteOrderIndependent || (id == first && ((got == api.WorkerPromoteOrderCleanAfter && slices.Contains(steps[:step], restore.id)) || (got == api.WorkerPromoteOrderCleanIfFirst && step == 0))) {
							t.Errorf("advised landing failed at %s", id)
						}
						continue
					}
					if out.Status != api.WorkerMergeStatusMerged {
						t.Fatalf("%s status %q", id, out.Status)
					}
				}
			})
		}
	}
}
