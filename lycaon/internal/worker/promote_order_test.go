package worker_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAssessPromotePaths3WayCleanIfFirstWhenSiblingWouldConflict(t *testing.T) {
	primary := t.TempDir()
	branchA := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-a")
	branchB := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-b")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branchA, 0o755))
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branchB, 0o755))

	body := "a\nb\nc\n"
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(primary, "shared.go"), []byte(body), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(branchA, "shared.go"), []byte("a\nA\nc\n"), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(branchB, "shared.go"), []byte("a\nB\nc\n"), 0o644))

	baseline := map[string]testbaseline.File{
		"shared.go": {Content: body},
	}
	raw := testbaseline.FromFiles(t, "root", baseline)

	taskA := &api.WorkerTask{
		ID:                    "job-a",
		ParentSessionID:       "sess-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkspaceRoot:         branchA,
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"shared.go"}},
		WorkspaceBaselinePath: raw,
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", taskA.WorkspacePath, taskA.WorkspaceRoot)
	taskB := *taskA
	taskB.ID = "job-b"
	taskB.WorkspaceRoot = branchB
	testbaseline.RecordBranch(t, "root", taskB.WorkspacePath, taskB.WorkspaceRoot)

	svc := &worker.MergeService{
		Sessions: overlapSessionLister{tasks: []api.WorkerTask{*taskA, taskB}},
	}
	got, err := worker.AssessPromotePaths3Way(context.Background(), svc, "sess-1", taskA, []string{"shared.go"})
	testutil.FailErr(t, "AssessPromotePaths3Way", err)
	if len(got.Conflicts) != 0 {
		t.Fatalf("conflicts=%v want none", got.Conflicts)
	}
	var order worker.PromotePathOrder
	for _, row := range got.PathOrders {
		if row.Path == "shared.go" {
			order = row
			break
		}
	}
	if order.Order != api.WorkerPromoteOrderCleanIfFirst {
		t.Fatalf("order=%q want clean_if_first", order.Order)
	}
	if len(order.BlockedBy) != 1 || order.BlockedBy[0] != "job-b" {
		t.Fatalf("blocked_by=%v want [job-b]", order.BlockedBy)
	}
}

func TestAssessPromotePaths3WayIndependentWhenLineDistant(t *testing.T) {
	primary := t.TempDir()
	branchA := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-a")
	branchB := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-b")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branchA, 0o755))
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branchB, 0o755))

	body := "a\nb\nc\n"
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(primary, "shared.go"), []byte(body), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(branchA, "shared.go"), []byte("a\nB\nc\n"), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(branchB, "shared.go"), []byte("a\nb\nC\n"), 0o644))

	baseline := map[string]testbaseline.File{
		"shared.go": {Content: body},
	}
	raw := testbaseline.FromFiles(t, "root", baseline)

	taskA := &api.WorkerTask{
		ID:                    "job-a",
		ParentSessionID:       "sess-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkspaceRoot:         branchA,
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"shared.go"}},
		WorkspaceBaselinePath: raw,
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", taskA.WorkspacePath, taskA.WorkspaceRoot)
	taskB := *taskA
	taskB.ID = "job-b"
	taskB.WorkspaceRoot = branchB
	testbaseline.RecordBranch(t, "root", taskB.WorkspacePath, taskB.WorkspaceRoot)

	svc := &worker.MergeService{
		Sessions: overlapSessionLister{tasks: []api.WorkerTask{*taskA, taskB}},
	}
	got, err := worker.AssessPromotePaths3Way(context.Background(), svc, "sess-1", taskA, []string{"shared.go"})
	testutil.FailErr(t, "AssessPromotePaths3Way", err)
	for _, row := range got.PathOrders {
		if row.Path == "shared.go" && row.Order == api.WorkerPromoteOrderCleanIfFirst {
			t.Fatalf("line-distant edits should not be clean_if_first: %+v", row)
		}
	}
}

// The order a preview gives must hold when the results land that way. Every case
// is judged by landing the results on the project for real.
func TestPromotionOrderHoldsWhenTheResultsLand(t *testing.T) {
	const file = "shared.txt"
	project := t.TempDir()
	target := filepath.Join(project, file)
	lines := func(a, b, c string) string { return a + "\nkept\n" + b + "\nkept\n" + c + "\n" }
	origin, held := lines("base", "base", "base"), lines("project", "project", "base")
	restore := func() { testutil.FailErr(t, "write project", os.WriteFile(target, []byte(held), 0o600)) }

	result := func(id, before, after string) api.WorkerTask {
		branch := t.TempDir()
		testutil.FailErr(t, "write result", os.WriteFile(filepath.Join(branch, file), []byte(after), 0o600))
		task := promoteTask(t, project, branch, map[string]testbaseline.File{file: {Content: before}}, []string{file})
		task.ID = id
		return *task
	}
	// assess says whether a result lands on the project as it is now, and what it leaves.
	assess := func(task api.WorkerTask) (string, bool) {
		got, err := worker.AssessPromotePaths3Way(t.Context(), nil, "sess-1", &task, []string{file})
		testutil.FailErr(t, "assess "+task.ID, err)
		if len(got.Conflicts) > 0 {
			return "", false
		}
		if len(got.MergeResults) == 0 {
			content, err := os.ReadFile(target)
			testutil.FailErr(t, "read project", err)
			return string(content), true
		}
		return got.MergeResults[0].Content, true
	}
	land := func(task api.WorkerTask) bool {
		content, ok := assess(task)
		if ok {
			testutil.FailErr(t, "land "+task.ID, os.WriteFile(target, []byte(content), 0o600))
		}
		return ok
	}

	unreadable := strings.Repeat("x", 3<<20)
	var results, rivals []api.WorkerTask
	for _, text := range []string{
		lines("base", "base", "result"), lines("result", "base", "base"),
		lines("result", "result", "base"), lines("result", "result", "result"), unreadable,
	} {
		results = append(results, result(fmt.Sprintf("result %d", len(results)), origin, text))
	}
	for _, a := range []string{"project", "base", "result"} {
		for _, b := range []string{"project", "base"} {
			for _, c := range []string{"base", "rival"} {
				rivals = append(rivals, result("rival "+a+" "+b+" "+c, held, lines(a, b, c)))
			}
		}
	}
	rivals = append(rivals, result("rival unreadable", held, unreadable), result("rival binary", held, "\x00\x01\x02"))

	seen := map[api.WorkerPromoteOrderKind]int{}
	for _, task := range results {
		for _, first := range rivals {
			for _, second := range rivals {
				pair := []api.WorkerTask{first, second}
				pair[0].ID, pair[1].ID = "1 "+first.ID, "2 "+second.ID
				restore()
				svc := &worker.MergeService{Sessions: overlapSessionLister{tasks: append([]api.WorkerTask{task}, pair...)}}
				got, err := worker.AssessPromotePaths3Way(t.Context(), svc, "sess-1", &task, []string{file})
				testutil.FailErr(t, "assess with rivals", err)
				if len(got.PathOrders) != 1 {
					t.Fatalf("%s with %s, %s: orders = %+v, want one", task.ID, pair[0].ID, pair[1].ID, got.PathOrders)
				}
				order := got.PathOrders[0]
				seen[order.Order]++
				fail := func(why string) {
					t.Errorf("%s with %s, %s: %+v, but %s", task.ID, pair[0].ID, pair[1].ID, order, why)
				}
				named := func(id string) api.WorkerTask {
					return pair[slices.IndexFunc(pair, func(p api.WorkerTask) bool { return p.ID == id })]
				}
				switch order.Order {
				case api.WorkerPromoteOrderCleanAfter:
					for _, id := range order.PromoteAfter {
						if !land(named(id)) {
							fail(id + " does not land in that order")
						}
					}
					if _, ok := assess(task); !ok {
						fail("it still conflicts after them")
					}
				case api.WorkerPromoteOrderCleanIfFirst:
					for _, id := range order.BlockedBy {
						restore()
						if !land(named(id)) {
							fail(id + " does not land")
						}
						if _, ok := assess(task); ok {
							fail("it is still clean after " + id)
						}
					}
				case api.WorkerPromoteOrderIndependent:
					_, clean := assess(task)
					for _, landing := range [][]api.WorkerTask{{pair[0]}, {pair[1]}, {pair[0], pair[1]}, {pair[1], pair[0]}} {
						restore()
						landed := true
						for _, rival := range landing {
							landed = landed && land(rival)
						}
						if _, after := assess(task); landed && after != clean {
							fail("landing others first changes whether it is clean")
						}
						if len(landing) == 1 && !landed {
							fail(landing[0].ID + " could not be judged")
						}
					}
				case api.WorkerPromoteOrderSequential:
					if len(order.PromoteAfter)+len(order.BlockedBy) > 0 || order.PromoteOrderNote == "" {
						fail("an order that is not known must say so and name no result")
					}
				default:
					fail("that order is not declared")
				}
			}
		}
	}
	for _, order := range []api.WorkerPromoteOrderKind{
		api.WorkerPromoteOrderCleanAfter, api.WorkerPromoteOrderCleanIfFirst,
		api.WorkerPromoteOrderIndependent, api.WorkerPromoteOrderSequential,
	} {
		if seen[order] == 0 {
			t.Errorf("no case ended as %s", order)
		}
	}
}
