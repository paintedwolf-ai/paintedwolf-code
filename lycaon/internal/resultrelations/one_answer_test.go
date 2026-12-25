package resultrelations_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/filelock"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/resultlanding"
	"github.com/lycaon/lycaon/internal/resultrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/odvcencio/gotreesitter"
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
		board, published := h.promotion.MergePlan(t.Context(), coordinator, tasks), h.published(t, tasks)
		if board == nil || !reflect.DeepEqual(board, published) {
			t.Fatalf("%s: the model reads %+v and the published board shows %+v", step, board, published)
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
			if !reflect.DeepEqual(shown, judged[entry.OverlayID]) || entry.Merge != api.WorkerMergeOutlookJudged {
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

// watched runs during before each look gives its answer.
type watched struct {
	*resultlanding.MergeService
	during func()
}

func (w watched) Judge(ctx context.Context, open promotionstate.Open, jobIDs []string) (map[string]overlayplan.Judged, error) {
	judged, err := w.MergeService.Judge(ctx, open, jobIDs)
	w.during()
	return judged, err
}

// landingFree reports whether a landing could start now. Without it, one that
// cannot would wait for the look that it runs in.
func (h *host) landingFree(t *testing.T, w *hired) bool {
	t.Helper()
	dir, err := project.EnsureHostDataDir(h.merge.DataDir, w.task.ProjectID)
	testutil.FailErr(t, "find the project's host data", err)
	lock, err := filelock.Open(filepath.Join(dir, "promote.lock"))
	testutil.FailErr(t, "open the landing lock", err)
	defer func() { _ = lock.Close() }()
	free, err := filelock.TryExclusive(lock)
	testutil.FailErr(t, "try the landing lock", err)
	return free
}

// While results are tried, no reader keeps a snapshot of the records open, and
// another result can land.
func TestALookHoldsNothing(t *testing.T) {
	h := newHost(t)
	stage := func(name, file string) *hired { return h.stage(t, name, nil, map[string]string{file: name + "\n"}) }
	shown, rival := stage("shown", "shared.txt"), stage("rival", "shared.txt")
	var snapshots int
	take := h.source.Snapshot
	h.source.Snapshot = func(ctx context.Context) (*sql.Tx, func(), error) {
		tx, release, err := take(ctx)
		snapshots++
		return tx, func() { snapshots--; release() }, err
	}
	looks, others := 0, []*hired{stage("first", "first.txt"), stage("second", "second.txt"), stage("third", "third.txt")}
	h.promotion.SetLanding(watched{h.merge, func() {
		if looks++; snapshots != 0 {
			t.Errorf("look %d runs with %d snapshots open", looks, snapshots)
		}
		if !h.landingFree(t, shown) {
			t.Errorf("look %d runs under the lock of a landing", looks)
			return
		}
		if len(others) > 0 {
			next := others[0]
			others = others[1:]
			if err := h.land(t, h.handle(t, next)); err != nil {
				t.Errorf("land another result during look %d: %v", looks, err)
			}
		}
	}})
	for name, read := range map[string]func(){
		"conflicts": func() { rows(t, h.readers(coordinator).OverlayConflicts) },
		"order":     func() { rows(t, h.readers(coordinator).PromotionOrder) },
		"preview": func() {
			out, err := h.merge.PreviewForSession(t.Context(), coordinator, shown.task.ID, "", nil)
			testutil.FailErr(t, "preview", err)
			if want := h.handle(t, rival); !slices.Equal(out.BlockedBy, []string{want}) {
				t.Errorf("the preview is blocked by %v, want %s", out.BlockedBy, want)
			}
		},
	} {
		before := looks
		if read(); looks == before {
			t.Errorf("reading the %s took no look", name)
		}
	}
}

// observed looks with a context that a test gives.
type observed struct {
	promotionstate.Landing
	with func(context.Context) context.Context
}

func (o observed) Judge(ctx context.Context, open promotionstate.Open, jobIDs []string) (map[string]overlayplan.Judged, error) {
	return o.Landing.Judge(o.with(ctx), open, jobIDs)
}

func (o observed) Compose(ctx context.Context, open promotionstate.Open, jobIDs []string) (promotionstate.Composed, error) {
	return o.Landing.Compose(o.with(ctx), open, jobIDs)
}

// Results that share files are tried alone and on each other. No text that comes out is
// parsed twice, and after a change in the project only the texts it makes are.
func TestALookParsesEachTextOnce(t *testing.T) {
	for name, c := range map[string]struct {
		broken   string
		one, two []string
		// needs is what the board says that the first result wants.
		needs overlayplan.Reason
	}{
		"every text is whole":           {one: []string{"// first", "var first = 1"}, two: []string{"// last", "var last = 1"}},
		"only the joined one is broken": {one: []string{"// first", "/*", "// last", "*/"}, two: []string{"// middle", "/* inside */"}},
		"the other repairs the project": {
			broken: "func broken( {", one: []string{"// first", "var first = 1"}, two: []string{"func broken( {", "func broken() {}"},
			needs: overlayplan.NeedsOthersFirst,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			files := []string{"a.go", "b.go", "c.go"}
			project := func(file, kept string) string {
				return "package looks\n\n// " + name + ", " + file + "\n\n// first\n\nvar kept = " + kept +
					"\n\n// middle\n\n" + c.broken + "\n\nvar also = 1\n\n// last\n"
			}
			one, two := strings.NewReplacer(c.one...), strings.NewReplacer(c.two...)
			byOne, byTwo := map[string]string{}, map[string]string{}
			for _, file := range files {
				body := project(file, "1")
				write(t, filepath.Join(h.roots["root-a"], file), body)
				byOne[file], byTwo[file] = one.Replace(body), two.Replace(body)
			}
			first, other := h.stage(t, "one", nil, byOne), h.stage(t, "two", nil, byTwo)
			var mu sync.Mutex
			parsed, want := map[string]int{}, map[string]int{}
			h.promotion.SetLanding(observed{h.merge, func(ctx context.Context) context.Context {
				return tsparse.WithParseObserver(ctx, func(_ *gotreesitter.Language, src []byte) {
					mu.Lock()
					defer mu.Unlock()
					parsed[string(src)]++
				})
			}})
			look := func(when string) {
				t.Helper()
				if got := text(h.order(t)[h.handle(t, first)].Reason); got != string(c.needs) {
					t.Errorf("%s: the board says that the first result wants %q, want %q", when, got, c.needs)
				}
				if !maps.Equal(parsed, want) {
					t.Errorf("%s: parsed %v, want %v", when, parsed, want)
				}
			}
			expect := func(body string) {
				for _, text := range []string{one.Replace(body), two.Replace(body), two.Replace(one.Replace(body))} {
					want[text] = 1
				}
			}
			for _, file := range files {
				expect(project(file, "1"))
			}
			look("the first look")
			look("the second look")
			write(t, filepath.Join(h.roots["root-a"], files[0]), project(files[0], "3"))
			expect(project(files[0], "3"))
			look("after a change in the project")

			// A landing does what the board says.
			if c.needs != "" {
				if err := h.land(t, h.handle(t, first)); err == nil {
					t.Error("the first result landed, though the board says it wants the other first")
				}
				testutil.FailErr(t, "land the other", h.land(t, h.handle(t, other)))
			}
			testutil.FailErr(t, "land the first", h.land(t, h.handle(t, first)))
		})
	}
}

// Neither of two results that parse only together can land first. The refusal sends the
// worker back to finish the file, and then both land.
func TestResultsThatParseOnlyTogetherCanLand(t *testing.T) {
	h := newHost(t)
	const body = "package halves\n\n// open\n\nvar kept = 1\n\n// close\n"
	opens, closes := strings.NewReplacer("// open", "/*"), strings.NewReplacer("// close", "*/")
	write(t, filepath.Join(h.roots["root-a"], "half.go"), body)
	one := h.stage(t, "one", nil, map[string]string{"half.go": opens.Replace(body)})
	two := h.stage(t, "two", nil, map[string]string{"half.go": closes.Replace(body)})
	for _, w := range []*hired{one, two} {
		if got := text(h.order(t)[h.handle(t, w)].Reason); got != string(overlayplan.NeedsValidSyntax) {
			t.Errorf("the board says that %s wants %q", w.session, got)
		}
		var reject *toolrejection.ToolReject
		if err := h.land(t, h.handle(t, w)); !errors.As(err, &reject) || reject.Code != policycode.OverlayPromoteSyntaxUnhealthy {
			t.Errorf("landing %s: %v", w.session, err)
		}
	}
	whole := closes.Replace(opens.Replace(body))
	h.write(t, one, "half.go", whole)
	testutil.FailErr(t, "land the finished file", h.land(t, h.handle(t, one)))
	testutil.FailErr(t, "land the other half", h.land(t, h.handle(t, two)))
	got, err := os.ReadFile(filepath.Join(h.roots["root-a"], "half.go"))
	testutil.FailErr(t, "read the file", err)
	if string(got) != whole {
		t.Errorf("the project holds %q, want %q", got, whole)
	}
}

// A folder that one result fills and another replaces with a file belongs to both.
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
	plan := h.promotion.MergePlan(t.Context(), coordinator, tasks)
	if plan == nil || len(plan.Entries) != 2 {
		t.Fatalf("planned %+v", plan)
	}
	for _, entry := range plan.Entries {
		t.Run(entry.Worker, func(t *testing.T) {
			if entry.PromoteOrder != api.WorkerPromoteOrderCleanIfFirst || !slices.Equal(entry.BlockedBy, []string{other[entry.Worker]}) {
				t.Errorf("%+v does not say that it lands only first", entry)
			}
		})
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
