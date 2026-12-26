package workerworkspace_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		args := map[string]any{"command": "true", "stdout_to": dest}
		plan, err := commandsurface.ParsePlan(args)
		if err != nil {
			return err
		}
		out, err := command.CommandIO(ctx, w.boundary, w.tc, plan, args, "command")
		if err != nil {
			return err
		}
		return out.Redirect.Commit(ctx, out.Redirect.Stdout.Location, strings.NewReader("data"), false)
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
