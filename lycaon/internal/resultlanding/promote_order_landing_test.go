package resultlanding

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// storedResults makes results that are stored as checkpoints and lands them on
// one project for real.
type storedResults struct {
	store   *checkpoint.Store
	project string
	landed  map[string]checkpoint.FileMerge
}

const orderedFile = "shared.txt"

func (s *storedResults) hold(t *testing.T, version checkpoint.FileVersion) {
	t.Helper()
	file := filepath.Join(s.project, orderedFile)
	testutil.FailErr(t, "clear project file", os.RemoveAll(file))
	if version.Exists {
		testutil.FailErr(t, "write project file", os.WriteFile(file, version.Body, 0o644))
	}
}

func (s *storedResults) publish(t *testing.T, id string, before, after checkpoint.FileVersion) api.WorkerTask {
	t.Helper()
	origin, branch := t.TempDir(), filepath.Join(t.TempDir(), "branch")
	if before.Exists {
		testutil.FailErr(t, "write origin", os.WriteFile(filepath.Join(origin, orderedFile), before.Body, 0o644))
	}
	testutil.FailErr(t, "create branch folder", os.MkdirAll(branch, 0o755))
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: id, BackingDir: t.TempDir(),
		Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: origin, IsPrimary: true}},
	})
	testutil.FailErr(t, "open view", err)
	defer func() { _ = core.ReleaseView() }()
	at := layeredfs.QualifiedPath{RootID: "primary", Rel: orderedFile}
	if after.Exists {
		_, err = core.WriteFile(at, after.Body, 0o644)
	} else {
		err = core.RemoveAll(at)
	}
	testutil.FailErr(t, "change file", err)
	publisher, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{Core: core, Store: s.store, WorkerID: id, TaskID: id, ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(t, "open publisher", err)
	_, err = publisher.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "cp-" + id, Trigger: checkpoint.TriggerWorkerCompletion})
	testutil.FailErr(t, "publish "+id, err)
	bindRecoveryCheckpoint(t, branch, s.project, s.store, "cp-"+id)
	return api.WorkerTask{
		ID: id, ParentSessionID: "chat", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: s.project, WorkspaceRoot: branch, WorkspaceRootID: "primary",
		Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
	}
}

// land lands a result on what the project holds and says what that leaves.
func (s *storedResults) land(t *testing.T, result string, task api.WorkerTask, on checkpoint.FileVersion) (checkpoint.FileVersion, bool) {
	t.Helper()
	key := fmt.Sprintf("%s on %v %q", result, on.Exists, on.Body)
	if got, ok := s.landed[key]; ok {
		return got.Result, got.Conflict == ""
	}
	s.hold(t, on)
	_, manifest, promoter, _, err := session.NewTaskCheckpointPromoter(&task, nil, "")
	testutil.FailErr(t, "open "+result, err)
	preview, err := promoter.Preview(t.Context(), checkpoint.PreviewRequest{CheckpointID: manifest.CheckpointID})
	testutil.FailErr(t, "preview "+result, err)
	if len(preview.Conflicts) > 0 {
		s.landed[key] = checkpoint.FileMerge{Conflict: preview.Conflicts[0].Kind}
		return checkpoint.FileVersion{}, false
	}
	txn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "landing"})
	testutil.FailErr(t, "begin", err)
	_, err = txn.ApplyCheckpoint(t.Context(), promoter, checkpoint.ApplyRequest{TransactionID: "tx-" + uuid.NewString(), Preview: preview})
	testutil.FailErr(t, "land "+result, err)
	testutil.FailErr(t, "commit "+result, txn.Commit())
	left := checkpoint.FileVersion{}
	left.Body, err = os.ReadFile(filepath.Join(s.project, orderedFile))
	if left.Exists = err == nil; os.IsNotExist(err) {
		err = nil
	}
	testutil.FailErr(t, "read what "+result+" left", err)
	s.landed[key] = checkpoint.FileMerge{Result: left}
	return left, true
}

// landingAdvice checks an order against what landing the results that way does.
type landingAdvice struct {
	held checkpoint.FileVersion
	// clean reports that the result lands on held.
	clean  bool
	rivals []int
	names  map[string]int
	lands  func(rival int, on checkpoint.FileVersion) (checkpoint.FileVersion, bool)
	result func(on checkpoint.FileVersion) bool
}

// inTurn lands the rivals on held, and stops at one that does not land.
func (a landingAdvice) inTurn(rivals ...int) (on checkpoint.FileVersion, ok bool) {
	on, ok = a.held, true
	for _, rival := range rivals {
		if on, ok = a.lands(rival, on); !ok {
			return on, false
		}
	}
	return on, true
}

// wrong says what the order gets wrong, or nothing.
func (a landingAdvice) wrong(order PromotePathOrder) string {
	switch order.Order {
	case api.WorkerPromoteOrderCleanAfter:
		var first []int
		for _, id := range order.PromoteAfter {
			first = append(first, a.names[id])
		}
		if on, ok := a.inTurn(first...); !ok {
			return "the others do not land in that order"
		} else if a.clean || !a.result(on) {
			return "it does not go from conflict to clean"
		}
	case api.WorkerPromoteOrderCleanIfFirst:
		for _, id := range order.BlockedBy {
			if on, ok := a.inTurn(a.names[id]); !ok || !a.clean || a.result(on) {
				return "it does not go from clean to conflict after " + id
			}
		}
	case api.WorkerPromoteOrderIndependent:
		for _, rivals := range [][]int{a.rivals[:1], a.rivals[1:], a.rivals, {a.rivals[1], a.rivals[0]}} {
			if on, ok := a.inTurn(rivals...); ok && a.result(on) != a.clean {
				return "landing others first changes whether it is clean"
			}
		}
	case api.WorkerPromoteOrderSequential:
		if len(order.PromoteAfter) > 0 || order.PromoteOrderNote == "" {
			return "an order that is not known must say so and put no result first"
		}
		for _, id := range order.BlockedBy {
			if on, ok := a.inTurn(a.names[id]); !ok || !a.clean || a.result(on) {
				return "it does not go from clean to conflict after " + id
			}
		}
		on := a.held
		for _, rival := range a.rivals {
			if next, ok := a.lands(rival, on); ok {
				on = next
			}
			if !a.clean && a.result(on) {
				return "it merges once the others landed in turn"
			}
		}
	default:
		return "that order is not declared"
	}
	return ""
}

// The order a preview gives must hold when the results land that way. Every case
// is judged by landing stored results on the project for real.
func TestPromotionOrderHoldsWhenTheResultsLand(t *testing.T) {
	store, err := checkpoint.NewStore(t.TempDir())
	testutil.FailErr(t, "open store", err)
	s := &storedResults{store: store, project: t.TempDir(), landed: map[string]checkpoint.FileMerge{}}
	file := func(body string) checkpoint.FileVersion {
		return checkpoint.FileVersion{Exists: true, Body: []byte(body)}
	}
	lines := func(a, b, c string) string { return a + "\nkept\n" + b + "\nkept\n" + c + "\n" }
	origin := file(lines("base", "base", "base"))
	gone := checkpoint.FileVersion{}

	type made struct {
		name string
		left checkpoint.FileVersion
	}
	changes := []made{
		{"changes the end", file(lines("base", "base", "result"))},
		{"changes the start", file(lines("result", "base", "base"))},
		{"changes start and middle", file(lines("result", "result", "base"))},
		{"inserts at the top", file("inserted\n" + lines("base", "base", "base"))},
		{"cuts the end", file("base\nkept\nbase\n")},
		{"deletes the file", gone},
		{"empties the file", file("")},
	}
	changed := []made{
		{"undoes the start", file(lines("base", "project", "base"))},
		{"undoes the middle", file(lines("project", "base", "base"))},
		{"undoes both", file(lines("base", "base", "base"))},
		{"agrees at the start", file(lines("result", "project", "base"))},
		{"changes the end", file(lines("project", "project", "rival"))},
		{"undoes both and changes the end", file(lines("base", "base", "rival"))},
		{"inserts at the top", file("rival\n" + lines("project", "project", "base"))},
		{"cuts the end", file("project\nkept\nproject\n")},
		{"deletes the file", gone},
		{"empties the file", file("")},
		{"makes it binary", file("\x00\x01\x02")},
		{"cannot be read", file("the store has lost this\n")},
	}
	removed := []made{
		{"brings the file back", origin},
		{"brings the file back changed", file(lines("base", "base", "rival"))},
		{"creates another text", file("rival\n")},
		{"cannot be read", file("the store has lost this too\n")},
	}
	var results []api.WorkerTask
	for i, change := range changes {
		results = append(results, s.publish(t, fmt.Sprintf("result-%d", i), origin, change.left))
	}
	var held checkpoint.FileVersion
	var others []made
	var rivals []api.WorkerTask
	var lost int
	// against has the project hold one version, and results made on it that change it.
	against := func(name string, project checkpoint.FileVersion, made []made) {
		held, others, rivals, lost = project, made, nil, len(made)-1
		for i, change := range others {
			rivals = append(rivals, s.publish(t, fmt.Sprintf("%s-%d", name, i), held, change.left))
		}
		manifest, err := store.LoadManifest("cp-" + rivals[lost].ID)
		testutil.FailErr(t, "load manifest", err)
		testutil.FailErr(t, "lose content", os.Remove(store.BlobPath(manifest.Entries[0].Final.SHA256)))
	}

	svc := &MergeService{}
	seen := map[api.WorkerPromoteOrderKind]int{}
	judge := func(result int, pair [2]int) {
		task, names := results[result], map[string]int{}
		open := []api.WorkerTask{task}
		lineage := []resultlineage.Result{{JobID: task.ID, Status: task.MergeStatus}}
		for i, rival := range pair {
			job := rivals[rival]
			job.ID = fmt.Sprintf("%d-%s", i, job.ID)
			names[job.ID] = rival
			open, lineage = append(open, job), append(lineage, resultlineage.Result{JobID: job.ID, Status: job.MergeStatus})
		}
		title := fmt.Sprintf("%s, with one that %s and one that %s", changes[result].name, others[pair[0]].name, others[pair[1]].name)
		lands := func(rival int, on checkpoint.FileVersion) (checkpoint.FileVersion, bool) {
			if rival == lost {
				return checkpoint.FileVersion{}, false
			}
			return s.land(t, rivals[rival].ID, rivals[rival], on)
		}
		_, clean := s.land(t, task.ID, task, held)
		s.hold(t, held)
		chat := ChatResults{SessionID: "chat", Lineage: resultlineage.New(lineage, nil), open: &openResults{judging: true, read: true, tasks: open}}
		got, err := svc.reader().assessMerge(t.Context(), chat, &task, []string{orderedFile}, "")
		testutil.FailErr(t, "judge "+title, err)
		// A result that cannot be read never lands, so it orders nothing.
		if pair == [2]int{lost, lost} && len(got.PathOrders) == 0 && (len(got.Conflicts) == 0) == clean {
			return
		}
		if (len(got.Conflicts) == 0) != clean || len(got.PathOrders) != 1 {
			t.Fatalf("%s: judged %+v, and landing it now succeeds = %v", title, got, clean)
		}
		order := got.PathOrders[0]
		seen[order.Order]++
		advice := landingAdvice{
			held: held, clean: clean, rivals: pair[:], names: names, lands: lands,
			result: func(on checkpoint.FileVersion) bool { _, ok := s.land(t, task.ID, task, on); return ok },
		}
		if why := advice.wrong(order); why != "" {
			t.Errorf("%s: %+v, but %s", title, order, why)
		}
	}
	every := func() {
		for result := range results {
			for first := range rivals {
				for second := range rivals {
					judge(result, [2]int{first, second})
				}
			}
		}
	}
	against("rival", file(lines("project", "project", "base")), changed)
	every()
	against("maker", gone, removed)
	every()
	for _, order := range []api.WorkerPromoteOrderKind{
		api.WorkerPromoteOrderCleanAfter, api.WorkerPromoteOrderCleanIfFirst, api.WorkerPromoteOrderIndependent, api.WorkerPromoteOrderSequential,
	} {
		if seen[order] == 0 {
			t.Errorf("no case ended as %s", order)
		}
	}
}

// One file that must land before another result does not hide a file whose order
// could not be worked out.
func TestAFileWithoutAnOrderShowsInTheOrderOfTheResult(t *testing.T) {
	trial := orderTrial{
		siblings: map[string][]string{"first.txt": {"breaks"}, "open.txt": {"unread"}},
		unknown:  map[string]bool{"unread": true},
		breaks:   map[string][]string{"first.txt": {"breaks"}},
		order:    ResultOrder{Before: []string{"breaks"}},
	}
	rows, whole := trial.settle([]string{"first.txt", "open.txt"}, nil)
	if whole.Kind != api.WorkerPromoteOrderSequential || !slices.Equal(whole.Before, []string{"breaks"}) {
		t.Errorf("the whole result is ordered %+v, and its files %+v", whole, rows)
	}
}

// Results that change more than one composition holds are refused with how much
// that is, whichever of them goes over.
func TestComposingTooMuchSaysHowMuch(t *testing.T) {
	store, err := checkpoint.NewStore(t.TempDir())
	testutil.FailErr(t, "open store", err)
	s := &storedResults{store: store, project: t.TempDir()}
	base := checkpoint.FileVersion{Exists: true, Body: []byte("base\n")}
	first := s.publish(t, "first", base, checkpoint.FileVersion{Exists: true, Body: []byte("first\n")})
	second := s.publish(t, "second", base, checkpoint.FileVersion{Exists: true, Body: []byte("first\n")})
	s.hold(t, base)
	open := promotionstate.OpenResults{
		SessionID: "chat", Tasks: []api.WorkerTask{first, second}, Files: promotionstate.Landings,
		Shelved: func(string) bool { return false },
		Lineage: resultlineage.New([]resultlineage.Result{{JobID: first.ID, Status: first.MergeStatus}, {JobID: second.ID, Status: second.MergeStatus}}, nil),
	}
	allowed := composedLimits
	t.Cleanup(func() { composedLimits = allowed })
	jobs := []string{first.ID, second.ID}
	for name, c := range map[string]struct {
		limit checkpoint.CompositionLimits
		job   string
		files int
		bytes int64
	}{
		"files":           {checkpoint.CompositionLimits{Files: 1, Bytes: 100}, second.ID, 2, 12},
		"bytes":           {checkpoint.CompositionLimits{Files: 10, Bytes: 11}, second.ID, 2, 12},
		"the first alone": {checkpoint.CompositionLimits{Files: 10, Bytes: 5}, first.ID, 1, 6},
	} {
		composedLimits = c.limit
		_, err := (&MergeService{}).Compose(t.Context(), open, jobs)
		var refused *promotionstate.ComposeRefusedError
		if !errors.As(err, &refused) || refused.Reason != promotionstate.ComposeTooLarge || refused.JobID != c.job ||
			refused.Count != c.files || refused.Limit != c.limit.Files || refused.Bytes != c.bytes || refused.MaxBytes != c.limit.Bytes {
			t.Errorf("over the limit of %s: %+v, %v", name, refused, err)
		}
	}
	composedLimits = checkpoint.CompositionLimits{Files: 2, Bytes: 12}
	if out, err := (&MergeService{}).Compose(t.Context(), open, jobs); err != nil || len(out.Results) != 2 {
		t.Errorf("at the limit: %+v, %v", out, err)
	}
}
