package worker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/pkg/api"
)

// The result and the landing say where the commits of a repository that only the worker has are. The
// command in the landing gets them, and a landing that fails leaves no copy.
func TestALandingSaysWhereTheWorkersOwnCommitsAre(t *testing.T) {
	source := t.TempDir()
	var oid string
	svc, id, _ := completedWorkerResult(t, source, func(branch string) {
		tool := filepath.Join(branch, "it's a tool")
		testutil.FailErr(t, "make folder", os.Mkdir(tool, 0o755))
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(tool, "file.txt"), []byte("made"), 0o644))
		gittest.InitCommit(t, tool, "made")
		oid = strings.TrimSpace(gittest.Run(t, tool, "rev-parse", "HEAD"))
	})
	task, _ := svc.Queue.Get(id)
	if !strings.Contains(task.Result.Summary, "it's a tool") {
		t.Errorf("the result does not name the repository: %q", task.Result.Summary)
	}

	branches, ok := svc.Branches.(*BranchService)
	if !ok {
		t.Fatal("no branch service")
	}
	svc.Workspace = branches.workspaces()
	coordinator, err := svc.Workspace.CheckpointCoordinator()
	testutil.FailErr(t, "recovery", err)
	kept := func() []string {
		records, err := coordinator.ListInterruptedRecords("")
		testutil.FailErr(t, "list recovered work", err)
		var dirs []string
		for _, record := range records {
			dirs = append(dirs, record.QuarantineDir)
		}
		return dirs
	}
	stop, cancel := context.WithCancel(t.Context())
	svc.beforeSettle = func(context.Context) { cancel() }
	if out, err := svc.PromoteOverlay(stop, "parent", id, api.PromoteOverlayInput{}); err == nil {
		t.Fatalf("landing that was stopped: %+v, %v", out, err)
	}
	if left := kept(); len(left) != 0 {
		t.Fatalf("a landing that was taken back left %v", left)
	}

	svc.beforeSettle = nil
	out, err := svc.PromoteOverlay(t.Context(), "parent", id, api.PromoteOverlayInput{})
	testutil.FailErr(t, "land", err)
	text, err := formatOverlayPromoteHostContent(t.Context(), id, out, api.ResultWorkerState{}, nil)
	testutil.FailErr(t, "say what landed", err)
	_, after, found := strings.Cut(text, "clone `")
	folder, _, closed := strings.Cut(after, "`")
	if !found || !closed {
		t.Fatalf("the landing does not say what to clone:\n%s", text)
	}
	clone := filepath.Join(t.TempDir(), "clone")
	gittest.Run(t, source, "clone", "-q", folder, clone)
	if got := strings.TrimSpace(gittest.Run(t, clone, "rev-parse", "HEAD")); got != oid {
		t.Fatalf("the clone is at %s, want %s", got, oid)
	}
}

// A checkpoint that cannot be read keeps no round from completing. The result says so instead.
func TestAResultSaysThatItsRepositoriesCouldNotBeRead(t *testing.T) {
	task := &api.WorkerTask{ID: "job", WorkspaceStateRoot: t.TempDir(), WorkspaceRoot: filepath.Join(t.TempDir(), "gone")}
	unread := resultRepositories(t.Context(), task, "cp-lost")
	if none := resultRepositories(t.Context(), task, ""); unread == "" || none != "" {
		t.Fatalf("unread checkpoint says %q, a round without one %q", unread, none)
	}
}

// A distribution can replace the text, and a text that cannot be rendered still leaves a result that says
// there is something.
func TestRepositoriesThatCannotBeListedAreStillSaid(t *testing.T) {
	site := t.TempDir()
	text := filepath.Join(site, "guidance", "enrich", "worker-repositories.md")
	testutil.FailErr(t, "make folder", os.MkdirAll(filepath.Dir(text), 0o755))
	testutil.FailErr(t, "write", os.WriteFile(text, []byte("{% if %}"), 0o644))
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{Site: site})))
	t.Cleanup(func() { guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t)) })
	for name, in := range map[string]guidance.WorkerRepositories{
		"kept":    {Kept: []guidance.KeptRepository{{Path: "tool"}}},
		"unsaved": {Unsaved: []guidance.UnsavedRepository{{Path: "tool", Reason: "unreadable"}}},
		"unread":  {Unread: true},
	} {
		if said, err := guidance.RenderWorkerRepositories(t.Context(), in); said == "" || err == nil {
			t.Errorf("%s: says %q, error %v", name, said, err)
		}
	}
}
