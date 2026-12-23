package resultrelations_test

import (
	"context"
	"errors"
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
	service := workerops.Service{Reader: workerops.NewReader(h.records, h.services.Tasks, h.decisions, nil)}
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
		"stopped, which keeps nothing to land": {settled: true, arrange: func(t *testing.T, h *host) (string, string) {
			w := h.hire(t, "one")
			h.round(t, w, nil, h.stop)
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
		"its worker runs again": {reason: overlayplan.ReasonWorkerRunning, arrange: func(t *testing.T, h *host) (string, string) {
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
			row, ok := h.order(t)[handle]
			if ok == tc.settled {
				t.Fatalf("%s has a row: %v, in %+v", handle, ok, h.order(t))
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
	edit(child, base, "child again")
	out, err := h.merge.PreviewForSession(t.Context(), coordinator, child.task.ID, "", nil)
	testutil.FailErr(t, "preview", err)
	row := h.order(t)[h.handle(t, child)]
	if len(out.BlockedBy)+len(out.PromoteAfter) != 0 || text(row.Before) != "[]" || text(row.After) != `["`+h.handle(t, base)+`"]` || row.Position == nil || *row.Position != 2 {
		t.Fatalf("the child reads %+v from a preview with blocked_by %v and promote_after %v", row, out.BlockedBy, out.PromoteAfter)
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
	if len(paths) != 1 || paths[0].OverlayId != read || paths[0].Complete != 1 || len(conflicts) != 1 || conflicts[0].OverlayId != read || conflicts[0].Complete != 1 {
		t.Errorf("the readable result changes %+v and conflicts on %+v", paths, conflicts)
	}
	testutil.FailErr(t, "restore stored results", os.Rename(store+".away", store))
	if shared := rows(t, readers.OverlayOverlaps); len(shared) != 1 || shared[0].OverlayCount != 2 || shared[0].Complete != 1 {
		t.Fatalf("results that can be read again share %+v", shared)
	}
}

// A result the host cannot read leaves the overlaps it does know, and says that
// more may exist. A worker is never told whose result that is.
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
		if known := reader != broken.session; known != (len(shared) == 1) || known && (shared[0].OverlayCount != 2 || shared[0].Complete != 0) {
			t.Errorf("%s reads overlaps %+v", reader, shared)
		}
	}
}

// Asking for one result or workspace answers what filtering every row would.
func TestARelationReadsOnlyWhatIsAsked(t *testing.T) {
	h := newHost(t)
	base, child := h.hire(t, "base"), h.hire(t, "child")
	h.round(t, base, nil, h.finish)
	h.round(t, child, base, h.finish)
	readers := h.readers(coordinator)
	sameWhenAsked(t, readers.OverlayPaths, "overlay_id", func(r recordrelations.OverlayPathsRow) string { return r.OverlayId })
	sameWhenAsked(t, readers.PromotionOrder, "overlay_id", func(r recordrelations.PromotionOrderRow) string { return r.OverlayId })
	sameWhenAsked(t, readers.OverlayConflicts, "overlay_id", func(r recordrelations.OverlayConflictsRow) string { return r.OverlayId })
	sameWhenAsked(t, readers.Workspaces, "workspace_id", func(r recordrelations.WorkspacesRow) string { return r.WorkspaceId })
	own := h.readers(child.session)
	sameWhenAsked(t, own.IncludedResults, "workspace_id", func(r recordrelations.IncludedResultsRow) string { return r.WorkspaceId })

	// An unread result is not read for a statement about another.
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

func sameWhenAsked[Row any](t *testing.T, read func(context.Context, recordrelations.Request) ([]Row, []recordrelations.Incomplete, error), column string, key func(Row) string) {
	t.Helper()
	all := rows(t, read)
	if len(all) == 0 {
		t.Fatalf("%T has no rows to compare", all)
	}
	for _, row := range append(slices.Clone(all), *new(Row)) {
		want := slices.DeleteFunc(slices.Clone(all), func(r Row) bool { return key(r) != key(row) })
		got, _, err := read(t.Context(), recordrelations.Request{Equal: map[string]any{column: key(row)}})
		testutil.FailErr(t, "read filtered relation", err)
		if len(got) != len(want) || len(got) > 0 && !reflect.DeepEqual(got, want) {
			t.Fatalf("%s = %q reads %+v, want %+v", column, key(row), got, want)
		}
	}
}
