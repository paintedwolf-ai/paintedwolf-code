package worker

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/pkg/api"
)

// handoverNames assigns the folder "<session>-folder" to every session.
type handoverNames struct{}

func (handoverNames) WorkAreas(context.Context, string) ([]scratch.WorkArea, error) { return nil, nil }

func (handoverNames) NameFor(_ context.Context, id string) (string, bool, error) {
	return id + "-folder", true, nil
}

func (handoverNames) SessionFor(context.Context, string) (string, bool, error) {
	return "", false, nil
}

// loopReviewers says that every task is a reviewer's, or none.
type loopReviewers bool

func (r loopReviewers) ReviewsInLoop(context.Context, api.WorkerTask) (bool, error) {
	return bool(r), nil
}

type handoverFixture struct {
	*rowsFixture
	state, lead string
	folders     *scratch.Folders
}

func newHandoverFixture(t *testing.T, reviewer bool) *handoverFixture {
	t.Helper()
	f := &handoverFixture{rowsFixture: newRowsFixture(t), state: t.TempDir()}
	f.folders = scratch.New(f.state)
	f.folders.BindNames(handoverNames{})
	dirs, err := f.folders.Ensure("coord-folder")
	testutil.FailErr(t, "prepare the coordinator's scratch", err)
	f.lead = dirs.Scratch
	for path, text := range map[string]string{
		"notes.md": "plan", "other/notes.md": "other plan", "other/.tmp/part": "part", "upper/Notes.MD": "upper plan", "reference/run.sh": "echo", "reference/sub/data.txt": "data",
		".tmp/build.log": "log", "../someone-folder/private.md": "private",
	} {
		path = filepath.Join(f.lead, path)
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "write "+path, os.WriteFile(path, []byte(text), 0o600))
	}
	testutil.FailErr(t, "make executable", os.Chmod(filepath.Join(f.lead, "reference/run.sh"), 0o700))
	testutil.FailErr(t, "link", os.Symlink("sub/data.txt", filepath.Join(f.lead, "reference/latest")))
	testutil.FailErr(t, "link out", os.Symlink("../someone-folder", filepath.Join(f.lead, "elsewhere")))
	for link, target := range map[string]string{
		"out/deep/up": "../../notes.md", "absolute/self": filepath.Join(f.lead, "absolute"), "chained/first": "second", "chained/second": "../someone-folder/private.md",
		"held/twice": "once", "held/once": "deep/../file", "held/deep/up": "../file", "held/nothing": "absent",
	} {
		link = filepath.Join(f.lead, link)
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(link), 0o700))
		testutil.FailErr(t, "link "+link, os.Symlink(target, link))
	}
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(f.lead, "held/file"), []byte("held"), 0o600))
	testutil.FailErr(t, "close a folder to writes", os.Chmod(filepath.Join(f.lead, "reference/sub"), 0o500))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(f.lead, "reference/sub"), 0o700) })

	plan := plantest.Deps(f.records)
	plan.Approvals = f
	f.rows = NewWorkerRows(StartDeps{
		Coordination: admissiontest.Allow(), Queue: f.queue, Tasks: f.queue.reads, Agents: orchestrationtest.Registry(t),
		Workers: DefaultWorkersConfig(), WorkerRecords: f.records, Reviews: f.ops, Plan: plantest.New(t, plan),
		ComposePrompt: testComposePrompt, HeadSHA: f,
	}, StopDeps{Cancel: &CancelService{Queue: f.queue, Tasks: f.queue.reads}, Workers: f.ops}, f.queue, f.rowHost.Rounds, RowGuard{
		Start:    func(context.Context, string, map[string]any, []api.WorkerTask) error { return nil },
		Instruct: func(context.Context, string, map[string]any) error { return nil },
		Rules:    allowsEveryRow.judge,
	})
	f.rows.SetScratchHandover(f.folders, loopReviewers(reviewer))
	return f
}

// start inserts one worker row, and returns its job when it was accepted.
func (f *handoverFixture) start(t *testing.T, args map[string]any) (*api.WorkerTask, error) {
	t.Helper()
	for _, list := range args {
		for i, path := range list.([]any) {
			list.([]any)[i] = strings.Replace(path.(string), "LEAD", f.lead, 1)
		}
	}
	brief := map[string]any{"goal": "compare", "done_when": []any{"compared"}}
	if refs, ok := args["context_refs"]; ok {
		brief["context_refs"] = refs
	}
	row := map[string]any{"agent_type": "repo-researcher", "brief": brief}
	if files, ok := args["files"]; ok {
		row["files"] = files
	}
	tool := f.toolContext("call")
	tool.Host.SessionScratchDir = f.lead
	c := f.store().Begin("coord", "call", "coordinator")
	p, err := c.Propose(t.Context(), "op-call", []recordrelations.WriteRequest{
		workerRequest(t, "workers.insert", recordrelations.WriteRequest{Op: recordrelations.RequestInsert, Values: rowOf(t, row)}),
	}, recordcommits.Admission{Admit: func(context.Context, []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
		return map[string]recordcommits.Preparer{workersService: WorkerRowPreparer{Rows: f.rows, Tool: tool}}, nil
	}})
	if err == nil {
		if staged := f.staged(t); len(staged) != 0 {
			t.Fatalf("copied %v before the start was approved", staged)
		}
		_, err = c.Commit(t.Context(), p)
	}
	var id string
	jobs := f.lines(t, `SELECT id FROM worker_jobs`)
	if err != nil {
		if len(jobs) != 0 {
			t.Fatalf("a refused start left %v", jobs)
		}
		return nil, err
	}
	testutil.FailErr(t, "read the job", f.db.QueryRowContext(t.Context(), `SELECT id FROM worker_jobs`).Scan(&id))
	task, _, err := f.queue.reads.ReadTask(t.Context(), id)
	return task, err
}

func (f *handoverFixture) staged(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.state, enginepaths.ScratchHandoverDirName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// scratchFiles lists what a scratch folder holds outside its temporary folder.
func scratchFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == enginepaths.ProgramTempDirName {
			return filepath.SkipDir
		}
		rel, _ := filepath.Rel(root, path)
		info, err := d.Info()
		switch {
		case err != nil || d.IsDir():
		case info.Mode()&os.ModeSymlink != 0:
			out[rel], err = os.Readlink(path)
			out[rel] = "-> " + out[rel]
		default:
			var text []byte
			text, err = os.ReadFile(path)
			out[rel] = string(text)
			if info.Mode()&0o100 != 0 {
				out[rel] += " (runs)"
			}
		}
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	testutil.FailErr(t, "walk "+root, err)
	return out
}

func (f *handoverFixture) executor(t *testing.T, binder WorkerChildSessionBinder, atFirstTurn func()) *LocalWorkerExecutor {
	runner := &fakePromptRunner{
		spawnChild: func(context.Context, string, api.SpawnChildRequest) (*api.Session, error) {
			return &api.Session{ID: "worker", ParentSessionID: "coord"}, nil
		},
		promptWorker: func(context.Context, string, string, string) (*promptresult.Result, error) {
			atFirstTurn()
			return &promptresult.Result{MessageID: "msg-1"}, nil
		},
	}
	exec := NewLocalWorkerExecutor(runner, binder, runner, runner, runner, runner, runner, runner)
	exec.SetPromptInjects(testInjectRenderer(t))
	exec.Scratch = f.folders
	return exec
}

func TestWorkerStartsWithCopiesFromTheCoordinatorsScratch(t *testing.T) {
	reference := map[string]string{"reference/run.sh": "echo (runs)", "reference/sub/data.txt": "data", "reference/latest": "-> sub/data.txt"}
	for name, tc := range map[string]struct {
		args     map[string]any
		reviewer bool
		blocked  bool
		want     map[string]string
		refusal  handoverRefusal
		clash    string
		link     string
	}{
		"file":               {args: map[string]any{"files": []any{"$scratch/notes.md", "src/main.go"}}, want: map[string]string{"notes.md": "plan"}},
		"folder with a link": {args: map[string]any{"context_refs": []any{"$scratch/reference/"}}, want: reference},
		"links that stay": {args: map[string]any{"files": []any{"$scratch/held"}}, want: map[string]string{
			"held/file": "held", "held/twice": "-> once", "held/once": "-> deep/../file", "held/deep/up": "-> ../file", "held/nothing": "-> absent",
		}},
		"link":                   {args: map[string]any{"files": []any{"$scratch/reference/latest"}}, link: "$scratch/reference/latest"},
		"link to a folder":       {args: map[string]any{"files": []any{"$scratch/elsewhere"}}, link: "$scratch/elsewhere"},
		"link out of a folder":   {args: map[string]any{"context_refs": []any{"$scratch/out"}}, link: "$scratch/out/deep/up"},
		"link through a link":    {args: map[string]any{"files": []any{"$scratch/chained"}}, link: "$scratch/chained/first"},
		"absolute link":          {args: map[string]any{"files": []any{"LEAD/absolute"}}, link: "$scratch/absolute/self"},
		"absolute":               {args: map[string]any{"files": []any{"LEAD/notes.md"}}, want: map[string]string{"notes.md": "plan"}},
		"named twice":            {args: map[string]any{"files": []any{"$scratch/notes.md"}, "context_refs": []any{"${scratch}/./notes.md"}}, want: map[string]string{"notes.md": "plan"}},
		"project paths only":     {args: map[string]any{"files": []any{"notes.md"}, "context_refs": []any{"src/main.go", "/elsewhere/file"}}},
		"missing":                {args: map[string]any{"files": []any{"$scratch/absent.md"}}, refusal: handoverMissing},
		"same last name":         {args: map[string]any{"files": []any{"$scratch/notes.md", "$scratch/other/notes.md"}}, clash: "$scratch/notes.md"},
		"same name but for case": {args: map[string]any{"files": []any{"$scratch/notes.md"}, "context_refs": []any{"$scratch/upper/Notes.MD"}}, clash: "$scratch/notes.md"},
		"whole scratch":          {args: map[string]any{"files": []any{"$scratch/"}}, refusal: handoverNotCopyable},
		"above the scratch":      {args: map[string]any{"files": []any{"$scratch/../someone-folder/private.md"}}, refusal: handoverNotCopyable},
		"another session":        {args: map[string]any{"files": []any{"LEAD/../someone-folder/private.md"}}, refusal: handoverNotCopyable},
		"through a link":         {args: map[string]any{"files": []any{"$scratch/elsewhere/private.md"}}, refusal: handoverNotCopyable},
		"output":                 {args: map[string]any{"files": []any{"$output/program.stdout"}}, refusal: handoverNotCopyable},
		"temporary":              {args: map[string]any{"files": []any{"$scratch/.tmp/build.log"}}, refusal: handoverNotCopyable},
		"nested temporary":       {args: map[string]any{"files": []any{"$scratch/other/.tmp"}}, refusal: handoverNotCopyable},
		"reviewer":               {args: map[string]any{"files": []any{"$scratch/notes.md"}}, reviewer: true, refusal: handoverReview},
		"reviewer with project":  {args: map[string]any{"files": []any{"notes.md"}}, reviewer: true},
		"failed copy":            {args: map[string]any{"files": []any{"$scratch/notes.md"}}, blocked: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHandoverFixture(t, tc.reviewer)
			testutil.FailErr(t, "seed project notes", os.WriteFile(filepath.Join(f.root, "notes.md"), []byte("project notes"), 0o600))
			testutil.FailErr(t, "seed project src dir", os.MkdirAll(filepath.Join(f.root, "src"), 0o755))
			testutil.FailErr(t, "seed project main.go", os.WriteFile(filepath.Join(f.root, "src", "main.go"), []byte("package main"), 0o600))
			if tc.blocked {
				testutil.FailErr(t, "block the copies", os.WriteFile(filepath.Join(f.state, enginepaths.ScratchHandoverDirName), nil, 0o600))
			}
			before := scratchFiles(t, f.lead)
			task, err := f.start(t, tc.args)
			if tc.refusal != "" || tc.clash != "" || tc.link != "" || tc.blocked {
				var refused *recordrelations.RequestRefusedError
				if !errors.As(err, &refused) || refused.Code != policycode.WorkerScratchHandoverRefused {
					t.Fatalf("start = %v, want a refusal of the scratch paths", err)
				}
				for fact, want := range map[string]handoverRefusal{
					"handover_not_copyable": handoverNotCopyable, "handover_missing": handoverMissing,
					"handover_review": handoverReview, "handover_no_space": handoverNoSpace,
				} {
					if got := refused.Data[fact] == true; got != (tc.refusal == want) {
						t.Errorf("%s = %v for a start refused as %q", fact, got, tc.refusal)
					}
				}
				if got, _ := refused.Data["handover_clashes_with"].(string); got != tc.clash {
					t.Fatalf("start names the other path %q, want %q", got, tc.clash)
				}
				if got, _ := refused.Data["handover_link"].(string); got != tc.link {
					t.Fatalf("start names the link %q, want %q", got, tc.link)
				}
				if !tc.blocked && len(f.staged(t)) != 0 {
					t.Fatalf("a refused start left %v", f.staged(t))
				}
				return
			}
			testutil.FailErr(t, "start", err)
			worker := enginepaths.SessionScratchUnder(f.state, "worker-folder")
			turns := 0
			_, err = f.executor(t, &fakeChildSessionBinder{}, func() {
				turns++
				if got := scratchFiles(t, worker); !maps.Equal(got, tc.want) {
					t.Errorf("the worker begins with %v, want %v", got, tc.want)
				}
			}).Execute(t.Context(), *task, WorkerRunContext{ProjectDir: f.root})
			testutil.FailErr(t, "execute", err)
			for path := range tc.want {
				if info, err := os.Lstat(filepath.Join(worker, path)); err == nil && info.Mode().IsRegular() {
					testutil.FailErr(t, "the worker changes its copy", os.WriteFile(filepath.Join(worker, path), []byte("changed"), 0o600))
				}
			}
			if turns != 1 || !maps.Equal(scratchFiles(t, f.lead), before) || len(f.staged(t)) != 0 {
				t.Fatalf("turns=%d coordinator=%v staged=%v", turns, scratchFiles(t, f.lead), f.staged(t))
			}
		})
	}
}

// A worker never begins with a part of its copies, wherever its start was
// interrupted, and copies go away with the job they were made for.
func TestInterruptedWorkerStartKeepsOrRefusesAllCopies(t *testing.T) {
	args := map[string]any{"files": []any{"$scratch/notes.md", "$scratch/reference"}}
	t.Run("after delivery", func(t *testing.T) {
		f := newHandoverFixture(t, false)
		task, err := f.start(t, args)
		testutil.FailErr(t, "start", err)
		if _, err := f.executor(t, &fakeChildSessionBinder{err: errors.New("stopped")}, func() { t.Error("turn without a bound chat") }).Execute(t.Context(), *task, WorkerRunContext{}); err == nil {
			t.Fatal("the interrupted start completed")
		}
		turns := 0
		_, err = f.executor(t, &fakeChildSessionBinder{}, func() { turns++ }).Execute(t.Context(), *task, WorkerRunContext{})
		testutil.FailErr(t, "execute again", err)
		if got := scratchFiles(t, enginepaths.SessionScratchUnder(f.state, "worker-folder")); turns != 1 || len(got) != 4 {
			t.Fatalf("turns=%d copies=%v", turns, got)
		}
	})
	t.Run("copies lost", func(t *testing.T) {
		f := newHandoverFixture(t, false)
		task, err := f.start(t, args)
		testutil.FailErr(t, "start", err)
		testutil.FailErr(t, "lose the copies", f.folders.DiscardHandover(task.ID))
		_, err = f.executor(t, &fakeChildSessionBinder{}, func() { t.Error("turn without the copies") }).Execute(t.Context(), *task, WorkerRunContext{})
		var permanent *PermanentExecutionError
		if !errors.As(err, &permanent) || !errors.Is(err, scratch.ErrHandoverMissing) {
			t.Fatalf("execute = %v", err)
		}
	})
	t.Run("restart", func(t *testing.T) {
		f := newHandoverFixture(t, false)
		task, err := f.start(t, args)
		testutil.FailErr(t, "start", err)
		testutil.FailErr(t, "copy for a start that was never recorded", f.folders.StageHandover(t.Context(), "coord", "unrecorded", []scratch.HandoverEntry{{Name: "notes.md", Source: "notes.md"}}))
		testutil.FailErr(t, "sweep", f.folders.SweepHandovers(t.Context(), f.queue.reads.HandoverLeft))
		if staged := f.staged(t); !slices.Equal(staged, []string{task.ID}) {
			t.Fatalf("staged after a restart = %v, want the waiting job %s", staged, task.ID)
		}
		testutil.FailErr(t, "cancel", f.queue.Cancel(t.Context(), task.ID, nil))
		testutil.FailErr(t, "sweep", f.folders.SweepHandovers(t.Context(), f.queue.reads.HandoverLeft))
		if staged := f.staged(t); len(staged) != 0 {
			t.Fatalf("a canceled job keeps %v", staged)
		}
	})
}
