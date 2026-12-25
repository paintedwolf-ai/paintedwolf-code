package resultrelations_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// round has the worker change its own file and end its round.
func (h *host) round(t *testing.T, w *hired, base *hired, end func(*testing.T, *hired)) {
	t.Helper()
	h.start(t, w, base)
	write(t, h.edit(t, w, "root-a", w.session+".go"), "package changed // "+w.task.ID+"\n")
	end(t, w)
}

// write has the worker leave one file with body and end its round.
func (h *host) write(t *testing.T, w *hired, file, body string) {
	t.Helper()
	h.start(t, w, nil)
	write(t, h.edit(t, w, "root-a", file), body)
	h.finish(t, w)
}

// editLine gives one line of a shared file a text nothing else holds.
func (h *host) editLine(t *testing.T, path string, rng *rand.Rand) {
	t.Helper()
	body, err := os.ReadFile(path)
	testutil.FailErr(t, "read shared file", err)
	lines := strings.SplitAfter(string(body), "\n")
	h.edits++
	lines[rng.IntN(len(lines)-1)] = fmt.Sprintf("edit %d\n", h.edits)
	write(t, path, strings.Join(lines, ""))
}

// rebasing reports that a round of w conflicts with its landed base, which
// holds the worker's workspace until it is settled.
func (h *host) rebasing(t *testing.T, w *hired) bool {
	t.Helper()
	for _, row := range h.order(t) {
		if h.worker[text(row.TaskId)] == h.worker[w.task.ID] && text(row.Reason) == string(overlayplan.ReasonRebasing) {
			return true
		}
	}
	return false
}

// stored is the folder that holds a worker's last result, and no other.
func (h *host) stored(t *testing.T, w *hired) string {
	t.Helper()
	round, _, err := h.records.RoundByJob(t.Context(), w.task.ID)
	if err != nil || round.CheckpointID == "" {
		t.Fatalf("round of %s = %+v, %v", w.session, round, err)
	}
	return filepath.Join(session.CheckpointStoreDirForTask(w.task), "checkpoints", round.CheckpointID)
}

func (h *host) partial(t *testing.T, w *hired) {
	t.Helper()
	won, err := h.services.Queue.Complete(t.Context(), w.task, api.WorkerResult{Status: "partial"})
	if err != nil || !won {
		t.Fatalf("complete: won=%v err=%v", won, err)
	}
	w.task, _ = h.services.Tasks.Get(w.task.ID)
}

func (h *host) fail(t *testing.T, w *hired) {
	t.Helper()
	won, err := h.services.Queue.Fail(t.Context(), w.task, errors.New("the round broke"))
	if err != nil || !won {
		t.Fatalf("fail: won=%v err=%v", won, err)
	}
	w.task, _ = h.services.Tasks.Get(w.task.ID)
}

func (h *host) stop(t *testing.T, w *hired) {
	t.Helper()
	testutil.FailErr(t, "stop", h.services.Queue.Cancel(t.Context(), w.task.ID, nil))
	w.task, _ = h.services.Tasks.Get(w.task.ID)
}

// land promotes a result as the promotion tool does: the worker's state admits
// it, then the merge service lands it.
func (h *host) land(t *testing.T, handle string) error {
	t.Helper()
	service := workerops.Service{Reader: workerops.NewReader(h.records, h.services.Tasks, h.decisions, h.services.Queue.Branches, nil)}
	ref, unlock, err := service.Result(t.Context(), h.actor(), handle, workerstate.OpPromote)
	if err != nil {
		return err
	}
	defer unlock()
	out, err := h.merge.PromoteOverlay(t.Context(), coordinator, ref.JobID, api.PromoteOverlayInput{})
	if err == nil && out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("landing %s left it %s", handle, out.Status)
	}
	return err
}

// handlesIn reads a list of results in a row.
func handlesIn(t *testing.T, list *string) (handles []string) {
	t.Helper()
	if list != nil {
		testutil.FailErr(t, "read handles", json.Unmarshal([]byte(*list), &handles))
	}
	return handles
}

func (h *host) order(t *testing.T) map[string]recordrelations.PromotionOrderRow {
	t.Helper()
	out := map[string]recordrelations.PromotionOrderRow{}
	for _, row := range rows(t, h.readers(coordinator).PromotionOrder) {
		out[row.OverlayId] = row
	}
	return out
}

func text(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// waiting is one state a result can wait in, and what its row says of it.
type waiting struct {
	// arrange returns the result asked about and what holds it back.
	arrange func(t *testing.T, h *host) (handle, blockedBy string)
	// settled reports a result with nothing left to land, which has no row.
	settled    bool
	promotable bool
	// superseded reports a result that a later round carries.
	superseded bool
	reason     overlayplan.Reason
}

// check compares the row with what the promotion does.
func (tc waiting) check(t *testing.T) {
	t.Helper()
	h := newHost(t)
	handle, blockedBy := tc.arrange(t, h)
	order, gaps := listed(t, h.readers(coordinator).PromotionOrder)
	if (len(gaps) > 0) != (tc.reason == overlayplan.ReasonUnreadable) {
		t.Fatalf("the order misses %+v", gaps)
	}
	at := slices.IndexFunc(order, func(row recordrelations.PromotionOrderRow) bool { return row.OverlayId == handle })
	ok, row := at >= 0, recordrelations.PromotionOrderRow{}
	if ok {
		row = order[at]
	}
	if ok == tc.settled {
		t.Fatalf("%s has a row: %v, in %+v", handle, ok, order)
	}
	want := "[]"
	if blockedBy != "" {
		want = `["` + blockedBy + `"]`
	}
	// What a landing needs first takes no place away.
	placed := tc.reason == "" || strings.HasPrefix(string(tc.reason), "needs_") && !tc.superseded
	if ok && ((row.Promotable == 1) != tc.promotable || text(row.Reason) != string(tc.reason) || (row.Position != nil) != placed || text(row.BlockedBy) != want) {
		t.Fatalf("%s reads promotable=%d position=%v reason=%q blocked_by=%s, want %v, %q, %s",
			handle, row.Promotable, row.Position, text(row.Reason), text(row.BlockedBy), tc.promotable, tc.reason, want)
	}
	for _, first := range handlesIn(t, row.After) {
		if slices.Contains(handlesIn(t, row.Before), first) {
			t.Fatalf("%s is to land both before and after %s", handle, first)
		}
	}
	if err := h.land(t, handle); (err == nil) != tc.promotable {
		t.Fatalf("promotable=%d and the promotion says %v", row.Promotable, err)
	}
}

// Every state a round can wait in reads as promotable exactly when the
// promotion lands its result, and has a place or a reason.
func TestPromotableIsWhatThePromotionAccepts(t *testing.T) {
	unreadable := func(t *testing.T, h *host, w *hired) {
		t.Helper()
		testutil.FailErr(t, "remove stored result", os.RemoveAll(h.stored(t, w)))
	}
	for name, tc := range map[string]waiting{
		"finished": {promotable: true, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.round(t, w, nil, h.finish)
			return h.handle(t, w), ""
		}},
		"finished in part": {promotable: true, reason: overlayplan.ReasonUnfinished, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.round(t, w, nil, h.partial)
			return h.handle(t, w), ""
		}},
		"kept from a failed round": {promotable: true, reason: overlayplan.ReasonUnfinished, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.round(t, w, nil, h.fail)
			return h.handle(t, w), ""
		}},
		"stopped with changes": {promotable: true, reason: overlayplan.ReasonUnfinished, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.round(t, w, nil, h.stop)
			return h.handle(t, w), ""
		}},
		"stopped before it changed anything": {settled: true, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.start(t, w, nil)
			h.stop(t, w)
			return h.handle(t, w), ""
		}},
		"shelved": {promotable: true, reason: overlayplan.ReasonShelved, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.round(t, w, nil, h.finish)
			_, err := h.records.SetChange(t.Context(), h.actor(), workerrecords.Op{ID: "shelve"}, h.handle(t, w),
				workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "not now"})
			testutil.FailErr(t, "shelve", err)
			return h.handle(t, w), ""
		}},
		"carried by a later round": {promotable: true, reason: overlayplan.ReasonSuperseded, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.round(t, w, nil, h.finish)
			first := h.handle(t, w)
			h.round(t, w, nil, h.finish)
			return first, h.handle(t, w)
		}},
		"its worker runs again": {promotable: true, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.round(t, w, nil, h.finish)
			first := h.handle(t, w)
			h.start(t, w, nil)
			return first, ""
		}},
		"its worker is closed": {reason: overlayplan.ReasonWorkerClosed, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.round(t, w, nil, h.finish)
			_, err := h.records.Close(t.Context(), h.actor(), workerrecords.Op{ID: "close"}, w.id, "done with it")
			testutil.FailErr(t, "close", err)
			return h.handle(t, w), ""
		}},
		"its base has a place": {promotable: true, arrange: func(t *testing.T, h *host) (string, string) {
			base, child := h.hire(t, "base"), h.hire(t, "child")
			h.round(t, base, nil, h.finish)
			h.round(t, child, base, h.finish)
			return h.handle(t, child), ""
		}},
		"its base is shelved": {promotable: true, reason: overlayplan.ReasonBaseNotPlaced, arrange: func(t *testing.T, h *host) (string, string) {
			base, child := h.hire(t, "base"), h.hire(t, "child")
			h.round(t, base, nil, h.finish)
			h.round(t, child, base, h.finish)
			_, err := h.records.SetChange(t.Context(), h.actor(), workerrecords.Op{ID: "shelve"}, h.handle(t, base),
				workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "not now"})
			testutil.FailErr(t, "shelve", err)
			return h.handle(t, child), h.handle(t, base)
		}},
		"its base is unreadable": {reason: overlayplan.ReasonUnreadable, arrange: func(t *testing.T, h *host) (string, string) {
			base, child := h.hire(t, "base"), h.hire(t, "child")
			h.round(t, base, nil, h.finish)
			h.round(t, child, base, h.finish)
			unreadable(t, h, base)
			return h.handle(t, child), ""
		}},
	} {
		t.Run(name, tc.check)
	}
}

// So does every way its files merge.
func TestPromotableIsWhetherTheFilesMerge(t *testing.T) {
	for name, tc := range map[string]waiting{
		"the project changed after its preview": {reason: overlayplan.NeedsPreview, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.write(t, w, "main.go", "package main // one\n")
			_, err := h.merge.PreviewForSession(t.Context(), coordinator, w.task.ID, "", nil)
			testutil.FailErr(t, "preview", err)
			write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main // someone else\n")
			return h.handle(t, w), ""
		}},
		"a conflict nobody looked at": {reason: overlayplan.NeedsResolution, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.write(t, w, "main.go", "package main // one\n")
			write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main // someone else\n")
			return h.handle(t, w), ""
		}},
		"a conflict its preview showed": {reason: overlayplan.NeedsResolution, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.write(t, w, "main.go", "package main // one\n")
			write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main // someone else\n")
			_, err := h.merge.PreviewForSession(t.Context(), coordinator, w.task.ID, "", nil)
			testutil.FailErr(t, "preview", err)
			return h.handle(t, w), ""
		}},
		"another result undoes what it conflicts with": {reason: overlayplan.NeedsOthersFirst, arrange: func(t *testing.T, h *host) (string, string) {
			w, undo := h.hire(t, "one"), h.hire(t, "undo")
			h.write(t, w, "main.go", "package main // one\n")
			write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main // someone else\n")
			h.write(t, undo, "main.go", "package main\n")
			return h.handle(t, w), h.handle(t, undo)
		}},
		"another result settles one file and breaks the next": {reason: overlayplan.NeedsResolution, arrange: func(t *testing.T, h *host) (string, string) {
			w, other := h.hire(t, "one"), h.hire(t, "other")
			h.start(t, w, nil)
			for _, file := range []string{"main.go", "gone.go"} {
				testutil.FailErr(t, "delete", os.Remove(h.edit(t, w, "root-a", file)))
			}
			h.finish(t, w)
			write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main // someone else\n")
			h.start(t, other, nil)
			write(t, h.edit(t, other, "root-a", "main.go"), "package main\n")
			write(t, h.edit(t, other, "root-a", "gone.go"), "package gone // other\n")
			h.finish(t, other)
			return h.handle(t, w), ""
		}},
		"another result settles one conflict and leaves the next": {reason: overlayplan.NeedsResolution, arrange: func(t *testing.T, h *host) (string, string) {
			w, undo := h.hire(t, "one"), h.hire(t, "undo")
			h.start(t, w, nil)
			for _, file := range []string{"main.go", "gone.go"} {
				write(t, h.edit(t, w, "root-a", file), "package one\n")
			}
			h.finish(t, w)
			for _, file := range []string{"main.go", "gone.go"} {
				write(t, filepath.Join(h.roots["root-a"], file), "package project\n")
			}
			h.write(t, undo, "main.go", "package main\n")
			return h.handle(t, w), ""
		}},
		"another result settles the conflict and changes the next file elsewhere": {reason: overlayplan.NeedsOthersFirst, arrange: func(t *testing.T, h *host) (string, string) {
			w, undo := h.hire(t, "one"), h.hire(t, "undo")
			h.start(t, w, nil)
			write(t, h.edit(t, w, "root-a", "main.go"), "package main // one\n")
			write(t, h.edit(t, w, "root-a", "gone.go"), "package gone\n\nvar one int\n")
			h.finish(t, w)
			write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main // someone else\n")
			h.start(t, undo, nil)
			write(t, h.edit(t, undo, "root-a", "main.go"), "package main\n")
			write(t, h.edit(t, undo, "root-a", "gone.go"), "// Package gone is described.\npackage gone\n")
			h.finish(t, undo)
			return h.handle(t, w), h.handle(t, undo)
		}},
		"a merge that would not parse": {reason: overlayplan.NeedsValidSyntax, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.write(t, w, "main.go", "package main\n\nfunc broken( {\n")
			return h.handle(t, w), ""
		}},
		"an earlier round that merges where the later one conflicts": {promotable: true, superseded: true, reason: overlayplan.ReasonSuperseded, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.write(t, w, "own.go", "package own\n")
			first := h.handle(t, w)
			h.write(t, w, "main.go", "package main // one\n")
			write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main // someone else\n")
			return first, h.handle(t, w)
		}},
		"earlier work that conflicts": {superseded: true, reason: overlayplan.NeedsResolution, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.write(t, w, "main.go", "package main // one\n")
			first := h.handle(t, w)
			h.round(t, w, nil, h.finish)
			write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main // someone else\n")
			return first, h.handle(t, w)
		}},
	} {
		t.Run(name, tc.check)
	}
}

// A child lands after the result that carries its base, whichever round of the
// base's worker it was prepared from.
func TestAChildFollowsTheResultThatCarriesItsBase(t *testing.T) {
	h := newHost(t)
	base, child := h.hire(t, "base"), h.hire(t, "child")
	h.round(t, base, nil, h.finish)
	h.round(t, child, base, h.finish)
	h.round(t, base, nil, h.finish)
	order := h.order(t)
	carrier, row := order[h.handle(t, base)], order[h.handle(t, child)]
	if text(row.After) != `["`+carrier.OverlayId+`"]` || row.Position == nil || carrier.Position == nil || *carrier.Position >= *row.Position {
		t.Fatalf("the child reads %+v and the base %+v", row, carrier)
	}
}

// Landing a child lands what it was built on, so the base's own result
// settles with it.
func TestLandingAChildSettlesItsBases(t *testing.T) {
	h := newHost(t)
	base, middle, child, apart := h.hire(t, "base"), h.hire(t, "middle"), h.hire(t, "child"), h.hire(t, "apart")
	h.round(t, base, nil, h.finish)
	h.round(t, middle, base, h.finish)
	h.round(t, child, middle, h.finish)
	h.round(t, apart, nil, h.finish)
	testutil.FailErr(t, "land", h.land(t, h.handle(t, child)))
	for _, w := range []*hired{base, middle, child} {
		task, _ := h.services.Tasks.Get(w.task.ID)
		dispositions, err := h.records.Dispositions(t.Context(), h.actor(), w.id)
		testutil.FailErr(t, "read dispositions", err)
		if task.MergeStatus != api.WorkerMergeStatusMerged || len(dispositions) != 1 || dispositions[0].ChangeState != workerrecords.ChangeLanded {
			t.Fatalf("%s is %s with %+v", w.session, task.MergeStatus, dispositions)
		}
	}
	if order := h.order(t); len(order) != 1 || order[h.handle(t, apart)].Position == nil {
		t.Fatalf("only the unrelated result still waits: %+v", order)
	}
}

// A result that only merges cleanly first is ordered before the other without
// holding it back, whether or not anyone looked, and by the project as it is.
func TestHowResultsMergeOrdersWithoutBlocking(t *testing.T) {
	h := newHost(t)
	one, two := h.hire(t, "one"), h.hire(t, "two")
	for _, w := range []*hired{one, two} {
		h.start(t, w, nil)
		write(t, h.edit(t, w, "root-a", "main.go"), "package main // "+w.session+"\n")
		h.finish(t, w)
	}
	order := h.order(t)
	for _, pair := range [][2]*hired{{one, two}, {two, one}} {
		row, rival := order[h.handle(t, pair[0])], h.handle(t, pair[1])
		if text(row.OrderKind) != string(api.WorkerPromoteOrderCleanIfFirst) || text(row.Before) != `["`+rival+`"]` || text(row.After) != "[]" {
			t.Fatalf("%s reads %+v", pair[0].session, row)
		}
		if row.Position == nil || text(row.BlockedBy) != "[]" || row.Reason != nil || row.Promotable != 1 {
			t.Fatalf("something holds back %+v", row)
		}
	}
	_, err := h.merge.PreviewForSession(t.Context(), coordinator, two.task.ID, "", nil)
	testutil.FailErr(t, "preview", err)
	if looked := h.order(t); !reflect.DeepEqual(looked, order) {
		t.Fatalf("a preview changed the order from %+v to %+v", order, looked)
	}
	write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main // someone else\n")
	if now := h.order(t)[h.handle(t, two)]; text(now.OrderKind) == string(api.WorkerPromoteOrderCleanIfFirst) || text(now.Before) != "[]" {
		t.Fatalf("the project moved on and the result still reads %+v", now)
	}
}

// A result that rewrites what it was built on still lands after it, and never
// competes with its worker's own earlier round.
func TestAResultNeverLandsBeforeWhatItCarries(t *testing.T) {
	h := newHost(t)
	base, child := h.hire(t, "base"), h.hire(t, "child")
	edit := func(w, on *hired, text string) {
		t.Helper()
		h.start(t, w, on)
		write(t, h.edit(t, w, "root-a", "main.go"), "package main // "+text+"\n")
		h.finish(t, w)
	}
	edit(base, nil, "base")
	edit(child, base, "child")
	edit(child, nil, "child again")
	out, err := h.merge.PreviewForSession(t.Context(), coordinator, child.task.ID, "", nil)
	testutil.FailErr(t, "preview", err)
	row := h.order(t)[h.handle(t, child)]
	if len(out.BlockedBy)+len(out.PromoteAfter) != 0 || text(row.Before) != "[]" || text(row.After) != `["`+h.handle(t, base)+`"]` || row.Position == nil || *row.Position != 2 {
		t.Fatalf("the child reads %+v from a preview with blocked_by %v and promote_after %v", row, out.BlockedBy, out.PromoteAfter)
	}
}

// A worker reads the results it was built on by name, and of any other only
// that its own place depends on one.
func TestAWorkerNamesOnlyItsOwnLineage(t *testing.T) {
	h := newHost(t)
	base, child, rival := h.hire(t, "base"), h.hire(t, "child"), h.hire(t, "rival")
	h.round(t, base, nil, h.finish)
	h.start(t, child, base)
	h.start(t, rival, nil)
	for _, w := range []*hired{child, rival} {
		write(t, h.edit(t, w, "root-a", "main.go"), "package main // "+w.session+"\n")
		h.finish(t, w)
	}
	own := func() recordrelations.PromotionOrderRow {
		t.Helper()
		mine := rows(t, h.readers(child.session).PromotionOrder)
		if len(mine) != 1 || mine[0].OverlayId != h.handle(t, child) {
			t.Fatalf("a worker reads %+v", mine)
		}
		return mine[0]
	}
	if row := own(); text(row.After) != `["`+h.handle(t, base)+`"]` {
		t.Fatalf("a stacked worker reads %+v", row)
	}
	if row, whole := own(), h.order(t)[h.handle(t, child)]; row.Before != nil || text(whole.Before) != `["`+h.handle(t, rival)+`"]` {
		t.Fatalf("a worker reads %+v where the coordinator reads %+v", row, whole)
	}
}

// Over random rounds, stacks, rejections, shelvings, landings, previews, shared
// files and changes to the project, a result lands exactly when it reads as
// promotable, and with exactly the results its row puts first, or earlier
// rounds of those.
func TestTheOrderSaysWhatEveryLandingDoes(t *testing.T) {
	for seed := range uint64(6) {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			h, rng := newHost(t), rand.New(rand.NewPCG(seed, 25))
			shared := filepath.Join(h.roots["root-a"], "shared.txt")
			write(t, shared, "a\nb\nc\nd\ne\nf\ng\nh\n")
			// begin has a worker change a file of its own, and now and then the shared one.
			begin := func(w, base *hired) {
				t.Helper()
				h.start(t, w, base)
				write(t, h.edit(t, w, "root-a", w.session+".go"), "package changed // "+w.task.ID+"\n")
				if rng.IntN(2) == 0 {
					h.editLine(t, h.edit(t, w, "root-a", "shared.txt"), rng)
				}
			}
			var workers []*hired
			running := map[*hired]bool{}
			free := func() (out []*hired) {
				for _, w := range workers {
					if !running[w] {
						out = append(out, w)
					}
				}
				return out
			}
			for step := range 40 {
				switch roll := rng.IntN(13); {
				case len(workers) < 2 || roll == 0 && len(workers) < 5:
					var base *hired
					if idle := free(); len(idle) > 0 && rng.IntN(3) > 0 {
						// A worker starts only on a result that can still land.
						if on := idle[rng.IntN(len(idle))]; h.order(t)[h.handle(t, on)].Promotable == 1 {
							base = on
						}
					}
					w := h.hire(t, fmt.Sprintf("w%d", len(workers)))
					begin(w, base)
					h.finish(t, w)
					workers = append(workers, w)
				case roll < 4:
					if idle := free(); len(idle) > 0 {
						w := idle[rng.IntN(len(idle))]
						if h.rebasing(t, w) {
							continue
						}
						begin(w, nil)
						running[w] = true
					}
				case roll < 6:
					for _, w := range workers {
						if running[w] {
							h.finish(t, w)
							delete(running, w)
							break
						}
					}
				case roll == 6:
					if idle := free(); len(idle) > 0 {
						// The merge service refuses what cannot be rejected.
						_, _ = h.merge.RejectOverlay(t.Context(), coordinator, idle[rng.IntN(len(idle))].task.ID, "no")
					}
				case roll == 7:
					for handle, row := range h.order(t) {
						if row.Reason == nil {
							_, err := h.records.SetChange(t.Context(), h.actor(), workerrecords.Op{ID: fmt.Sprintf("shelve-%d", step)}, handle,
								workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "not now"})
							testutil.FailErr(t, "shelve", err)
							break
						}
					}
				case roll < 10:
					if idle := free(); len(idle) > 0 {
						// The merge service refuses what cannot be previewed.
						_, _ = h.merge.PreviewForSession(t.Context(), coordinator, idle[rng.IntN(len(idle))].task.ID, "", nil)
					}
				case roll == 10:
					h.editLine(t, shared, rng)
				default:
					h.landOne(t, rng)
				}
			}
		})
	}
}

// landOne checks every row against the promotion, landing one of those it takes.
func (h *host) landOne(t *testing.T, rng *rand.Rand) {
	t.Helper()
	before := h.order(t)
	handles := slices.Sorted(maps.Keys(before))
	rng.Shuffle(len(handles), func(i, j int) { handles[i], handles[j] = handles[j], handles[i] })
	for _, handle := range handles {
		row := before[handle]
		if row.Promotable == 0 {
			if err := h.land(t, handle); err == nil {
				t.Fatalf("%s landed and reads %+v", handle, row)
			}
		}
	}
	at := slices.IndexFunc(handles, func(handle string) bool { return before[handle].Promotable == 1 })
	if at < 0 {
		return
	}
	row := before[handles[at]]
	if err := h.land(t, handles[at]); err != nil {
		t.Fatalf("%+v did not land: %v", row, err)
	}
	// lands are the workers whose results the row says land with it.
	lands := map[string]bool{h.worker[text(row.TaskId)]: false}
	for _, handle := range handlesIn(t, row.After) {
		lands[h.worker[text(before[handle].TaskId)]] = false
	}
	after := h.order(t)
	for handle, was := range before {
		if _, waits := after[handle]; waits {
			continue
		}
		worker := h.worker[text(was.TaskId)]
		if _, named := lands[worker]; !named {
			t.Fatalf("%+v landed with %+v, which does not name its worker", was, row)
		}
		lands[worker] = true
	}
	for worker, landed := range lands {
		if !landed {
			t.Fatalf("%+v names %s, of which nothing landed", row, worker)
		}
	}
}

// A result the host cannot read is never one that changed nothing, and is read
// again once it can be.
func TestAnUnreadableResultIsNotAnEmptyOne(t *testing.T) {
	h := newHost(t)
	one, two := h.hire(t, "one"), h.hire(t, "two")
	for _, w := range []*hired{one, two} {
		h.start(t, w, nil)
		write(t, h.edit(t, w, "root-a", "main.go"), "package main // "+w.session+"\n")
		h.finish(t, w)
	}
	store := h.stored(t, one)
	testutil.FailErr(t, "hide stored results", os.Rename(store, store+".away"))
	readers := h.readers(coordinator)
	lost, read := h.handle(t, one), h.handle(t, two)
	paths, missingPaths := listed(t, readers.OverlayPaths)
	conflicts, missingConflicts := listed(t, readers.OverlayConflicts)
	_, missingOverlaps := listed(t, readers.OverlayOverlaps)
	for relation, gaps := range map[string][]recordrelations.Incomplete{"paths": missingPaths, "conflicts": missingConflicts, "overlaps": missingOverlaps} {
		if len(gaps) != 1 || gaps[0].Subject != lost {
			t.Errorf("%s with an unreadable result miss %+v", relation, gaps)
		}
	}
	// Its worker's report still names the file, and not how it changed.
	kinds := map[string]string{}
	for _, row := range paths {
		if kinds[row.OverlayId] = row.ChangeKind; (row.Complete == 1) != (row.OverlayId == read) {
			t.Errorf("%+v says it is complete", row)
		}
	}
	if len(paths) != 2 || kinds[read] != string(session.ChangeModified) || kinds[lost] != string(session.ChangeUnknown) {
		t.Errorf("the results change %+v", paths)
	}
	for _, row := range conflicts {
		if (row.Complete == 1) != (row.OverlayId == read) {
			t.Errorf("%+v says it is complete", row)
		}
	}
	// What it changes is not known, so neither is whether the other must land first.
	orders, _ := listed(t, readers.PromotionOrder)
	at := slices.IndexFunc(orders, func(row recordrelations.PromotionOrderRow) bool { return row.OverlayId == read })
	if at < 0 {
		t.Fatalf("the order leaves out %s: %+v", read, orders)
	}
	order := orders[at]
	if text(order.OrderKind) != string(api.WorkerPromoteOrderSequential) || order.Promotable != 1 {
		t.Errorf("beside an unreadable result, the other is ordered %+v", order)
	}
	if len(conflicts) != 2 {
		t.Errorf("the results conflict on %+v", conflicts)
	}
	testutil.FailErr(t, "restore stored results", os.Rename(store+".away", store))
	if shared := rows(t, readers.OverlayOverlaps); len(shared) != 1 || shared[0].OverlayCount != 2 || shared[0].Complete != 1 {
		t.Fatalf("results that can be read again share %+v", shared)
	}
}

// A result the host cannot read counts where its worker's report names a file,
// and the overlaps say that more may exist. A worker is never told whose result that is.
func TestOverlapsSurviveAnotherUnreadableResult(t *testing.T) {
	h := newHost(t)
	one, two, broken := h.hire(t, "one"), h.hire(t, "two"), h.hire(t, "broken")
	for _, w := range []*hired{one, two, broken} {
		h.start(t, w, nil)
		write(t, h.edit(t, w, "root-a", "main.go"), "package main // "+w.session+"\n")
		h.finish(t, w)
	}
	store := h.stored(t, broken)
	testutil.FailErr(t, "lose a stored result", os.Rename(store, store+".away"))
	for reader, subject := range map[string]string{coordinator: h.handle(t, broken), one.session: "", broken.session: h.handle(t, broken)} {
		shared, gaps := listed(t, h.readers(reader).OverlayOverlaps)
		if _, order := listed(t, h.readers(reader).PromotionOrder); !slices.Equal(order, gaps) {
			t.Errorf("%s reads an order that misses %+v and overlaps that miss %+v", reader, order, gaps)
		}
		if len(gaps) != 1 || gaps[0].Subject != subject || gaps[0].Count != 1 {
			t.Errorf("%s reads overlaps that miss %+v, want %q", reader, gaps, subject)
		}
		if len(shared) != 1 || shared[0].OverlayCount != 3 || shared[0].Complete != 0 {
			t.Errorf("%s reads overlaps %+v", reader, shared)
		}
	}
}

// A statement that asks for a value of any column gets every row that has it, so a
// row that is listed can also be looked up and joined on.
func TestEveryListedRowIsFoundByItsColumns(t *testing.T) {
	h := newHost(t)
	base, child, rival := h.hire(t, "base"), h.hire(t, "child"), h.hire(t, "rival")
	h.round(t, base, nil, h.finish)
	h.round(t, child, base, h.finish)
	for _, w := range []*hired{rival, h.hire(t, "other")} {
		h.start(t, w, nil)
		write(t, h.edit(t, w, "root-a", "main.go"), "package main // "+w.session+"\n")
		write(t, h.edit(t, w, "root-a", "new/moved.go"), "package moved\n")
		testutil.FailErr(t, "move", os.Remove(h.edit(t, w, "root-a", "old/moved.go")))
		h.finish(t, w)
	}
	h.round(t, h.hire(t, "unfinished"), nil, h.partial)
	elsewhere := []recordrelations.Name{
		// The workers' own records answer these.
		recordrelations.Workers, recordrelations.WorkerRounds, recordrelations.WorkerReports, recordrelations.WorkerPaths,
		// It lists what it is asked to land, and nothing without that.
		recordrelations.ResultPreview,
	}
	// filled are the columns that a row has a value in.
	filled := map[string]bool{}
	var relations []recordrelations.Relation
	for _, relation := range recordrelations.All() {
		if (relation.Owner == "workers" || relation.Owner == "worker_merge") && !slices.Contains(elsewhere, relation.Name) {
			relations = append(relations, relation)
		}
	}
	for actor, sessionID := range map[string]string{
		"coordinator": coordinator, "worker built on another": child.session, "worker with a rival": rival.session,
		"worker without a workspace": h.hire(t, "waiting").session,
	} {
		readers := h.readers(sessionID)
		for _, relation := range relations {
			all, missing, err := readers.Read(t.Context(), relation.Name, recordrelations.Request{})
			testutil.FailErr(t, "read "+string(relation.Name), err)
			for at, column := range relation.Columns {
				for _, row := range all {
					if row[at] == nil {
						continue
					}
					filled[string(relation.Name)+"."+column] = true
					got, gaps, err := readers.Read(t.Context(), relation.Name, recordrelations.Request{Equal: map[string]any{column: row[at]}})
					testutil.FailErr(t, "look up in "+string(relation.Name), err)
					other := func(r []any) bool { return r[at] != row[at] }
					if want, got := slices.DeleteFunc(slices.Clone(all), other), slices.DeleteFunc(got, other); !reflect.DeepEqual(got, want) {
						t.Errorf("%s: %s with %s = %v reads %v, want %v", actor, relation.Name, column, row[at], got, want)
					}
					if len(missing) == 0 && len(gaps) != 0 {
						t.Errorf("%s: %s with %s = %v misses %+v, and the whole list misses nothing", actor, relation.Name, column, row[at], gaps)
					}
				}
			}
		}
	}
	for _, relation := range relations {
		for _, column := range relation.Columns {
			if !filled[string(relation.Name)+"."+column] {
				t.Errorf("no row has a value in %s.%s, so nothing was looked up by it", relation.Name, column)
			}
		}
	}
}

// A statement about one result does not open what the others stored.
func TestAStatementReadsOnlyTheResultItNames(t *testing.T) {
	h := newHost(t)
	base, child := h.hire(t, "base"), h.hire(t, "child")
	h.round(t, base, nil, h.finish)
	h.round(t, child, base, h.finish)
	handle := h.handle(t, child)
	h.source.Promotion = storing{h.source.Promotion, func(_ context.Context, task *api.WorkerTask, _ []projectroot.RootRef, _ string) ([]overlayplan.Path, bool, error) {
		t.Errorf("a statement about %s opened what %s stored", child.task.ID, task.ID)
		return nil, false, nil
	}}
	rows, gaps, err := h.readers(coordinator).OverlayPaths(t.Context(), recordrelations.Request{Equal: map[string]any{"overlay_id": handle}})
	testutil.FailErr(t, "read one result", err)
	if len(rows) == 0 || len(gaps) != 0 {
		t.Errorf("one result reads %+v, missing %+v", rows, gaps)
	}
}
