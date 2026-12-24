package resultrelations_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The coordinator may edit exactly the files on which an open result
// conflicts, whichever results were looked at, landed or rejected since.
func TestEveryOpenResultsConflictsStayEditable(t *testing.T) {
	for _, end := range []string{"land", "reject"} {
		for ended := range 2 {
			t.Run(end+"-"+[]string{"first", "second"}[ended], func(t *testing.T) {
				h := newHost(t)
				conflicting := []string{"main.go", "old/moved.go"}
				var results []*hired
				for i, name := range []string{"one", "two"} {
					w := h.hire(t, name)
					h.start(t, w, nil)
					write(t, h.edit(t, w, "root-a", conflicting[i]), "package changed // "+name+"\n")
					write(t, h.edit(t, w, "root-a", name+".go"), "package "+name+"\n")
					h.finish(t, w)
					results = append(results, w)
				}
				for _, file := range conflicting {
					write(t, filepath.Join(h.roots["root-a"], file), "package project // meanwhile\n")
				}
				boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{{
					ID: "coordinator", WriteGlobs: []string{"plans/**"}, MergeReconcileWrites: true,
				}})
				boundary.SetMergeReconcileAllowlister(h.merge)
				ctx := sandbox.WithSessionID(t.Context(), coordinator)
				want := func(when string, editable ...string) {
					t.Helper()
					for _, file := range append([]string{"one.go", "two.go", "gone.go"}, conflicting...) {
						err := boundary.AssertWriteScope(ctx, h.roots["root-a"], file, "coordinator")
						if (err == nil) != slices.Contains(editable, file) {
							t.Errorf("%s: editing %s gives %v, want only %v editable", when, file, err, editable)
						}
						if err := boundary.AssertWriteScope(ctx, h.roots["root-b"], file, "coordinator"); err == nil {
							t.Errorf("%s: %s of another folder is editable", when, file)
						}
					}
				}
				look := func(w *hired) {
					t.Helper()
					_, err := h.merge.PreviewForSession(t.Context(), coordinator, w.task.ID, "", nil)
					testutil.FailErr(t, "preview", err)
				}
				for _, w := range results {
					look(w)
				}
				want("both were previewed", conflicting...)
				look(results[0])
				want("one was previewed again", conflicting...)

				var err error
				if end == "land" {
					_, err = h.merge.PromoteOverlay(t.Context(), coordinator, results[ended].task.ID, api.PromoteOverlayInput{
						Resolutions: []api.WorkerPromoteResolution{{Path: conflicting[ended], Action: api.WorkerPromoteResolutionActionKeepTheirs}},
					})
				} else {
					_, err = h.merge.RejectOverlay(t.Context(), coordinator, results[ended].task.ID, "no")
				}
				testutil.FailErr(t, end, err)
				want("one result is settled", conflicting[1-ended])
			})
		}
	}
}
