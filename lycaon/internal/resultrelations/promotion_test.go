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
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/resultrelations"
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

// Every state a result can wait in reads as promotable exactly when the
// promotion lands it, and has a place or a reason.
func TestPromotableIsWhatThePromotionAccepts(t *testing.T) {
	unreadable := func(t *testing.T, h *host, w *hired) {
		t.Helper()
		testutil.FailErr(t, "remove stored result", os.RemoveAll(h.stored(t, w)))
	}
	for name, tc := range map[string]struct {
		// arrange returns the result asked about and what holds it back.
		arrange func(t *testing.T, h *host) (handle, blockedBy string)
		// settled reports a result with nothing left to land, which has no row.
		settled    bool
		promotable bool
		reason     overlayplan.Reason
	}{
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
		t.Run(name, func(t *testing.T) {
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
			if ok && ((row.Promotable == 1) != tc.promotable || text(row.Reason) != string(tc.reason) || (row.Position != nil) != (tc.reason == "") || text(row.BlockedBy) != want) {
				t.Fatalf("%s reads promotable=%d position=%v reason=%q blocked_by=%s, want %v, %q, %s",
					handle, row.Promotable, row.Position, text(row.Reason), text(row.BlockedBy), tc.promotable, tc.reason, want)
			}
			if err := h.land(t, handle); (err == nil) != tc.promotable {
				t.Fatalf("promotable=%d and the promotion says %v", row.Promotable, err)
			}
		})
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

// What a preview puts after a result is never what holds that result back, and
// counts only while the project is as the preview read it.
func TestAPreviewOrdersWithoutBlocking(t *testing.T) {
	h := newHost(t)
	one, two := h.hire(t, "one"), h.hire(t, "two")
	for _, w := range []*hired{one, two} {
		h.start(t, w, nil)
		write(t, h.edit(t, w, "root-a", "main.go"), "package main // "+w.session+"\n")
		h.finish(t, w)
	}
	_, err := h.merge.PreviewForSession(t.Context(), coordinator, two.task.ID, "", nil)
	testutil.FailErr(t, "preview", err)
	order := h.order(t)
	first, second := order[h.handle(t, two)], order[h.handle(t, one)]
	if text(first.Before) != `["`+second.OverlayId+`"]` || text(first.After) != "[]" {
		t.Fatalf("the previewed result reads %+v", first)
	}
	if first.Position == nil || second.Position == nil || *first.Position >= *second.Position {
		t.Fatalf("the preview gives no order: %+v then %+v", first, second)
	}
	for _, row := range order {
		if text(row.BlockedBy) != "[]" || row.Reason != nil || row.Promotable != 1 {
			t.Fatalf("nothing holds back %+v", row)
		}
	}
	// Once the project moved on, what the preview found orders nothing.
	write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main // someone else\n")
	stale := h.order(t)[h.handle(t, two)]
	if first.OrderKind == nil || stale.OrderKind != nil || text(stale.Before) != "[]" || stale.Preview != string(overlayplan.PreviewStale) {
		t.Fatalf("the result reads %+v from a current preview and %+v from a stale one", first, stale)
	}
}

// A result that rewrites what it was built on still lands after it, and never
// competes with its worker's own earlier round.
func TestAPreviewNeverPutsAResultBeforeWhatItCarries(t *testing.T) {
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

// A preview of a whole result counts until the project or a result it was
// compared with changes; a preview of some of its files changes nothing.
func TestAPreviewCountsWhileWhatItReadHolds(t *testing.T) {
	h := newHost(t)
	edit := func(name string, files ...string) *hired {
		t.Helper()
		w := h.hire(t, name)
		h.start(t, w, nil)
		for _, file := range files {
			write(t, h.edit(t, w, "root-a", file), "package main // "+name+"\n")
		}
		h.finish(t, w)
		return w
	}
	preview := func(w *hired, paths ...string) {
		t.Helper()
		_, err := h.merge.PreviewForSession(t.Context(), coordinator, w.task.ID, "", paths)
		testutil.FailErr(t, "preview", err)
	}
	one := edit("one", "main.go", "one.go")
	want := func(when string, state overlayplan.PreviewState) *string {
		t.Helper()
		if row := h.order(t)[h.handle(t, one)]; row.Preview != string(state) {
			t.Fatalf("%s: %+v, want a %s preview", when, row, state)
		}
		row := rows(t, h.readers(one.session).OverlayConflicts)[0]
		return row.PreviewId
	}
	preview(one, "one.go")
	want("part of a result", overlayplan.PreviewNeverComputed)
	preview(one)
	first := want("the whole result", overlayplan.PreviewCurrent)
	preview(one, "one.go")
	if again := want("part of it later", overlayplan.PreviewCurrent); first == nil || again == nil || *first != *again {
		t.Fatalf("a preview of part of a result replaced %v with %v", first, again)
	}
	apart := edit("apart", "sub/apart.go")
	want("an unrelated result arrived", overlayplan.PreviewCurrent)
	for _, named := range []string{"sub/apart.go", "sub"} {
		preview(apart, named)
		if row := h.order(t)[h.handle(t, apart)]; row.Preview != string(overlayplan.PreviewCurrent) {
			t.Fatalf("a preview of %s covers all the result changes: %+v", named, row)
		}
		h.merge.Reconcile.ClearPromotePathStatus(coordinator, apart.task.ID)
	}
	rival := edit("rival", "main.go")
	want("a rival arrived", overlayplan.PreviewStale)
	preview(one)
	want("previewed against the rival", overlayplan.PreviewCurrent)
	_, err := h.merge.RejectOverlay(t.Context(), coordinator, rival.task.ID, "no")
	testutil.FailErr(t, "reject", err)
	want("the rival was rejected", overlayplan.PreviewStale)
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
	_, err := h.merge.PreviewForSession(t.Context(), coordinator, child.task.ID, "", nil)
	testutil.FailErr(t, "preview", err)
	if row, whole := own(), h.order(t)[h.handle(t, child)]; row.Before != nil || text(whole.Before) != `["`+h.handle(t, rival)+`"]` {
		t.Fatalf("a worker reads %+v where the coordinator reads %+v", row, whole)
	}
}

// Over random rounds, stacks, rejections, shelvings and landings, a result
// lands exactly when it reads as promotable, and with exactly the results its
// row puts first, or earlier rounds of those.
func TestTheOrderSaysWhatEveryLandingDoes(t *testing.T) {
	for seed := range uint64(6) {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			h, rng := newHost(t), rand.New(rand.NewPCG(seed, 25))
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
			for step := range 30 {
				switch roll := rng.IntN(10); {
				case len(workers) < 2 || roll == 0 && len(workers) < 5:
					var base *hired
					if idle := free(); len(idle) > 0 && rng.IntN(3) > 0 {
						// A worker starts only on a result that can still land.
						if on := idle[rng.IntN(len(idle))]; h.order(t)[h.handle(t, on)].Promotable == 1 {
							base = on
						}
					}
					w := h.hire(t, fmt.Sprintf("w%d", len(workers)))
					h.round(t, w, base, h.finish)
					workers = append(workers, w)
				case roll < 4:
					if idle := free(); len(idle) > 0 {
						w := idle[rng.IntN(len(idle))]
						h.start(t, w, nil)
						write(t, h.edit(t, w, "root-a", w.session+".go"), "package changed // "+w.task.ID+"\n")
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
	var first []string
	testutil.FailErr(t, "read after", json.Unmarshal([]byte(text(row.After)), &first))
	for _, handle := range first {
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
	_, err := h.merge.PreviewForSession(t.Context(), coordinator, rival.task.ID, "", nil)
	testutil.FailErr(t, "preview", err)
	// The workers' own records answer these.
	elsewhere := []recordrelations.Name{recordrelations.Workers, recordrelations.WorkerRounds, recordrelations.WorkerReports, recordrelations.WorkerPaths}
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

// A statement about one result does not read another.
func TestAStatementReadsOnlyTheResultItNames(t *testing.T) {
	h := newHost(t)
	base, child := h.hire(t, "base"), h.hire(t, "child")
	h.round(t, base, nil, h.finish)
	h.round(t, child, base, h.finish)
	unread := h.source
	failing := base.task.ID
	unread.Roots = func(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef {
		if task.ID == failing {
			t.Fatalf("a statement about %s read %s", child.task.ID, failing)
		}
		return h.source.Roots(ctx, task)
	}
	var readersOfOne recordrelations.Readers
	resultrelations.Bind(&readersOfOne, unread, recordrelations.Topology{SessionID: coordinator})
	_, _, err := readersOfOne.OverlayPaths(t.Context(), recordrelations.Request{Equal: map[string]any{"overlay_id": h.handle(t, child)}})
	testutil.FailErr(t, "read one result", err)
}
