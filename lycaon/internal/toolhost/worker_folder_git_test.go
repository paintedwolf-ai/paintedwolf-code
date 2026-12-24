package toolhost

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// workerFolder is one worker's folder and the command entry the worker reaches it through.
type workerFolder struct {
	t       *testing.T
	root    string
	source  map[string]folderEntry
	program *programtest.Fixture
}

type folderEntry struct {
	mode    fs.FileMode
	content string
}

func newWorkerFolder(t *testing.T, mounted bool) *workerFolder {
	t.Helper()
	source, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve source", err)
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(source, "main.go"), []byte("package main\n"), 0o644))
	gittest.InitCommit(t, source, "initial")

	base := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", base)
	branches := enginepaths.WorkerBranchesRootUnder(base)
	privateGit, err := workspace.OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	program := newWorkerProgramFixture(t, privateGit)
	selector := platform.NewSelector(platform.Config{})
	if mounted {
		selector = workspace.HostSelector()
		selector.BudgetFor = adaptertest.ZeroBudget
	}
	records := filepath.Join(branches, ".adapter", "recovery")
	store, err := checkpoint.NewStore(filepath.Join(records, "checkpoints"))
	testutil.FailErr(t, "open checkpoint store", err)
	coordinator, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		RootDir: records, CheckpointStore: store, GitStore: privateGit.Store(), GitManager: privateGit,
		ProcessCtrl: recovery.RecordedProcessController{},
	})
	testutil.FailErr(t, "open recovery", err)
	manager := workspace.NewManager(branches, selector, workspace.Filesystem{}).WithRecovery(coordinator).WithPrivateGit(privateGit)
	const job = "job-folder"
	binding, err := manager.CreateWorkerWorkspace(t.Context(), source, job)
	testutil.FailErr(t, "create worker folder", err)
	t.Cleanup(func() {
		testutil.FailErr(t, "destroy worker folder", manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: job, Root: binding.Root}))
	})
	if got := binding.Selection.Facts.PreparationKind == adapter.PreparationMounted; got != mounted {
		t.Fatalf("mounted = %t, want %t: %+v", got, mounted, binding.Selection)
	}
	program.Dir = binding.Root
	program.Configure = func(tc *tools.ToolContext) {
		tc.Source.SourceWorkspaceKind, tc.Identity.WorkerJobID = api.SourceWorkspaceKindWorker, job
		tc.Source.WorkerBranchRoot, tc.Source.BranchWorkspace = binding.Root, writeLegWorkspace{}
		tc.Source.WorkerViewBoundary, tc.Source.RecordViewProcess = workspace.BranchViewBoundary(binding.Root), workspace.BranchProcessRecorder(binding.Root)
	}
	w := &workerFolder{t: t, root: binding.Root, program: program}
	w.source = w.snapshot()
	return w
}

func (w *workerFolder) run(source string) string {
	w.t.Helper()
	outcome := callComposedProgram(w.t, w.program, source)
	if outcome.Refusal != nil || outcome.Status != 0 {
		w.t.Fatalf("%s: %+v refusal %+v", source, outcome, outcome.Refusal)
	}
	return outcome.Stdout
}

func (w *workerFolder) capture() {
	w.t.Helper()
	handled, err := workspace.PublishBranchCheckpoint(w.t.Context(), w.root)
	testutil.FailErr(w.t, "capture folder", err)
	if !handled {
		w.t.Fatal("the folder has no view to capture through")
	}
}

// snapshot lists the folder's files and links outside .git.
func (w *workerFolder) snapshot() map[string]folderEntry {
	w.t.Helper()
	out := map[string]folderEntry{}
	testutil.FailErr(w.t, "walk folder", filepath.WalkDir(w.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if err == nil && d.Name() == ".git" {
				return fs.SkipDir
			}
			return err
		}
		if d.Name() == ".git" {
			return nil
		}
		rel, err := filepath.Rel(w.root, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			out[filepath.ToSlash(rel)] = folderEntry{mode: fs.ModeSymlink, content: target}
			return err
		}
		raw, err := os.ReadFile(path)
		out[filepath.ToSlash(rel)] = folderEntry{mode: info.Mode().Perm(), content: string(raw)}
		return err
	}))
	return out
}

// captured rebuilds the folder's content from its newest checkpoint and the source it started from.
func (w *workerFolder) captured() map[string]folderEntry {
	w.t.Helper()
	dir, id, ok := workspace.BranchCheckpoint(w.root)
	if !ok {
		w.t.Fatal("no checkpoint")
	}
	store, err := checkpoint.NewStore(dir)
	testutil.FailErr(w.t, "open checkpoint store", err)
	manifest, err := store.LoadManifest(id)
	testutil.FailErr(w.t, "load checkpoint", err)
	out := maps.Clone(w.source)
	for _, entry := range manifest.Entries {
		if entry.Path.Rel == ".git" || strings.HasPrefix(entry.Path.Rel, ".git/") {
			continue
		}
		if entry.Deleted || entry.Kind != layeredfs.EntryDirectory || entry.DirectoryReplaced {
			maps.DeleteFunc(out, func(rel string, _ folderEntry) bool {
				return rel == entry.Path.Rel || strings.HasPrefix(rel, entry.Path.Rel+"/")
			})
		}
	}
	for _, entry := range manifest.Entries {
		if entry.Deleted {
			continue
		}
		switch entry.Kind {
		case layeredfs.EntrySymlink:
			out[entry.Path.Rel] = folderEntry{mode: fs.ModeSymlink, content: entry.Final.LinkTarget}
		case layeredfs.EntryRegular:
			raw, err := store.ReadBlob(entry.Final.SHA256)
			testutil.FailErr(w.t, "read captured "+entry.Path.Rel, err)
			out[entry.Path.Rel] = folderEntry{mode: entry.Final.Mode.Perm(), content: string(raw)}
		default:
			delete(out, entry.Path.Rel)
		}
	}
	return out
}

// committed reads the files of HEAD.
func (w *workerFolder) committed() map[string]folderEntry {
	w.t.Helper()
	out := map[string]folderEntry{}
	for _, line := range strings.Split(strings.TrimSuffix(w.run("git ls-tree -r HEAD"), "\n"), "\n") {
		meta, name, _ := strings.Cut(line, "\t")
		mode := map[string]fs.FileMode{"100644": 0o644, "100755": 0o755, "120000": fs.ModeSymlink}[strings.Fields(meta)[0]]
		out[name] = folderEntry{mode: mode, content: w.run("git show HEAD:" + name)}
	}
	return out
}

func requireSameFolder(t *testing.T, what string, got, want map[string]folderEntry) {
	t.Helper()
	names := slices.Collect(maps.Keys(want))
	for name := range got {
		if _, ok := want[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var wrong []string
	for _, name := range names {
		if g, w := got[name], want[name]; g != w {
			wrong = append(wrong, fmt.Sprintf("%s: %v %q, want %v %q", name, g.mode, g.content, w.mode, w.content))
		}
	}
	if len(wrong) > 0 {
		t.Fatalf("%s: %d differences\n%s", what, len(wrong), strings.Join(wrong[:min(len(wrong), 12)], "\n"))
	}
}

func TestGitStatusKeepsWhatTheWorkerWroteAfterACapture(t *testing.T) {
	w := newWorkerFolder(t, false)
	w.run(`printf 'first\n' > main.go; printf 'temporary\n' > gone.txt`)
	w.capture()
	w.run(`printf 'second\n' > main.go; rm gone.txt`)
	if got := w.run(`git status --porcelain; cat main.go`); got != " M main.go\nsecond\n" {
		t.Fatalf("after git status the worker reads %q", got)
	}
}

// folderEdits are the ways a worker leaves a path changed. Programs it starts write the folder directly.
var folderEdits = map[string]func(path string) error{
	"write": func(path string) error {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		return os.WriteFile(path, fmt.Appendf(nil, "written %d\n", time.Now().UnixNano()), 0o644)
	},
	"same size and mtime": func(path string) error {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return ignoreAbsent(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		raw[0]++
		if err := os.WriteFile(path, raw, info.Mode().Perm()); err != nil {
			return err
		}
		return os.Chtimes(path, info.ModTime(), info.ModTime())
	},
	"delete": os.RemoveAll,
	"rename": func(path string) error {
		if err := os.RemoveAll(path + ".moved"); err != nil {
			return err
		}
		return ignoreAbsent(os.Rename(path, path+".moved"))
	},
	"to directory": func(path string) error {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		if err := os.Mkdir(path, 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(path, "inner"), []byte("inner\n"), 0o644)
	},
	"to link": func(path string) error {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		return os.Symlink("elsewhere", path)
	},
	"mode": func(path string) error {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return ignoreAbsent(err)
		}
		return os.Chmod(path, info.Mode().Perm()^0o111)
	},
}

func ignoreAbsent(err error) error {
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// Every pair of edits is made around every step between them, and every Git form follows.
func TestWorkerFolderStaysAsTheWorkerLeftIt(t *testing.T) {
	for _, kind := range []string{"materialized", "mounted"} {
		t.Run(kind, func(t *testing.T) { verifyWorkerFolder(newWorkerFolder(t, kind == "mounted")) })
	}
}

func verifyWorkerFolder(w *workerFolder) {
	t := w.t
	edits := slices.Sorted(maps.Keys(folderEdits))
	round := ""
	commit := func(message string) {
		w.run("git add -A; git commit -q -m " + message + " -- " + round)
	}
	between := map[string]func(){
		"capture": w.capture,
		"status":  func() { w.run("git status --porcelain") },
		"commit":  func() { commit("between") },
		"restore": func() { w.run(`printf 'unwanted\n' > main.go; git restore main.go`) },
	}
	after := map[string]func(want map[string]folderEntry){
		"status": func(map[string]folderEntry) { w.run("git status --porcelain") },
		"diff":   func(map[string]folderEntry) { w.run("git diff --stat") },
		"log":    func(map[string]folderEntry) { w.run("git log --oneline -n 1") },
		"commit": func(want map[string]folderEntry) {
			commit("after")
			requireSameFolder(t, "commit", w.committed(), want)
		},
		"capture": func(want map[string]folderEntry) {
			w.capture()
			requireSameFolder(t, "capture", w.captured(), want)
		},
	}
	rounds := 0
	for _, step := range slices.Sorted(maps.Keys(between)) {
		for _, form := range slices.Sorted(maps.Keys(after)) {
			rounds++
			round = fmt.Sprintf("round%02d", rounds)
			dir := filepath.Join(w.root, round)
			testutil.FailErr(t, "create round", os.Mkdir(dir, 0o755))
			path := func(first, second int) string { return filepath.Join(dir, fmt.Sprintf("f%d%d", first, second)) }
			each := func(edit func(first, second int) error) {
				for first := range edits {
					for second := range edits {
						testutil.FailErr(t, "edit folder", edit(first, second))
					}
				}
			}
			each(func(first, second int) error { return os.WriteFile(path(first, second), []byte("seed\n"), 0o644) })
			commit("seed")
			w.capture()
			each(func(first, second int) error { return folderEdits[edits[first]](path(first, second)) })
			between[step]()
			each(func(first, second int) error { return folderEdits[edits[second]](path(first, second)) })
			want := w.snapshot()
			after[form](want)
			requireSameFolder(t, step+" then "+form, w.snapshot(), want)
			// Keep later rounds small.
			testutil.FailErr(t, "remove round", os.RemoveAll(dir))
			commit("clean")
		}
	}
}
