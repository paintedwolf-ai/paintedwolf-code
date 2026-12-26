package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f laneRounds) readTwice(t *testing.T, r1 *api.WorkerTask, name, head string) (string, string) {
	t.Helper()
	sqlDB, coord, records := f.database, f.coord, f.records
	ctx := t.Context()
	_, checkpoint, err := workspace.ReadBranchCheckpoint(r1.WorkspaceRoot)
	testutil.FailErr(t, "read subject checkpoint", err)
	names, found, err := records.NamesByJob(ctx, r1.ID)
	if !found || err != nil {
		t.Fatalf("read subject result: %v", err)
	}
	subject, err := json.Marshal(workerrecords.ReviewSubject{ResultID: names.Handle, WorkerID: f.workerID, JobID: r1.ID, CheckpointID: checkpoint})
	testutil.FailErr(t, "seal subject", err)
	child, agent, scope := name+"-child", "reviewer", api.TaskScope{Mode: api.TaskScopeModeRead}
	testdbseed.InsertChildSession(t, sqlDB, child, "coord")
	reader, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: name}, workerrecords.WorkerSpec{
		Name: name, AgentType: agent, ScopeMode: workerrecords.ScopeRead, ChildSessionID: child,
	})
	testutil.FailErr(t, "create reader", err)
	first := f.claimAs(t, name+"-read-1", child, agent, scope, func() {
		_, err := records.AdmitRound(ctx, coord, workerrecords.Op{ID: name + "-first"}, reader.WorkerID, workerrecords.RoundSpec{
			JobID: name + "-read-1", ExecutionTarget: "local", ReviewSubject: subject,
		})
		testutil.FailErr(t, "admit review", err)
	})
	if head != "" {
		t.Cleanup(func() {
			if mounted, err := differentDevice(first.WorkspaceRoot); err == nil && mounted {
				testutil.FailErr(t, "settle reader", f.manager.SettleBranchRuntime(context.WithoutCancel(ctx), first.WorkspaceRoot, nil))
			}
		})
		if mounted, err := differentDevice(first.WorkspaceRoot); !mounted || err != nil {
			t.Fatalf("review mount: %v, %v", mounted, err)
		}
		if got := gittest.Run(t, first.WorkspaceRoot, "rev-parse", "HEAD"); got != head {
			t.Fatalf("reader started at %q, want %q", got, head)
		}
	}
	f.complete(t, first)
	next := f.claimAs(t, name+"-read-2", child, agent, scope, func() {
		_, err := records.StartRound(ctx, coord, workerrecords.Op{ID: name + "-again"}, reader.WorkerID, workerrecords.RoundStart{
			JobID: name + "-read-2", ExecutionTarget: "local", ReviewSubject: subject, Instruction: "review again",
		})
		testutil.FailErr(t, "continue review", err)
	})
	if first.WorkspaceRoot == "" || first.WorkspaceRoot != next.WorkspaceRoot || first.WorkspaceRoot == r1.WorkspaceRoot {
		t.Fatal("review did not reuse its sealed folder")
	}
	f.complete(t, next)
	return reader.WorkerID, next.WorkspaceRoot

}

func (f laneRounds) review(t *testing.T, r1 *api.WorkerTask, mode string) {
	q, coord, records := f.services.Queue, f.coord, f.records
	ctx := t.Context()
	testutil.FailErr(t, "edit subject", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "main.go"), []byte("package updated\n"), 0o644))
	var head string
	if mode == "git-review" || mode == "git-edit" {
		defer func() { testutil.FailErr(t, "settle writer", f.manager.SettleBranchRuntime(ctx, r1.WorkspaceRoot, nil)) }()
		gittest.CommitAll(t, r1.WorkspaceRoot, "review this")
		head = gittest.Run(t, r1.WorkspaceRoot, "rev-parse", "HEAD")
	}
	f.complete(t, r1)
	reader, root := f.readTwice(t, r1, "reader", head)
	if mode == "git-edit" {
		gittest.Run(t, root, "branch", "after-review")
	}
	_, err := records.Close(ctx, coord, workerrecords.Op{ID: "close"}, reader, "done")
	testutil.FailErr(t, "close reader", err)
	n, err := q.Branches.ReleaseDisposedBranches(ctx)
	if mode == "git-edit" {
		if n != 0 {
			t.Fatalf("removed changed repository: %d, %v", n, err)
		}
		return
	}
	if n != 1 || err != nil {
		t.Fatalf("review folder not released: %d, %v", n, err)
	}
	if head == "" {
		assertFileHolds(t, filepath.Join(r1.WorkspaceRoot, "main.go"), "package updated\n")
	}
}

// Vary the order of later publications, reviews, edits, loss of access
// and final releases. Only the test knows which edits are unpublished.
func (f laneRounds) reviewSequences(t *testing.T, writer *api.WorkerTask) {
	ctx := t.Context()
	type review struct {
		id, root, body string
		closed         bool
		edit           string
	}
	var readers []*review
	rng := rand.New(rand.NewPCG(17, 93))
	parent := filepath.Dir(writer.WorkspaceRoot)
	online := true
	check := func() {
		t.Helper()
		for _, r := range readers {
			root := r.root
			if !online {
				root = filepath.Join(parent+".away", filepath.Base(root))
			}
			if r.closed && r.edit == "" {
				if _, err := os.Lstat(root); os.IsNotExist(err) {
					continue
				}
			}
			info, err := os.Lstat(root)
			if err != nil || !info.IsDir() {
				t.Fatalf("lost %s review: %v", r.edit, err)
			}
			path := filepath.Join(root, "main.go")
			info, err = os.Lstat(path)
			switch r.edit {
			case "delete":
				if !os.IsNotExist(err) {
					t.Fatalf("deletion changed: %v", err)
				}
			case "link":
				if target, err := os.Readlink(path); err != nil || target != "elsewhere" {
					t.Fatalf("link changed: %s %v", target, err)
				}
			case "folder":
				if err != nil || !info.IsDir() {
					t.Fatalf("folder changed: %v", err)
				}
			default:
				if r.edit == "mode" && (err != nil || info.Mode().Perm() != 0o755) {
					t.Fatalf("mode changed: %v %v", info, err)
				}
				assertFileHolds(t, path, r.body)
			}
		}
	}
	sweep := func() {
		t.Helper()
		n, err := f.services.Queue.Branches.ReleaseDisposedBranches(ctx)
		if online && err != nil || !online && n != 0 {
			t.Fatalf("sweep online=%v removed=%d: %v", online, n, err)
		}
		check()
	}
	for i, edit := range []string{"", "conflict", "content", "later", "mode", "link", "folder", "delete"} {
		name := fmt.Sprintf("publication-%d", i)
		if i > 0 {
			writer = f.claim(t, name, func() {
				_, err := f.records.StartRound(ctx, f.coord, workerrecords.Op{ID: name}, f.workerID, workerrecords.RoundStart{
					JobID: name, ExecutionTarget: "local", Instruction: name,
				})
				testutil.FailErr(t, "start publication", err)
			})
		}
		body := fmt.Sprintf("package revision%d\n", i)
		testutil.FailErr(t, "write subject", os.WriteFile(filepath.Join(writer.WorkspaceRoot, "main.go"), []byte(body), 0o644))
		check()
		f.complete(t, writer)
		check()
		_, checkpoint, err := workspace.ReadBranchCheckpoint(writer.WorkspaceRoot)
		testutil.FailErr(t, "publication", err)
		steps := []func(){
			func() {
				id, root := f.readTwice(t, writer, fmt.Sprintf("reader%d", i), "")
				readers = append(readers, &review{id: id, root: root, body: body})
			},
			func() {
				testutil.FailErr(t, "disconnect", os.Rename(parent, parent+".away"))
				testutil.FailErr(t, "block", os.WriteFile(parent, nil, 0o600))
				online = false
				sweep()
				testutil.FailErr(t, "unblock", os.Remove(parent))
				testutil.FailErr(t, "reconnect", os.Rename(parent+".away", parent))
				online = true
			},
			sweep,
		}
		if i > 0 {
			r := readers[i-1]
			steps = append(steps, func() {
				if edit == "conflict" {
					dir := enginepaths.MetaDirForBranchRoot(r.root)
					meta, err := workspace.LoadJobMeta(dir)
					testutil.FailErr(t, "reader metadata", err)
					if len(meta.ParentCheckpointIDs) != 1 || meta.ParentCheckpointIDs[0] == checkpoint || checkpoint == "" {
						t.Fatal("expected distinct publications")
					}
					meta.ParentCheckpointIDs = []string{checkpoint}
					testutil.FailErr(t, "record different parent", workspace.WriteJobMeta(dir, meta))
					check()
				}
				path := filepath.Join(r.root, "main.go")
				r.edit = edit
				switch edit {
				case "mode":
					testutil.FailErr(t, "change mode", os.Chmod(path, 0o755))
				case "delete", "folder", "link":
					testutil.FailErr(t, "delete", os.Remove(path))
					if edit == "folder" {
						testutil.FailErr(t, "replace with folder", os.Mkdir(path, 0o700))
					}
					if edit == "link" {
						testutil.FailErr(t, "replace with link", os.Symlink("elsewhere", path))
					}
				default:
					r.body = body
					if edit == "content" {
						r.body = "package unpublished\n"
					}
					testutil.FailErr(t, "edit reader", os.WriteFile(path, []byte(r.body), 0o644))
				}
				check()
				_, err := f.records.Close(ctx, f.coord, workerrecords.Op{ID: "close-" + r.id}, r.id, "done")
				testutil.FailErr(t, "close reader", err)
				r.closed = true
			})
		}
		rng.Shuffle(len(steps), func(a, b int) { steps[a], steps[b] = steps[b], steps[a] })
		for _, step := range steps {
			step()
			check()
		}
	}
	clean := readers[len(readers)-1]
	_, err := f.records.Close(ctx, f.coord, workerrecords.Op{ID: "close-last"}, clean.id, "done")
	testutil.FailErr(t, "close last reader", err)
	clean.closed = true
	sweep()
	if _, err := os.Lstat(clean.root); !os.IsNotExist(err) {
		t.Fatalf("clean review remained: %v", err)
	}
}

// Each writer adds one new file on top of all earlier publications.
// Only the first copy can account for everything from its immediate parent.
func (f laneRounds) reviewStack(t *testing.T, writer *api.WorkerTask, mounted bool) {
	ctx := t.Context()
	checkMount := func(root string) {
		t.Helper()
		if got, err := differentDevice(root); err != nil || got != mounted {
			t.Fatalf("mounted=%v, want %v: %v", got, mounted, err)
		}
		if mounted {
			t.Cleanup(func() {
				if live, err := differentDevice(root); err == nil && live {
					testutil.FailErr(t, "disconnect stack", f.manager.SettleBranchRuntime(context.WithoutCancel(ctx), root, nil))
				}
			})
		}
	}
	var reviews []string
	for i := range 4 {
		name := fmt.Sprintf("layer%d", i)
		if i != 0 {
			child := name + "-session"
			testdbseed.InsertChildSession(t, f.database, child, "coord")
			w, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: name}, workerrecords.WorkerSpec{
				Name: name, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: child,
			})
			testutil.FailErr(t, "create writer", err)
			f.workerID = w.WorkerID
			scope := api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: writer.ID}
			writer = f.claimAs(t, name, child, "implementer", scope, func() {
				_, err := f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: name + "-admit"}, w.WorkerID, workerrecords.RoundSpec{
					JobID: name, ExecutionTarget: "local",
				})
				testutil.FailErr(t, "admit writer", err)
			})
		}
		checkMount(writer.WorkspaceRoot)
		testutil.FailErr(t, "extend stack", os.WriteFile(filepath.Join(writer.WorkspaceRoot, name), []byte(name), 0o644))
		f.complete(t, writer)
		id, root := f.readTwice(t, writer, fmt.Sprintf("check%d", i), "")
		checkMount(root)
		for j := 0; j <= i; j++ {
			file := fmt.Sprintf("layer%d", j)
			assertFileHolds(t, filepath.Join(root, file), file)
		}
		_, err := f.records.Close(ctx, f.coord, workerrecords.Op{ID: name + "-close"}, id, "done")
		testutil.FailErr(t, "close review", err)
		reviews = append(reviews, root)
	}
	_, err := f.services.Queue.Branches.ReleaseDisposedBranches(ctx)
	testutil.FailErr(t, "release clean reviews", err)
	for i, root := range reviews {
		_, err := os.Lstat(root)
		if !mounted && i > 0 {
			testutil.FailErr(t, "retain inherited files", err)
			assertFileHolds(t, filepath.Join(root, "layer0"), "layer0")
		} else if !os.IsNotExist(err) {
			t.Errorf("clean review %d remained: %v", i, err)
		}
	}
}
