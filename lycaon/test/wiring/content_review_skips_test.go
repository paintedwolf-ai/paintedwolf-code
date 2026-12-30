package wiring

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	wire "github.com/lycaon/lycaon/pkg/api"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type reviewSkipHarness struct {
	*Harness
	ctx        context.Context
	dir        string
	globalFile string
	tctx       tools.ToolContext
	skips      *hitl.ContentReviewSkips
	gate       *toolhost.ContentApplyService
}

func newReviewSkipHarness(t *testing.T) *reviewSkipHarness {
	t.Helper()
	h := BuildForTest(t)
	dir := t.TempDir()
	for _, name := range []string{"src/a.go", "src/b.go", "src/sub/a.go", "a.go"} {
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755))
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644))
	}
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)
	s := &reviewSkipHarness{
		Harness: h, ctx: h.OwnerCtx(t, t.Context()), dir: dir, globalFile: filepath.Join(t.TempDir(), "review.yaml"),
		skips: hitl.NewContentReviewSkips(h.DB),
	}
	s.tctx = h.CoordinatorToolContext(t, s.ctx, sess, dir)
	s.useReview(t)
	return s
}

func (s *reviewSkipHarness) useReview(t *testing.T) {
	t.Helper()
	review, err := settings.NewReviewStoreAt(s.globalFile)
	testutil.FailErr(t, "open review settings", err)
	s.gate = &toolhost.ContentApplyService{Mgr: s.Sessions.Checkpoints, Review: review, Skips: s.skips}
}

func (s *reviewSkipHarness) resolve(t *testing.T, tctx tools.ToolContext, name string) projectpaths.Resolved {
	t.Helper()
	resolved, err := projectpaths.ResolveWrite(s.ctx, nil, tctx, name)
	testutil.FailErr(t, "resolve "+name, err)
	return resolved
}

func (s *reviewSkipHarness) asks(t *testing.T, name string) bool {
	t.Helper()
	return s.toolAsks(t, "write", s.resolve(t, s.tctx, name), s.tctx)
}

func (s *reviewSkipHarness) toolAsks(t *testing.T, tool string, resolved projectpaths.Resolved, tctx tools.ToolContext) bool {
	t.Helper()
	need, err := s.gate.RequiresReview(s.ctx, tool, resolved, tctx)
	testutil.FailErr(t, "decide review", err)
	return need.Required
}

// skip answers name's review card with an approval that leaves the file out.
func (s *reviewSkipHarness) skip(t *testing.T, name string, duration wire.ContentReviewSkipDuration) {
	t.Helper()
	resolved := s.resolve(t, s.tctx, name)
	done := make(chan error, 1)
	go func() {
		_, err := applyReviewedText(s.ctx, s.gate, "write", resolved, nil, "approved", s.tctx)
		done <- err
	}()
	var id string
	testutil.WaitFor(t, "the review card is pending", func() bool {
		pending, err := s.Sessions.Checkpoints.ListPending(s.ctx, s.tctx.Identity.SessionID, PtrKind(wire.CheckpointKindContentApply))
		if err == nil && len(pending) == 1 {
			id = pending[0].ID
		}
		return id != ""
	})
	_, err := s.Sessions.Checkpoints.ResolveCheckpoint(s.ctx, s.tctx.Identity.SessionID, id, wire.CheckpointKindContentApply, nil,
		&hitl.ContentApplyResolve{Decision: wire.ContentApplyApprove, SkipReview: duration})
	testutil.FailErr(t, "approve and skip", err)
	testutil.FailErr(t, "gate the approved edit", <-done)
}

func (s *reviewSkipHarness) removeSkips(t *testing.T) {
	t.Helper()
	skips, err := s.skips.List(s.ctx, s.tctx.Identity.ProjectID, time.Now())
	testutil.FailErr(t, "list skips", err)
	for _, skip := range skips {
		testutil.FailErr(t, "remove skip", s.skips.Remove(s.ctx, s.tctx.Identity.ProjectID, skip.ID))
	}
}

// laterSkips reads the skips as they stand after a wait.
type laterSkips struct {
	toolhost.ContentReviewSkipSource
	wait time.Duration
}

func (l laterSkips) List(ctx context.Context, projectID string, now time.Time) ([]hitl.ContentReviewSkip, error) {
	return l.ContentReviewSkipSource.List(ctx, projectID, now.Add(l.wait))
}

// A skip covers the file on the card, for every tool, until it ends or is
// removed. Whatever rule asked, its neighbours still ask and no rule changes.
func TestSkippedReviewCoversOnlyTheFileOnTheCard(t *testing.T) {
	s := newReviewSkipHarness(t)
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "load native tools", err)
	projectFile := filepath.Join(s.dir, settingsoverlay.DirName(), settingsoverlay.BasenameReview)
	testutil.FailErr(t, "create overlay", os.MkdirAll(filepath.Dir(projectFile), 0o755))

	files := map[string]string{"global": s.globalFile, "project": projectFile}
	for origin, file := range files {
		for _, pattern := range []string{"*", "**", "src/**", "src", "src/a.go", "**/a.go"} {
			for duration, ends := range map[wire.ContentReviewSkipDuration]bool{wire.ContentReviewSkipDay: true, wire.ContentReviewSkipAlways: false} {
				t.Run(origin+" "+pattern+" "+string(duration), func(t *testing.T) {
					rules := []byte("review_paths:\n  - path: '" + pattern + "'\n")
					testutil.FailErr(t, "write rules", os.WriteFile(file, rules, 0o600))
					defer func() { testutil.FailErr(t, "remove rules", os.Remove(file)) }()
					s.useReview(t)
					neighbours := map[string]bool{"src/b.go": false, "src/sub/a.go": false, "a.go": false}
					for name := range neighbours {
						neighbours[name] = s.asks(t, name)
					}

					s.skip(t, "src/a.go", duration)

					for _, tool := range cfg.ContentMutatingTools() {
						if s.toolAsks(t, tool, s.resolve(t, s.tctx, "src/a.go"), s.tctx) {
							t.Errorf("%s asks for the skipped file", tool)
						}
					}
					for name, asked := range neighbours {
						if got := s.asks(t, name); got != asked {
							t.Errorf("%s asks = %v after the skip, was %v", name, got, asked)
						}
					}
					s.gate.Skips = laterSkips{s.skips, 24 * time.Hour}
					if got := s.asks(t, "src/a.go"); got != ends {
						t.Errorf("asks after a day = %v, want %v", got, ends)
					}
					s.gate.Skips = s.skips
					s.removeSkips(t)
					if !s.asks(t, "src/a.go") {
						t.Error("the file does not ask after its skip was removed")
					}
					if after, err := os.ReadFile(file); err != nil || string(after) != string(rules) {
						t.Errorf("rules after the skip = %q, %v", after, err)
					}
				})
			}
		}
	}
}

// A skip belongs to the file an edit lands in, not to the text of its path.
func TestSkippedReviewFollowsTheFileNotTheSpelling(t *testing.T) {
	s := newReviewSkipHarness(t)
	testutil.FailErr(t, "review everything", s.gate.Review.PutGlobal(settings.ReviewConfig{ReviewPaths: []settings.ContentReviewRule{{Path: "**"}}}))
	s.skip(t, "src/a.go", wire.ContentReviewSkipAlways)
	file := filepath.Join(s.dir, "src", "a.go")
	original, err := os.Stat(file)
	testutil.FailErr(t, "stat skipped file", err)

	testutil.FailErr(t, "link to the skipped file", os.Symlink(file, filepath.Join(s.dir, "alias.go")))
	testutil.FailErr(t, "link to its folder", os.Symlink(filepath.Join(s.dir, "src"), filepath.Join(s.dir, "folder")))
	for _, name := range []string{"src/a.go", "./src/a.go", file, "SRC/A.go", "src/a.go ", "alias.go", "folder/a.go", "folder/b.go"} {
		path := name
		if !filepath.IsAbs(path) {
			path = filepath.Join(s.dir, name)
		}
		info, err := os.Stat(path)
		same := err == nil && os.SameFile(info, original)
		if asks := s.asks(t, name); asks == same {
			t.Errorf("%q asks = %v while same file = %v", name, asks, same)
		}
	}

	// The worker's own copy of the file is the same file of the project.
	branch := t.TempDir()
	worker := s.tctx
	worker.Source.WorkerBranchRoot = branch
	for _, name := range []string{"src/a.go", "src/b.go"} {
		copied := projectpaths.Resolved{Abs: filepath.Join(branch, name), DisplayPath: name, ScopeRel: name,
			Root: projectroot.RootRef{ID: projectroot.WorkerBranchRootID, Path: branch}}
		if asks := s.toolAsks(t, "write", copied, worker); asks != (name != "src/a.go") {
			t.Errorf("worker copy of %s asks = %v", name, asks)
		}
	}

	testutil.FailErr(t, "move the skipped file", os.Rename(file, filepath.Join(s.dir, "src", "moved.go")))
	if !s.asks(t, "src/moved.go") {
		t.Error("the skip followed the file to a new place")
	}
	testutil.FailErr(t, "link the old place elsewhere", os.Symlink(filepath.Join(s.dir, "src", "b.go"), file))
	if !s.asks(t, "src/a.go") {
		t.Error("the skip covers another file through a link")
	}
}

type failingSkips struct{}

func (failingSkips) List(context.Context, string, time.Time) ([]hitl.ContentReviewSkip, error) {
	return nil, errors.New("store unavailable")
}

type workflowReview struct {
	review *workflowdef.PhaseContentReview
	err    error
}

func (w workflowReview) ContentReview(context.Context, string) (string, *workflowdef.PhaseContentReview, error) {
	return "Release", w.review, w.err
}

// Only a skip that was read lifts a review, and only one the settings ask for.
func TestReviewStaysWhenItsPolicyCannotBeRead(t *testing.T) {
	s := newReviewSkipHarness(t)
	testutil.FailErr(t, "review everything", s.gate.Review.PutGlobal(settings.ReviewConfig{ReviewPaths: []settings.ContentReviewRule{{Path: "**"}}}))
	s.skip(t, "src/a.go", wire.ContentReviewSkipAlways)
	for name, tc := range map[string]struct {
		skips    toolhost.ContentReviewSkipSource
		workflow toolhost.WorkflowReviewSource
		asks     bool
	}{
		"skipped":            {skips: s.skips},
		"no workflow review": {skips: s.skips, workflow: workflowReview{}},
		"skips unreadable":   {skips: failingSkips{}, asks: true},
		"workflow review":    {skips: s.skips, workflow: workflowReview{review: &workflowdef.PhaseContentReview{Paths: []string{"src/**"}}}, asks: true},
	} {
		t.Run(name, func(t *testing.T) {
			s.gate.Skips, s.gate.Workflow = tc.skips, tc.workflow
			if got := s.asks(t, "src/a.go"); got != tc.asks {
				t.Fatalf("asks = %v, want %v", got, tc.asks)
			}
		})
	}
	s.gate.Skips, s.gate.Workflow = s.skips, workflowReview{err: errors.New("run unavailable")}
	if need, err := s.gate.RequiresReview(s.ctx, "write", s.resolve(t, s.tctx, "src/a.go"), s.tctx); err == nil {
		t.Fatalf("a workflow review that cannot be read decided %+v for a skipped file", need)
	}
	if rules := s.gate.Review.Get(llm.SettingsScopeProject, s.dir).ReviewPaths; len(rules) != 1 {
		t.Fatalf("review rules = %+v", rules)
	}
}

func TestContentApplyPartialReturnsOneHostComposedResult(t *testing.T) {
	h := BuildForTest(t)
	ctx := h.OwnerCtx(t, context.Background())
	projectDir := t.TempDir()
	review := mustReviewStore(t, h.ConfigRoot)
	testutil.FailErr(t, "enable review policy", review.PutProject(projectDir, settings.ReviewConfig{
		ReviewPaths: []settings.ContentReviewRule{{Path: "**"}},
	}))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, projectDir)
	testutil.FailErr(t, "create test session", err)
	gate := &toolhost.ContentApplyService{Mgr: h.Sessions.Checkpoints, Review: review}
	before := "one\nkeep a\nkeep b\nthree\n"
	type gateResult struct {
		content string
		err     error
	}
	done := make(chan gateResult, 1)
	go func() {
		content, gateErr := applyReviewedText(ctx, gate, "edit", projectpaths.Resolved{DisplayPath: "notes.txt"}, &before, "ONE\nkeep a\nkeep b\nTHREE\n", tools.ToolContext{
			Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: projectDir, IsPrimary: true}},
				ActiveRootID: "r1"},
			Identity: tools.InvocationIdentity{SessionID: sess.ID,
				ProjectID: testdbseed.DefaultProjectID},
		})
		done <- gateResult{content: content, err: gateErr}
	}()

	var checkpointID, selectedHunk string
	testutil.WaitFor(t, "the content apply card is pending", func() bool {
		pending, listErr := h.Sessions.Checkpoints.ListPending(ctx, sess.ID, PtrKind(wire.CheckpointKindContentApply))
		if listErr != nil || len(pending) != 1 || pending[0].ContentApply == nil || len(pending[0].ContentApply.Hunks) != 2 {
			return false
		}
		checkpointID = pending[0].ID
		selectedHunk = pending[0].ContentApply.Hunks[1].ID
		return true
	})
	_, err = h.Sessions.Checkpoints.ResolveCheckpoint(ctx, sess.ID, checkpointID, wire.CheckpointKindContentApply, nil, &hitl.ContentApplyResolve{
		Decision: wire.ContentApplyApprovePartial, ApprovedHunks: []string{selectedHunk},
	})
	testutil.FailErr(t, "approve selected host hunk", err)
	result := <-done
	testutil.FailErr(t, "content_apply gate", result.err)
	if want := "one\nkeep a\nkeep b\nTHREE\n"; result.content != want {
		t.Fatalf("composed content = %q, want %q", result.content, want)
	}
}
