package resultrelations_test

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/resultrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Whatever happens between two looks at a result, and however little of it a
// look covers, the board, the landing order, the relations and what the
// coordinator may edit give one answer: the one that holds now.
func TestEveryReaderSeesHowResultsMergeNow(t *testing.T) {
	h := newHost(t)
	finish := func(name string, files ...string) *hired {
		t.Helper()
		w := h.hire(t, name)
		h.start(t, w, nil)
		for _, file := range files {
			write(t, h.edit(t, w, "root-a", file), "package changed // "+name+"\n")
		}
		h.finish(t, w)
		return w
	}
	inProject := func(file, body string) { write(t, filepath.Join(h.roots["root-a"], file), body) }
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{{
		ID: "coordinator", WriteGlobs: []string{"plans/**"}, MergeReconcileWrites: true,
	}})
	boundary.SetMergeReconcileAllowlister(h.merge)
	ctx := sandbox.WithSessionID(t.Context(), coordinator)

	one := finish("one", "main.go", "old/moved.go", "one.go")
	apart := finish("apart", "apart.go")
	open := map[*hired]bool{one: true, apart: true}
	// agree checks every reader after a step, against what one conflicts on and
	// which results no longer merge once it landed.
	agree := func(step string, conflicts []string, before ...*hired) {
		t.Helper()
		judged := map[string]map[string]string{}
		for _, row := range rows(t, h.readers(coordinator).OverlayConflicts) {
			if judged[row.OverlayId] == nil {
				judged[row.OverlayId] = map[string]string{}
			}
			judged[row.OverlayId][row.Path] = row.Status
		}
		var handles, editable []string
		for w := range open {
			handles = append(handles, h.handle(t, w))
		}
		if slices.Sort(handles); !slices.Equal(slices.Sorted(maps.Keys(judged)), handles) {
			t.Fatalf("%s: relations judge %v, want %v", step, judged, handles)
		}
		if open[one] {
			for file, status := range judged[h.handle(t, one)] {
				if (status == resultrelations.StatusConflict) != slices.Contains(conflicts, file) || status == resultrelations.StatusUnknown {
					t.Fatalf("%s: %s is %s, want conflicts %v", step, file, status, conflicts)
				}
			}
		}

		tasks, err := h.services.Tasks.ListBySession(t.Context(), "", coordinator)
		testutil.FailErr(t, "list tasks", err)
		board := h.promotion.MergePlan(promotionstate.AllFiles)(t.Context(), coordinator, tasks)
		injected := h.promotion.MergePlan(promotionstate.SharedFiles)(t.Context(), coordinator, tasks)
		if board == nil || injected == nil || !slices.Equal(board.PromoteSequence, injected.PromoteSequence) {
			t.Fatalf("%s: the board plans %+v and the model reads %+v", step, board, injected)
		}
		for i, entry := range board.Entries {
			read := injected.Entries[i]
			if entry.PromoteOrder != read.PromoteOrder || !slices.Equal(entry.PromoteAfter, read.PromoteAfter) || !slices.Equal(entry.BlockedBy, read.BlockedBy) {
				t.Fatalf("%s: the board orders %+v and the model reads %+v", step, entry, read)
			}
		}
		order := h.order(t)
		for _, entry := range board.Entries {
			shown := map[string]string{}
			for _, file := range entry.CleanPaths {
				shown[file] = resultrelations.StatusClean
			}
			for _, file := range entry.ConflictPaths {
				shown[file], editable = resultrelations.StatusConflict, append(editable, file)
			}
			row := order[entry.OverlayID]
			if !reflect.DeepEqual(shown, judged[entry.OverlayID]) || entry.MergeUnknown {
				t.Fatalf("%s: the board shows %v and the relations %v", step, shown, judged[entry.OverlayID])
			}
			if row.Position == nil || board.PromoteSequence[*row.Position-1] != entry.OverlayID {
				t.Fatalf("%s: %+v does not follow the board's sequence %v", step, row, board.PromoteSequence)
			}
		}
		if len(board.Entries) != len(open) {
			t.Fatalf("%s: the board lists %+v", step, board.Entries)
		}
		if open[one] {
			at := order[h.handle(t, one)]
			var rivals []string
			testutil.FailErr(t, "read rivals", json.Unmarshal([]byte(text(at.Before)), &rivals))
			for _, w := range before {
				rivals = slices.DeleteFunc(rivals, func(id string) bool { return id == h.handle(t, w) })
			}
			if len(rivals) != 0 || (text(at.Before) != "[]") != (len(before) > 0) {
				t.Fatalf("%s: one lands before %s, want %d results", step, text(at.Before), len(before))
			}
		}
		for _, file := range []string{"main.go", "old/moved.go", "one.go", "apart.go", "gone.go"} {
			if may := boundary.AssertWriteScope(ctx, h.roots["root-a"], file, "coordinator") == nil; may != slices.Contains(editable, file) {
				t.Fatalf("%s: editing %s is allowed = %v while %v conflict", step, file, may, editable)
			}
		}
	}
	look := func(files ...string) {
		t.Helper()
		_, err := h.merge.PreviewForSession(t.Context(), coordinator, one.task.ID, "", files)
		testutil.FailErr(t, "preview", err)
	}

	agree("nobody looked", nil)
	inProject("main.go", "package project\n")
	inProject("old/moved.go", "package project\n")
	both := []string{"main.go", "old/moved.go"}
	agree("the project moved on", both)
	look()
	agree("the whole result was looked at", both)
	look("main.go")
	agree("one file was looked at", both)
	inProject("main.go", "package changed // one\n")
	agree("a conflict was fixed", both[1:])
	look("main.go")
	agree("the fixed file was looked at", both[1:])

	rival := finish("rival", "one.go")
	open[rival] = true
	agree("a rival arrived", both[1:], rival)
	look("one.go")
	agree("the shared file was looked at", both[1:], rival)
	if _, err := h.merge.PromoteOverlay(t.Context(), coordinator, one.task.ID, api.PromoteOverlayInput{Resolutions: takeWorkers([]string{"one.go"})}); err == nil {
		t.Fatal("a result landed over its conflict")
	}
	agree("a landing was refused", both[1:], rival)
	_, err := h.merge.RejectOverlay(t.Context(), coordinator, rival.task.ID, "no")
	testutil.FailErr(t, "reject", err)
	delete(open, rival)
	agree("the rival was rejected", both[1:])
	_, err = h.merge.PromoteOverlay(t.Context(), coordinator, one.task.ID, api.PromoteOverlayInput{Resolutions: takeWorkers(both[1:])})
	testutil.FailErr(t, "land", err)
	delete(open, one)
	agree("the result landed", nil)
}

// A folder that one result fills and another replaces with a file belongs to both,
// so the plan that reads only shared files orders them as the full one does.
func TestAFolderAnotherResultReplacesOrdersThem(t *testing.T) {
	h := newHost(t)
	write(t, filepath.Join(h.roots["root-a"], "listed.txt"), "one\ntwo\nthree\n")
	write(t, filepath.Join(h.roots["root-a"], "made", "before.txt"), "before\n")
	fills := h.handle(t, h.stage(t, "fills", nil, map[string]string{"listed.txt": "zero\none\ntwo\nthree\n", "made/inside.txt": "inside\n"}))
	w := h.hire(t, "replaces")
	h.start(t, w, nil)
	write(t, h.edit(t, w, "root-a", "listed.txt"), "one\ntwo\nthree\nfour\n")
	testutil.FailErr(t, "remove folder", os.RemoveAll(h.edit(t, w, "root-a", "made")))
	write(t, h.edit(t, w, "root-a", "made"), "a file\n")
	h.finish(t, w)
	replaces := h.handle(t, w)
	other := map[string]string{"fills": replaces, "replaces": fills}
	tasks, err := h.services.Tasks.ListBySession(t.Context(), "", coordinator)
	testutil.FailErr(t, "list tasks", err)
	for judged, files := range map[string]promotionstate.JudgedFiles{"shared files": promotionstate.SharedFiles, "all files": promotionstate.AllFiles} {
		plan := h.promotion.MergePlan(files)(t.Context(), coordinator, tasks)
		if plan == nil || len(plan.Entries) != 2 {
			t.Fatalf("planned %+v", plan)
		}
		for _, entry := range plan.Entries {
			t.Run(judged+"/"+entry.Worker, func(t *testing.T) {
				if entry.PromoteOrder != api.WorkerPromoteOrderCleanIfFirst || !slices.Equal(entry.BlockedBy, []string{other[entry.Worker]}) {
					t.Errorf("%+v does not say that it lands only first", entry)
				}
			})
		}
	}
}

// A result that removes a folder and one that adds a file to it change no file in
// common, and still only one order lands both.
func TestAFolderAnotherResultRemovesOrdersThem(t *testing.T) {
	h := newHost(t)
	write(t, filepath.Join(h.roots["root-a"], "made", "before.txt"), "before\n")
	adds := h.handle(t, h.stage(t, "adds", nil, map[string]string{"made/inside.txt": "inside\n"}))
	w := h.hire(t, "removes")
	h.start(t, w, nil)
	testutil.FailErr(t, "remove folder", os.RemoveAll(h.edit(t, w, "root-a", "made")))
	h.finish(t, w)
	removes := h.handle(t, w)
	both := idset.UnionSorted([]string{adds, removes})
	tasks, err := h.services.Tasks.ListBySession(t.Context(), "", coordinator)
	testutil.FailErr(t, "list tasks", err)
	for judged, files := range map[string]promotionstate.JudgedFiles{"shared files": promotionstate.SharedFiles, "all files": promotionstate.AllFiles} {
		plan := h.promotion.MergePlan(files)(t.Context(), coordinator, tasks)
		if plan == nil || !slices.Equal(plan.PromoteSequence, []string{removes, adds}) {
			t.Fatalf("with %s judged the plan is %+v, want %s before %s", judged, plan, removes, adds)
		}
		for _, entry := range plan.Entries {
			if entry.OverlayID == removes && (entry.PromoteOrder != api.WorkerPromoteOrderCleanIfFirst || !slices.Equal(entry.BlockedBy, []string{adds})) {
				t.Errorf("with %s judged, %+v does not say that it lands only first", judged, entry)
			}
		}
		if len(plan.SharedPaths) != 1 || plan.SharedPaths[0].Path != "made/inside.txt" || !slices.Equal(plan.SharedPaths[0].OverlayIDs, both) {
			t.Errorf("with %s judged, the results share %+v", judged, plan.SharedPaths)
		}
	}
	for _, handle := range []string{removes, adds} {
		testutil.FailErr(t, "land "+handle, h.land(t, handle))
	}
	if left, err := os.ReadDir(filepath.Join(h.roots["root-a"], "made")); err != nil || len(left) != 1 || left[0].Name() != "inside.txt" {
		t.Errorf("the folder holds %v (%v) after both landed", left, err)
	}
}

// Results whose changes to a file lie apart land in either order, and the order
// says so before the first of them has landed.
func TestResultsThatLandInEitherOrderDoNotBlockEachOther(t *testing.T) {
	const file, body = "listed.txt", "one\ntwo\nthree\nfour\nfive\n"
	changes := map[string]string{"top": "zero\n" + body, "end": strings.Replace(body, "five", "FIVE", 1)}
	for _, order := range [][]string{{"top", "end"}, {"end", "top"}} {
		t.Run(strings.Join(order, " then "), func(t *testing.T) {
			h := newHost(t)
			write(t, filepath.Join(h.roots["root-a"], file), body)
			results := map[string]*hired{}
			for _, name := range order {
				results[name] = h.hire(t, name)
				h.start(t, results[name], nil)
			}
			for name, w := range results {
				write(t, h.edit(t, w, "root-a", file), changes[name])
				h.finish(t, w)
			}
			for id, row := range h.order(t) {
				if text(row.Before) != "[]" || text(row.After) != "[]" {
					t.Errorf("%s lands before %s and after %s, want either order", id, text(row.Before), text(row.After))
				}
			}
			for _, name := range order {
				if _, err := h.merge.PromoteOverlay(t.Context(), coordinator, results[name].task.ID, api.PromoteOverlayInput{}); err != nil {
					t.Fatalf("land %s: %v", name, err)
				}
			}
			got, err := os.ReadFile(filepath.Join(h.roots["root-a"], file))
			testutil.FailErr(t, "read", err)
			if want := "zero\n" + changes["end"]; string(got) != want {
				t.Fatalf("landed %q, want %q", got, want)
			}
		})
	}
}
