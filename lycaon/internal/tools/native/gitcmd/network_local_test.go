package gitcmd

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// launchRecorder keeps the file authority each confined launch was bound with.
type launchRecorder struct {
	mu            sync.Mutex
	reads, writes []string
}

type launchFunc[S any] func(context.Context, tools.ToolContext, string, string, S) (lycexec.LaunchPlan, func(context.Context, tools.AgentLaunchOutcome), error)

// record wraps next, whatever host sockets or services its launch takes.
func record[S any](r *launchRecorder, next launchFunc[S]) func(context.Context, tools.ToolContext, string, string, S) (lycexec.LaunchPlan, func(context.Context, tools.AgentLaunchOutcome), error) {
	return func(ctx context.Context, tc tools.ToolContext, subject, line string, host S) (lycexec.LaunchPlan, func(context.Context, tools.AgentLaunchOutcome), error) {
		r.mu.Lock()
		r.reads = append(r.reads, tc.Files.SessionReadPaths...)
		r.writes = append(r.writes, tc.Files.GrantedWriteRoots...)
		r.mu.Unlock()
		return next(ctx, tc, subject, line, host)
	}
}

func (r *launchRecorder) reset() {
	r.mu.Lock()
	r.reads, r.writes = nil, nil
	r.mu.Unlock()
}

func (h *harness) approveWrite(paths ...string) {
	h.t.Helper()
	h.approveLocalPaths(true, paths...)
}

func (h *harness) approveLocalPaths(write bool, paths ...string) {
	h.t.Helper()
	access := pathgrant.AccessRead
	if write {
		access = pathgrant.AccessWrite
	}
	for _, path := range paths {
		h.tc.Files.ApprovedFileAccess = append(h.tc.Files.ApprovedFileAccess, pathgrant.Path{Path: path, Access: access})
	}
	bound, err := projectpaths.NewProgramPaths(h.t.Context(), h.owners.Boundary, h.tc, "")
	testutil.FailErr(h.t, "bind approved Git targets", err)
	h.paths = bound
}

func (h *harness) bareRemote(t *testing.T, name string) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval remote parent", err)
	dir := filepath.Join(parent, name)
	if out, stderr, status := h.direct(parent, "init", "--bare", "-q", "-b", "main", dir); status != 0 {
		t.Fatalf("init bare: %d %s %s", status, out, stderr)
	}
	return dir
}

// A local remote's launch carries every directory Git opens through it: the
// path a file://localhost URL names and an alternate store outside it, which
// Git only reads.
func TestLocalRemotesAdmitEveryDirectoryGitOpens(t *testing.T) {
	h := newHarness(t)
	h.git("reset", "--hard", "HEAD")
	h.git("clean", "-fd")
	recorder := &launchRecorder{}
	h.owners.Launch = record(recorder, UnconfinedLaunch)

	origin := h.bareRemote(t, "origin.git")
	alternate := h.bareRemote(t, "alternate.git")
	testutil.FailErr(t, "write alternates", os.WriteFile(filepath.Join(origin, "objects", "info", "alternates"), []byte(filepath.Join(alternate, "objects")+"\n"), 0o644))
	h.git("remote", "add", "origin", "file://localhost"+filepath.ToSlash(origin))

	h.exec("git", "push", "origin", "main").refused(t, "unapproved local remote", "SURVEY_PATH_ESCAPE")
	h.approveWrite(origin)
	h.exec("git", "push", "origin", "main").refused(t, "unapproved alternate object store", "SURVEY_PATH_ESCAPE")
	h.approveLocalPaths(false, filepath.Join(alternate, "objects"))
	if push := h.exec("git", "push", "origin", "main"); push.err != nil || push.result.Status != 0 {
		t.Fatalf("push: %+v %v %s", push.result, push.err, push.stderr)
	}
	// The object store lies inside the remote path the launch already writes.
	if !slices.Contains(recorder.writes, origin) {
		t.Fatalf("push launch writes %v, want %s", recorder.writes, origin)
	}
	if !slices.Contains(recorder.reads, filepath.Join(alternate, "objects")) || slices.Contains(recorder.writes, filepath.Join(alternate, "objects")) {
		t.Fatalf("push launch reads %v, writes %v; want the alternate read only", recorder.reads, recorder.writes)
	}

	recorder.reset()
	h.approveLocalPaths(false, origin)
	if fetch := h.exec("git", "fetch", "origin"); fetch.err != nil || fetch.result.Status != 0 {
		t.Fatalf("fetch: %+v %v %s", fetch.result, fetch.err, fetch.stderr)
	}
	if !slices.Contains(recorder.reads, origin) || len(recorder.writes) != 0 && slices.Contains(recorder.writes, origin) {
		t.Fatalf("fetch launch reads %v, writes %v", recorder.reads, recorder.writes)
	}
}

// A remote helper runs a local program its URL names; agent Git refuses it.
func TestRemoteHelperURLsRefuse(t *testing.T) {
	h := newHarness(t)
	h.exec("git", "ls-remote", "testhelper::anything").refused(t, "remote helper", "COMMAND_OPERAND_INVALID")
}

// A push the remote rejects may already have updated other refs, so it
// settles with an unknown effect rather than none.
func TestRejectedPushSettlesUnknown(t *testing.T) {
	h := newHarness(t)
	h.git("reset", "--hard", "HEAD")
	h.git("clean", "-fd")
	origin := h.bareRemote(t, "origin.git")
	h.git("remote", "add", "origin", origin)
	h.git("push", "-q", "origin", "main")
	other := filepath.Join(t.TempDir(), "other")
	if out, stderr, status := h.direct(filepath.Dir(other), "clone", "-q", origin, other); status != 0 {
		t.Fatalf("clone: %d %s %s", status, out, stderr)
	}
	testutil.FailErr(t, "advance", os.WriteFile(filepath.Join(other, "ahead.txt"), []byte("ahead\n"), 0o644))
	for _, args := range [][]string{{"add", "ahead.txt"}, {"-c", "user.name=t", "-c", "user.email=t@example.test", "commit", "-q", "-m", "ahead"}, {"push", "-q", "origin", "main"}} {
		if out, stderr, status := h.direct(other, args...); status != 0 {
			t.Fatalf("git %v: %d %s %s", args, status, out, stderr)
		}
	}
	h.write("behind.txt", "behind\n")
	h.git("add", "behind.txt")
	h.git("commit", "-q", "-m", "behind")
	h.approveWrite(origin)
	push := h.exec("git", "push", "origin", "main")
	if push.result.Status == 0 || push.result.EffectCertainty != toolcontract.EffectUnknown {
		t.Fatalf("rejected push settled %+v, want a failure with unknown effect", push.result)
	}
}

func TestPullPreparesDraftsOnlyWithAFetchedCommit(t *testing.T) {
	for _, remoteHasCommit := range []bool{false, true} {
		name := "empty remote"
		if remoteHasCommit {
			name = "fast-forward"
		}
		t.Run(name, func(t *testing.T) {
			h, drafts, events := draftHarness(t)
			h.clean()
			origin := h.bareRemote(t, "origin.git")
			h.git("remote", "add", "origin", origin)
			if remoteHasCommit {
				advanceDraftTestRemote(t, h, origin)
			}
			h.approveLocalPaths(false, origin)
			drafts.Type("notes.txt", "typed by the person\n")
			result := h.exec("git", "pull", "--ff-only", "origin")
			if events.count("launch") != 1 {
				t.Fatalf("pull did not bind its fetch: %v", events.events)
			}
			if !remoteHasCommit {
				if result.result.Status == 0 || events.count("save") != 0 || !h.absent("notes.txt") {
					t.Fatalf("nothing fetched to merge: status=%d, preparations=%v", result.result.Status, events.events)
				}
				return
			}
			if result.err != nil || result.result.Status != 0 {
				t.Fatalf("pull: %+v %v %s", result.result, result.err, result.stderr)
			}
			if events.count("save") != 1 || h.read("notes.txt") != "typed by the person\n" || h.read("ahead.txt") != "ahead\n" {
				t.Fatalf("pull did not publish the draft and integrate the fetched commit: %v", events.events)
			}
		})
	}
}

func advanceDraftTestRemote(t *testing.T, h *harness, origin string) {
	t.Helper()
	h.git("push", "-q", "-u", "origin", "main")
	parent := t.TempDir()
	other := filepath.Join(parent, "other")
	if out, stderr, status := h.direct(parent, "clone", "-q", origin, other); status != 0 {
		t.Fatalf("clone: %d %s %s", status, out, stderr)
	}
	testutil.FailErr(t, "write upstream change", os.WriteFile(filepath.Join(other, "ahead.txt"), []byte("ahead\n"), 0o644))
	for _, args := range [][]string{{"add", "ahead.txt"}, {"-c", "user.name=t", "-c", "user.email=t@example.test", "commit", "-q", "-m", "ahead"}, {"push", "-q", "origin", "main"}} {
		if out, stderr, status := h.direct(other, args...); status != 0 {
			t.Fatalf("git %v: %d %s %s", args, status, out, stderr)
		}
	}
}

// git init and git worktree add and remove bind their launch with the
// directory whose entry they create or remove, so an approved path outside
// the project is writable.
func TestTargetFormsLaunchWithTheirTarget(t *testing.T) {
	h := newHarness(t)
	recorder := &launchRecorder{}
	h.owners.Launch = record(recorder, UnconfinedLaunch)
	outside, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "outside", err)

	fresh, side := filepath.Join(outside, "fresh"), filepath.Join(outside, "side")
	h.exec("git", "init", "-q", fresh).refused(t, "unapproved init target", "SURVEY_PATH_ESCAPE")
	h.approveWrite(fresh, side)
	if r := h.exec("git", "init", "-q", fresh); r.err != nil || r.result.Status != 0 {
		t.Fatalf("init: %+v %v %s", r.result, r.err, r.stderr)
	}
	if !slices.Contains(recorder.writes, outside) {
		t.Fatalf("init launch writes %v, want %s", recorder.writes, outside)
	}
	recorder.reset()
	if r := h.exec("git", "worktree", "add", "-b", "side", side); r.err != nil || r.result.Status != 0 {
		t.Fatalf("worktree add: %+v %v %s", r.result, r.err, r.stderr)
	}
	if !slices.Contains(recorder.writes, outside) {
		t.Fatalf("worktree launch writes %v, want %s", recorder.writes, outside)
	}
	recorder.reset()
	if r := h.exec("git", "worktree", "remove", side); r.err != nil || r.result.Status != 0 {
		t.Fatalf("worktree remove: %+v %v %s", r.result, r.err, r.stderr)
	}
	if !slices.Contains(recorder.writes, outside) {
		t.Fatalf("worktree remove launch writes %v, want its parent %s", recorder.writes, outside)
	}
}

func TestPullReportsFetchEffectWhenMergeIsRefused(t *testing.T) {
	h := newHarness(t)
	h.git("reset", "--hard", "HEAD")
	h.git("clean", "-fd")
	origin := h.bareRemote(t, "origin.git")
	h.git("remote", "add", "origin", origin)
	advanceDraftTestRemote(t, h, origin)
	h.approveLocalPaths(false, origin)

	h.tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error {
		return &toolrejection.ToolReject{
			Code: policycode.FileChangeApprovalUnavailable,
			Data: map[string]any{"reason": "declined"},
		}
	}

	pull := h.exec("git", "pull", "--ff-only", "origin", "main")
	if pull.err == nil && pull.result.Status == 0 {
		t.Fatalf("expected pull refusal after fetch, got %+v", pull.result)
	}
	if pull.result.EffectCertainty == toolcontract.EffectNone {
		t.Fatalf("pull refused after fetch reported EffectNone: %+v", pull.result)
	}
	if got := strings.TrimSpace(h.git("rev-parse", "FETCH_HEAD")); got == "" {
		t.Fatal("expected FETCH_HEAD to be populated by completed fetch")
	}
}

func TestPullReportsFetchEffectWhenMergeFails(t *testing.T) {
	h := newHarness(t)
	h.git("reset", "--hard", "HEAD")
	h.git("clean", "-fd")
	origin := h.bareRemote(t, "origin.git")
	h.git("remote", "add", "origin", origin)
	advanceDraftTestRemote(t, h, origin)

	// Diverge local main so git pull --ff-only fetches the new remote commit, then fails to merge.
	h.write("local.txt", "diverged\n")
	h.git("add", "local.txt")
	h.git("commit", "-q", "-m", "local diverged commit")
	h.approveLocalPaths(false, origin)

	pull := h.exec("git", "pull", "--ff-only", "origin", "main")
	if pull.err == nil && pull.result.Status == 0 {
		t.Fatalf("expected --ff-only pull failure after fetch, got %+v", pull.result)
	}
	if pull.result.EffectCertainty == toolcontract.EffectNone {
		t.Fatalf("pull whose merge failed after fetch reported EffectNone: %+v", pull.result)
	}
	if got := strings.TrimSpace(h.git("rev-parse", "FETCH_HEAD")); got == "" {
		t.Fatal("expected FETCH_HEAD to be populated by completed fetch")
	}
}

func TestPullRefusedBeforeFetchReportsNoEffect(t *testing.T) {
	h := newHarness(t)
	h.git("reset", "--hard", "HEAD")
	h.git("clean", "-fd")
	origin := h.bareRemote(t, "origin.git")
	h.git("remote", "add", "origin", origin)
	advanceDraftTestRemote(t, h, origin)

	// Do not approve origin: pull must be refused before running git fetch.
	pull := h.exec("git", "pull", "--ff-only", "origin", "main")
	pull.refused(t, "unapproved local remote pull", "SURVEY_PATH_ESCAPE")
	if pull.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("pull refused before fetch reported %q, want %q", pull.result.EffectCertainty, toolcontract.EffectNone)
	}
}
