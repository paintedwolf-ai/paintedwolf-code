package workerworkspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type effectJobs struct {
	job *api.WorkerTask
	err error
}

func (j effectJobs) Get(id string) (*api.WorkerTask, bool) {
	return j.job, j.job != nil && j.job.ID == id
}

func (j effectJobs) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, ok := j.Get(id)
	return task, ok, j.err
}

type workerReservations struct {
	call.CallManager
	reserved, blocked []string
}

func (r *workerReservations) Reserve(ctx context.Context, session string, paths []string, agent string) (*call.ReservationResult, error) {
	result, err := r.CallManager.Reserve(ctx, session, paths, agent)
	if err == nil {
		r.reserved = append(r.reserved, result.Reserved...)
		r.blocked = append(r.blocked, result.Blocked...)
	}
	return result, err
}

func workerReservationStore(t *testing.T) *workerReservations {
	t.Helper()
	sessions := storetest.New(t)
	root := t.TempDir()
	testdbseed.InsertSessionWithRoot(t, sessions.DB(), "parent", testdbseed.DefaultProjectID, root)
	return &workerReservations{CallManager: call.NewSQLManager(sessions.DB(), call.StoreSessionLookup{
		Get: func(context.Context, string) (string, error) { return root, nil },
	})}
}

type workerEffect struct {
	tc       tools.ToolContext
	boundary *sandbox.Boundary
	dir      string
	service  *workerworkspace.Service
}

func setupWorkerEffect(t *testing.T, calls *workerReservations, job string, multiple bool) workerEffect {
	t.Helper()
	branch := t.TempDir()
	dir := branch
	roots := []projectroot.RootRef{{ID: "p", Label: "primary", Path: t.TempDir(), IsPrimary: true}}
	if multiple {
		roots = append(roots, projectroot.RootRef{ID: "s", Label: "secondary", Path: t.TempDir()})
		name, err := projectroot.BranchDirForID("p")
		testutil.FailErr(t, "branch directory", err)
		dir = filepath.Join(branch, name)
		testutil.FailErr(t, "make primary root", os.Mkdir(dir, 0o750))
	}
	service := workerworkspace.New(nil, nil, nil)
	t.Cleanup(service.Close)
	service.SetCalls(calls)
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: job, Agent: "implementer", HandoffAgentID: job, HandoffSessionID: "parent"},
		Source: tools.InvocationSource{
			Roots: roots, ActiveRootID: "p", WorkerBranchRoot: branch,
			BranchWorkspace: testutil.CompleteBranchWorkspace{}, WorkerCoord: service,
		},
	}
	boundary := sandbox.NewBoundary(sandbox.Config{RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
		ID:    "implementer",
		Tools: map[string]bool{"write": true, "command": true, "copy": true, "move": true, "mkdir": true},
	}})
	return workerEffect{tc: tc, boundary: boundary, dir: dir, service: service}
}

func (w workerEffect) apply(ctx context.Context, op, rel string) error {
	source := filepath.Join(w.dir, "source")
	dest := filepath.Join(w.dir, rel)
	pair := []native.FilePair{{From: source, To: dest}}
	door := native.NewPythonMutationDoor(w.tc, []pythondocuments.HostRootConfig{{ID: "p", Dir: w.dir}})
	target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "p", RelPath: rel}
	absent := pythondocuments.DocumentRevision{RootID: "p", Absent: true}
	present := pythondocuments.DocumentRevision{RootID: "p", DiskSHA256: pythondocuments.SHA256Hex([]byte("data"))}
	switch op {
	case "redirect":
		args := map[string]any{"command": "true > '" + dest + "'"}
		plan, err := commandsurface.ParsePlan(args)
		if err != nil {
			return err
		}
		out, err := command.CommandIO(ctx, w.boundary, w.tc, plan, args, "command")
		if err != nil {
			return err
		}
		return out.Redirect.Commit(ctx, out.Redirect.Files[plan.InlineWrites()[0].Written], strings.NewReader("data"), false)
	case "python-write":
		_, err := door.ApplyFile(ctx, pythondocuments.PublishWriteRequest{Target: target, BaseRevision: absent, Bytes: []byte("data"), Create: true})
		return err
	case "python-rename", "python-modify-rename":
		from := target
		from.RelPath = "source"
		_, err := door.RenamePath(ctx, pythondocuments.PublishMoveRequest{
			Target: target, TargetBaseRevision: absent, Source: from, SourceBaseRevision: present,
			HasModifiedBytes: op == "python-modify-rename", Bytes: []byte("data"),
		})
		return err
	case "python-remove":
		_, err := door.RemovePath(ctx, pythondocuments.PublishDeleteRequest{Target: target, BaseRevision: present})
		return err
	case "cp":
		_, err := (&native.CopyTool{Boundary: w.boundary}).Copy(ctx, native.CopyInput{Pairs: pair, Preserve: true}, w.tc)
		return err
	case "mv":
		_, err := (&native.MoveTool{Boundary: w.boundary}).Move(ctx, native.MoveInput{Pairs: pair}, w.tc)
		return err
	case "mkdir":
		_, err := (&native.MkdirTool{Boundary: w.boundary}).Mkdir(ctx, native.MkdirInput{Paths: []string{dest}}, w.tc)
		return err
	case "write":
		_, err := (&native.WriteTool{Boundary: w.boundary}).Run(ctx, map[string]any{"path": dest, "content": "data"}, w.tc)
		return err
	default:
		panic(op)
	}
}

func TestWorkerEffectsAskTheCurrentJob(t *testing.T) {
	job := &api.WorkerTask{ID: "job", Status: api.WorkerStatusRunning, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}
	canceled := *job
	canceled.Status = api.WorkerStatusCanceled
	reading := *job
	reading.Scope = &api.TaskScope{Mode: api.TaskScopeModeRead}
	for _, layout := range []string{"single", "multiple"} {
		for _, op := range []string{"redirect", "python-write", "python-rename", "python-modify-rename", "python-remove", "cp", "mv", "mkdir", "write"} {
			for state, jobs := range map[string]effectJobs{
				"missing":    {},
				"unreadable": {job: job, err: context.Canceled},
				"read-only":  {job: &reading},
				"canceled":   {job: &canceled},
				"writing":    {job: job},
			} {
				t.Run(layout+"/"+op+"/"+state, func(t *testing.T) {
					calls := workerReservationStore(t)
					w := setupWorkerEffect(t, calls, job.ID, layout == "multiple")
					w.service.SetTasks(jobs)
					dest := filepath.Join(w.dir, "@types", "item")
					source := filepath.Join(w.dir, "source")
					testutil.FailErr(t, "seed copy source", os.WriteFile(source, []byte("data"), 0o644))
					if op == "python-remove" {
						testutil.FailErr(t, "seed removal parent", os.Mkdir(filepath.Dir(dest), 0o750))
						testutil.FailErr(t, "seed removed file", os.WriteFile(dest, []byte("data"), 0o644))
					}
					err := w.apply(t.Context(), op, "@types/item")
					touched := w.service.Touches.Paths(job.ID)
					if state != "writing" {
						if op != "python-remove" {
							if body, err := os.ReadFile(dest); !errors.Is(err, os.ErrNotExist) {
								t.Errorf("refused write left %q, read error %v", body, err)
							}
						}
						if err == nil || len(touched)+len(calls.reserved)+len(calls.blocked) != 0 {
							t.Errorf("refused job returned %v, touched %q, reservations %+v", err, touched, calls)
						}
						if op == "python-remove" {
							checkEffectBytes(t, dest)
						} else if _, statErr := os.Stat(filepath.Dir(dest)); !errors.Is(statErr, os.ErrNotExist) {
							t.Errorf("refused operation left a directory: %v", statErr)
						}
						checkEffectBytes(t, source)
						return
					}
					testutil.FailErr(t, "publish worker change", err)
					n := 1
					if op == "mv" || op == "python-rename" || op == "python-modify-rename" {
						n = 2
						if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
							t.Errorf("move left its source: %v", err)
						}
					}
					if len(touched) != n || len(calls.reserved) != n || len(calls.blocked) != 0 {
						t.Errorf("touched %q, reservations %+v, want %d", touched, calls, n)
					}
					switch op {
					case "python-remove":
						if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
							t.Errorf("removal left its file: %v", err)
						}
					case "mkdir":
						if info, err := os.Stat(dest); err != nil || !info.IsDir() {
							t.Errorf("directory missing: %v", err)
						}
					default:
						checkEffectBytes(t, dest)
					}
				})
			}
		}
	}
}

func checkEffectBytes(t *testing.T, name string) {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil || string(b) != "data" {
		t.Errorf("file %q contains %q, error %v", name, b, err)
	}
}

func TestWorkerReservationOrder(t *testing.T) {
	for _, order := range [][]string{{"redirect", "write"}, {"write", "redirect"}} {
		t.Run(order[0]+"-first", func(t *testing.T) {
			calls := workerReservationStore(t)
			for _, name := range order {
				w := setupWorkerEffect(t, calls, name, false)
				w.service.SetTasks(effectJobs{job: &api.WorkerTask{ID: name, Status: api.WorkerStatusRunning, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}})
				testutil.FailErr(t, "write shared path in private folder", w.apply(t.Context(), name, "item"))
				checkEffectBytes(t, filepath.Join(w.dir, "item"))
				if got := w.service.Touches.Paths(name); len(got) != 1 || got[0] != "item" {
					t.Errorf("%s touches %q", name, got)
				}
			}
			active, err := calls.ListActiveReservations(t.Context(), "parent")
			testutil.FailErr(t, "read current reservations", err)
			if len(active) != 1 || active[0].Agent != order[0] || len(calls.reserved) != 1 || len(calls.blocked) != 1 || calls.blocked[0] != "item" {
				t.Errorf("active %+v, reserved %q blocked %q", active, calls.reserved, calls.blocked)
			}
		})
	}
}

func TestWorkerWritesAcrossJobTransitions(t *testing.T) {
	started := time.Unix(1, 0)
	for _, status := range append(api.AllWorkerStatusValues(), "future") {
		for _, canceled := range []bool{false, true} {
			job := api.WorkerTask{ID: "job", Status: status, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}
			job.CancelRequested = canceled
			state := string(status)
			if canceled {
				state += "-stopping"
			}
			check := func(state string, mayWrite bool) {
				for _, op := range []string{"write", "redirect", "python-write"} {
					t.Run(state+"/"+op, func(t *testing.T) {
						calls := workerReservationStore(t)
						w := setupWorkerEffect(t, calls, job.ID, false)
						w.service.SetTasks(effectJobs{job: &job})
						err := w.apply(t.Context(), op, "item")
						path := filepath.Join(w.dir, "item")
						touched := w.service.Touches.Paths(job.ID)
						if mayWrite && !canceled {
							testutil.FailErr(t, "write private file", err)
							checkEffectBytes(t, path)
							if len(touched) != 1 || len(calls.reserved) != 1 {
								t.Errorf("write touched %q, reservations %+v", touched, calls)
							}
							return
						}
						if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) || err == nil || len(touched)+len(calls.reserved)+len(calls.blocked) != 0 {
							t.Errorf("refusal %v, file %v, touched %q, reservations %+v", err, statErr, touched, calls)
						}
					})
				}
			}
			switch status {
			case api.WorkerStatusPending:
				job.Attempt = 1
				check(state+"-not-started", false)
				job.StartedAt = &started
				check(state+"-resuming", true)
			case api.WorkerStatusRunning, api.WorkerStatusWaiting:
				check(state, true)
			case api.WorkerStatusHeld, api.WorkerStatusCanceled, api.WorkerStatusComplete, api.WorkerStatusFailed, "future":
				check(state, false)
			default:
				t.Fatalf("missing write expectations for job status %q", status)
			}
		}
	}
}

func TestLocalJobExecutionStateIsPrivate(t *testing.T) {
	task := api.WorkerTask{ID: "job", Status: api.WorkerStatusWaiting}
	before, err := json.Marshal(task)
	testutil.FailErr(t, "marshal job", err)
	now := time.Unix(1, 0)
	task.WorkerExecutionState = api.WorkerExecutionState{
		ClaimToken: "claim", Attempt: 1, HeartbeatAt: &now, LeaseExpiresAt: &now, CancelRequested: true,
	}
	after, err := json.Marshal(task)
	testutil.FailErr(t, "marshal claimed job", err)
	if string(before) != string(after) {
		t.Errorf("local execution changes the public job: %s, %s", before, after)
	}
}

func TestWorkerReservationsKeepLiteralNames(t *testing.T) {
	for _, op := range []string{"python-write", "redirect", "write"} {
		for _, file := range []struct{ name, path string }{
			{"one-space", " "}, {"leading", " z"}, {"trailing", "z "}, {"plain", "z"},
		} {
			t.Run(op+"/"+file.name, func(t *testing.T) {
				calls := workerReservationStore(t)
				w := setupWorkerEffect(t, calls, "job", false)
				w.service.SetTasks(effectJobs{job: &api.WorkerTask{ID: "job", Status: api.WorkerStatusRunning, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}})
				sibling := filepath.Join(w.dir, "z")
				if file.path != "z" {
					testutil.FailErr(t, "seed sibling", os.WriteFile(sibling, []byte("original"), 0o644))
				}
				err := w.apply(t.Context(), op, file.path)
				body, readErr := os.ReadFile(filepath.Join(w.dir, file.path))
				if file.path != "z" {
					if b, e := os.ReadFile(sibling); e != nil || string(b) != "original" {
						t.Errorf("sibling z = %q, %v", b, e)
					}
				}
				touches := w.service.Touches.Paths("job")
				active, lookupErr := calls.ListActiveReservations(t.Context(), "parent")
				testutil.FailErr(t, "read active reservations", lookupErr)
				var paths []string
				for _, a := range active {
					paths = append(paths, a.Path)
				}
				if err != nil || readErr != nil || string(body) != "data" || len(touches) != 1 || touches[0] != file.path || len(paths) != 1 || paths[0] != file.path {
					t.Errorf("%s %q write=%v body=%q read=%v touches=%q reserved=%q active=%q", op, file.path, err, body, readErr, touches, calls.reserved, paths)
				}
			})
		}
	}
}
