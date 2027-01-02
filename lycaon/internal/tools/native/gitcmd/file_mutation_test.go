package gitcmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestRemoveTrackedFiles(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		args      []string
		preRemove string
		status    int
		retained  bool
		output    string
	}{
		{"clean", []string{"rm", "--", "sub/b.txt"}, "", 0, false, "rm 'sub/b.txt'\n"},
		{"cached", []string{"rm", "--cached", "--", "sub/b.txt"}, "", 0, true, "rm 'sub/b.txt'\n"},
		{"missing", []string{"rm", "--", "sub/b.txt"}, "sub/b.txt", 0, false, "rm 'sub/b.txt'\n"},
		{"force", []string{"rm", "-f", "--", "a.txt"}, "", 0, false, "rm 'a.txt'\n"},
		{"dry", []string{"rm", "--dry-run", "--", "sub/b.txt"}, "", 0, true, "rm 'sub/b.txt'\n"},
		{"quiet", []string{"rm", "-q", "--", "sub/b.txt"}, "", 0, false, ""},
		{"recursive", []string{"rm", "-r", "--", "sub"}, "", 0, false, "rm 'sub/b.txt'\n"},
		{"unmatched", []string{"rm", "--ignore-unmatch", "--", "absent"}, "", 0, true, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newApplyHarness(t)
			if test.preRemove != "" {
				testutil.FailErr(t, "pre-remove tracked file", os.Remove(filepath.Join(h.root, test.preRemove)))
			}
			before := h.git("ls-files", "--stage")
			got := h.exec(append([]string{"git"}, test.args...)...)
			testutil.FailErr(t, "remove", got.err)
			if got.result.Status != test.status || got.stdout != test.output || got.stderr != "" {
				t.Fatalf("result %+v stdout %q stderr %q", got.result, got.stdout, got.stderr)
			}
			name := "sub/b.txt"
			if test.name == "force" {
				name = "a.txt"
			}
			if h.absent(name) == test.retained {
				t.Fatalf("retained=%v", !h.absent(name))
			}
			after := h.git("ls-files", "--stage")
			if test.name == "dry" || test.name == "unmatched" {
				if after != before {
					t.Fatal("no-effect command changed index")
				}
				if got.result.EffectCertainty != toolcontract.EffectNone {
					t.Fatal("dry run reported effects")
				}
			} else {
				if strings.Contains(after, "\t"+name+"\n") {
					t.Fatalf("index still contains removed entry %s:\n%s", name, after)
				}
				if !strings.Contains(after, "\tstaged.txt\n") {
					t.Fatalf("unrelated staging changed:\n%s", after)
				}
				if got.result.EffectCertainty != toolcontract.EffectCompleted {
					t.Fatalf("remove effect certainty = %q, want completed", got.result.EffectCertainty)
				}
			}
		})
	}
}

func TestRemoveSafety(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		staged bool
		work   string
		cached bool
		reason string
	}{
		{"local", false, "local\n", false, "local modifications"},
		{"staged", true, "index\n", false, "changes staged in the index"},
		{"both", true, "work\n", false, "staged content different from both the\nfile and the HEAD"},
		{"cached-both", true, "work\n", true, "staged content different from both the\nfile and the HEAD"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newApplyHarness(t)
			if test.staged {
				h.write("a.txt", "index\n")
				h.git("add", "a.txt")
			}
			h.write("a.txt", test.work)
			before := h.git("ls-files", "--stage")
			args := []string{"git", "rm"}
			if test.cached {
				args = append(args, "--cached")
			}
			got := h.exec(append(args, "--", "a.txt")...)
			testutil.FailErr(t, "safety refusal", got.err)
			if got.result.Status != 1 || !strings.Contains(got.stderr, test.reason) || got.stdout != "" || got.result.EffectCertainty != toolcontract.EffectNone {
				t.Fatalf("got %+v %q %q", got.result, got.stdout, got.stderr)
			}
			if h.read("a.txt") != test.work || h.git("ls-files", "--stage") != before {
				t.Fatal("refusal had effects")
			}
		})
	}
}

func TestMoveTracksIndexContentAndSession(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	got := h.exec("git", "mv", "-v", "--", "a.txt", "renamed.txt")
	testutil.FailErr(t, "move", got.err)
	if got.result.Status != 0 || got.stdout != "Renaming a.txt to renamed.txt\n" || !h.absent("a.txt") || h.read("renamed.txt") != "one\nTWO\nthree\n" {
		t.Fatalf("move %+v %q %q", got.result, got.stdout, got.stderr)
	}
	if got := h.git("show", ":renamed.txt"); got != "one\ntwo\nthree\n" {
		t.Fatalf("index changed saved content %q", got)
	}
	if staged := h.git("diff", "--cached", "--name-status"); !strings.Contains(staged, "R100\ta.txt\trenamed.txt") || !strings.Contains(staged, "staged.txt") {
		t.Fatalf("staging %q", staged)
	}
	paths := sessionStaged(h.owners, h.tc.ChatSessionID(), h.root)
	if strings.Join(paths, ",") != "a.txt,renamed.txt" {
		t.Fatalf("session staging %q", paths)
	}
}

func TestMoveDirectoryAndSkip(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	h.write("sub/untracked", "keep\n")
	testutil.FailErr(t, "destination", os.Mkdir(filepath.Join(h.root, "destination"), 0755))
	got := h.exec("git", "mv", "-k", "--", "absent", "sub", "destination")
	testutil.FailErr(t, "move", got.err)
	if got.result.Status != 0 || !h.absent("sub") || h.read("destination/sub/b.txt") != "bee\n" || h.read("destination/sub/untracked") != "keep\n" {
		t.Fatalf("move %+v %q", got.result, got.stderr)
	}
	if staged := h.git("diff", "--cached", "--name-status"); !strings.Contains(staged, "sub/b.txt\tdestination/sub/b.txt") {
		t.Fatalf("staging %q", staged)
	}
}

func TestFileMutationDenialAndLaterIndexFailure(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"rm", "mv"} {
		for _, later := range []bool{false, true} {
			t.Run(command+map[bool]string{false: "-denied", true: "-index-failure"}[later], func(t *testing.T) {
				t.Parallel()
				h := newApplyHarness(t)
				// Only a tracked file missing on disk is asked about in the index.
				h.write("sub/gone.txt", "gone\n")
				h.git("add", "--", "sub/gone.txt")
				h.git("commit", "-q", "-m", "add gone", "--", "sub/gone.txt")
				testutil.FailErr(t, "remove a tracked file", os.Remove(filepath.Join(h.root, "sub", "gone.txt")))
				original := h.git("ls-files", "--stage")
				h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
					if !later || len(changes) > 0 && changes[0].Preview.Target == "index" {
						return &toolrejection.ToolReject{Code: policycode.GitOperationPrecondition, Data: map[string]any{"reason": "fixture_denial"}}
					}
					return nil
				}
				args := []string{"git", "rm", "-r", "--", "sub"}
				if command == "mv" {
					args = []string{"git", "mv", "--", "sub", "moved"}
				}
				got := h.exec(args...)
				if got.err == nil {
					t.Fatal("expected review failure")
				}
				certainty := toolcontract.EffectNone
				if later {
					certainty = toolcontract.EffectCompleted
				}
				if got.result.EffectCertainty != certainty || h.absent("sub/b.txt") != later || h.git("ls-files", "--stage") != original {
					t.Fatalf("partial result %+v absent=%v", got.result, h.absent("sub/b.txt"))
				}
			})
		}
	}
}

func TestFileMutationDryRunAndPathRefusals(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	original := h.git("ls-files", "--stage")
	got := h.exec("git", "mv", "-n", "--", "sub/b.txt", "next.txt")
	testutil.FailErr(t, "dry move", got.err)
	if got.stdout != "Checking rename of 'sub/b.txt' to 'next.txt'\nRenaming sub/b.txt to next.txt\n" || got.result.EffectCertainty != toolcontract.EffectNone || h.absent("sub/b.txt") || h.git("ls-files", "--stage") != original {
		t.Fatalf("dry move %+v %q", got.result, got.stdout)
	}
	for _, args := range [][]string{{"git", "rm", "--", ":(glob)*"}, {"git", "mv", "--", "sub/b.txt", "../outside"}, {"git", "rm", "--", "../outside"}} {
		got := h.exec(args...)
		if got.err == nil || got.result.EffectCertainty != toolcontract.EffectNone {
			t.Fatalf("path refusal %+v %v", got.result, got.err)
		}
	}
}

func TestMoveForceAndSymbolicLink(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	h.write("destination", "replaced\n")
	got := h.exec("git", "mv", "-f", "--", "sub/b.txt", "destination")
	testutil.FailErr(t, "force move", got.err)
	if got.result.Status != 0 || got.stderr != "warning: overwriting 'destination'\n" || h.read("destination") != "bee\n" {
		t.Fatalf("force move %+v %q", got.result, got.stderr)
	}
	testutil.FailErr(t, "symbolic link", os.Symlink("a.txt", filepath.Join(h.root, "link")))
	h.git("add", "link")
	got = h.exec("git", "mv", "--", "link", "moved-link")
	testutil.FailErr(t, "move link", got.err)
	if got.result.Status != 0 {
		t.Fatalf("move link %+v %q", got.result, got.stderr)
	}
	target, err := os.Readlink(filepath.Join(h.root, "moved-link"))
	testutil.FailErr(t, "read moved link", err)
	if target != "a.txt" || !strings.HasPrefix(h.git("ls-files", "--stage", "--", "moved-link"), "120000 ") {
		t.Fatal("symbolic link type changed")
	}
	got = h.exec("git", "rm", "-q", "--cached", "--", "moved-link")
	testutil.FailErr(t, "untrack link", got.err)
	if got.result.Status != 0 || h.absent("moved-link") || h.git("ls-files", "--", "moved-link") != "" {
		t.Fatalf("untrack link %+v %q", got.result, got.stderr)
	}
	h.git("add", "moved-link")
	kept := h.read("a.txt")
	got = h.exec("git", "rm", "-f", "--", "moved-link")
	testutil.FailErr(t, "remove link", got.err)
	if got.result.Status != 0 || !h.absent("moved-link") || h.git("ls-files", "--", "moved-link") != "" || h.read("a.txt") != kept {
		t.Fatalf("remove link %+v %q", got.result, got.stderr)
	}
}

// The folder of a tracked file was replaced by a link to another folder, or by
// a file. No removal deletes the replacement or goes through the link.
func TestRemoveBehindReplacedFolder(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name            string
		operand         string
		outside, filled bool
		regular         bool
		force           bool
		status          int
		code            string
	}{
		{name: "empty folder", operand: "s*/b.txt"},
		{name: "empty folder, file named", operand: "sub/b.txt"},
		{name: "empty folder outside", operand: "s*/b.txt", outside: true, code: "SURVEY_PATH_ESCAPE"},
		{name: "empty folder outside, forced", operand: "s*/b.txt", outside: true, force: true, code: "SURVEY_PATH_ESCAPE"},
		{name: "same file", operand: "s*/b.txt", filled: true, status: 1},
		{name: "same file outside", operand: "s*/b.txt", outside: true, filled: true, status: 1},
		{name: "a file", operand: "s*/b.txt", regular: true},
		{name: "a file, forced", operand: "s*/b.txt", regular: true, force: true},
		{name: "same file, forced", operand: "s*/b.txt", filled: true, force: true, status: 128},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newApplyHarness(t)
			target := filepath.Join(h.root, "other")
			if test.outside {
				target = filepath.Join(t.TempDir(), "other")
			}
			testutil.FailErr(t, "make the other folder", os.Mkdir(target, 0o755))
			if test.filled {
				testutil.FailErr(t, "fill the other folder", os.WriteFile(filepath.Join(target, "b.txt"), []byte(h.read("sub/b.txt")), 0o644))
			}
			testutil.FailErr(t, "remove the folder", os.RemoveAll(filepath.Join(h.root, "sub")))
			kind := os.ModeSymlink
			if test.regular {
				kind = 0
				testutil.FailErr(t, "put a file in its place", os.WriteFile(filepath.Join(h.root, "sub"), []byte("file\n"), 0o644))
			} else {
				testutil.FailErr(t, "link the folder", os.Symlink(target, filepath.Join(h.root, "sub")))
			}
			args := []string{"git", "rm"}
			if test.force {
				args = append(args, "-f")
			}
			got := h.exec(append(args, "--", test.operand)...)
			if info, err := os.Lstat(filepath.Join(h.root, "sub")); err != nil || info.Mode().Type() != kind {
				t.Errorf("the replacement is gone: %v %v", info, err)
			}
			if test.code != "" {
				got.refused(t, "remove", test.code)
			} else {
				testutil.FailErr(t, "remove", got.err)
				if got.result.Status != test.status {
					t.Errorf("remove %+v %q", got.result, got.stderr)
				}
			}
			untracked := test.status == 0 && test.code == ""
			if tracked := h.git("ls-files", "--", "sub/b.txt") != ""; tracked == untracked {
				t.Errorf("tracked = %v", tracked)
			}
			if _, err := os.Lstat(filepath.Join(target, "b.txt")); (err == nil) != test.filled {
				t.Errorf("the other folder changed: %v", err)
			}
		})
	}
}

func TestRemoveMissingAndGroupedSafety(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	testutil.FailErr(t, "remove saved file", os.Remove(filepath.Join(h.root, "sub/b.txt")))
	got := h.exec("git", "rm", "--", "sub/b.txt")
	testutil.FailErr(t, "remove missing", got.err)
	if got.result.Status != 0 {
		t.Fatalf("missing file %+v %q", got.result, got.stderr)
	}
	h.write("sub/b.txt", "bee\n")
	h.git("add", "sub/b.txt")
	h.write("sub/b.txt", "index\n")
	h.git("add", "sub/b.txt")
	got = h.exec("git", "rm", "--", "a.txt", "sub/b.txt")
	testutil.FailErr(t, "grouped safety", got.err)
	want := "error: the following file has changes staged in the index:\n    sub/b.txt\n(use --cached to keep the file, or -f to force removal)\nerror: the following file has local modifications:\n    a.txt\n(use --cached to keep the file, or -f to force removal)\n"
	if got.result.Status != 1 || got.stderr != want {
		t.Fatalf("grouped safety %q", got.stderr)
	}
}

func TestSelectedMutationPreservesUnrelatedConflict(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"rm", "mv"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			h := newApplyHarness(t)
			oid := strings.TrimSpace(h.git("rev-parse", ":a.txt"))
			_, err := h.owners.Git.Operate(t.Context(), h.root, git.OperationRequest{
				Kind:            "stage",
				Entries:         []git.IndexEntry{{Path: "a.txt", Mode: "100644", Stages: &[3][]byte{[]byte("base\n"), []byte("ours\n"), []byte("theirs\n")}}},
				ExpectedEntries: []git.ExpectedIndexEntry{{Path: "a.txt", Stage: 0, Mode: "100644", ObjectID: oid}},
			})
			testutil.FailErr(t, "seed unrelated conflict", err)
			before := h.git("ls-files", "--unmerged", "--", "a.txt")
			args := []string{"git", command, "--", "sub/b.txt"}
			if command == "mv" {
				args = append(args, "moved.txt")
			}
			got := h.exec(args...)
			testutil.FailErr(t, "selected mutation", got.err)
			if got.result.Status != 0 || h.git("ls-files", "--unmerged", "--", "a.txt") != before {
				t.Fatalf("unrelated conflict changed %+v %q", got.result, got.stderr)
			}
		})
	}
}

func TestCachedRemovalRechecksSavedContentAtIndexReview(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	h.write("a.txt", "staged\n")
	h.git("add", "a.txt")
	before := h.git("ls-files", "--stage")
	h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		if len(changes) > 0 && changes[0].Preview.Target == "index" {
			h.write("a.txt", "edited during review\n")
		}
		return nil
	}
	got := h.exec("git", "rm", "--cached", "--", "a.txt")
	if got.err == nil || got.result.StopCode != policycode.GitOperationPrecondition || got.result.EffectCertainty != toolcontract.EffectNone || h.git("ls-files", "--stage") != before {
		t.Fatalf("cached stale safety %+v %v", got.result, got.err)
	}
}

func TestFileMutationDefaultCommitLeavesUnrelatedStaging(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"rm", "mv"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			h := newApplyHarness(t)
			args := []string{"git", command, "--", "sub/b.txt"}
			if command == "mv" {
				args = append(args, "moved.txt")
			}
			got := h.exec(args...)
			testutil.FailErr(t, "tracked mutation", got.err)
			if got.result.Status != 0 {
				t.Fatalf("tracked mutation %+v %q", got.result, got.stderr)
			}
			got = h.exec("git", "commit", "-m", "track file change")
			testutil.FailErr(t, "default commit", got.err)
			if got.result.Status != 0 {
				t.Fatalf("default commit %+v %q", got.result, got.stderr)
			}
			if staged := h.git("diff", "--cached", "--name-only"); staged != "staged.txt\n" {
				t.Fatalf("unrelated staging %q", staged)
			}
			if paths := h.git("show", "--format=", "--name-status", "HEAD"); strings.Contains(paths, "staged.txt") || !strings.Contains(paths, "sub/b.txt") {
				t.Fatalf("committed paths %q", paths)
			}
		})
	}
}

type metadataMoveBackend struct {
	Backend
	blobReads int
}

func (b *metadataMoveBackend) BlobContent(context.Context, string, string, int) ([]byte, bool, error) {
	b.blobReads++
	return nil, false, fmt.Errorf("index content read was not needed")
}

func TestMoveReusesIndexBlobBeyondStreamLimit(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	h.write("large", strings.Repeat("x", 4096))
	h.git("add", "large")
	original := h.git("rev-parse", ":large")
	backend := &metadataMoveBackend{Backend: h.owners.Git}
	h.owners.Git = backend
	h.owners.limitOverride = map[string]int64{"stream_bytes": 512}
	got := h.exec("git", "mv", "--", "large", "renamed-large")
	testutil.FailErr(t, "metadata move", got.err)
	if got.result.Status != 0 || backend.blobReads != 0 || h.git("rev-parse", ":renamed-large") != original {
		t.Fatalf("move %+v %q reads=%d", got.result, got.stderr, backend.blobReads)
	}
}

type stageResultBackend struct {
	Backend
	result  git.OperationResult
	failure error
}

func (b stageResultBackend) Operate(context.Context, string, git.OperationRequest) (git.OperationResult, error) {
	return b.result, b.failure
}

func TestIndexAttemptCertaintyUsesObservedState(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                         string
		attempted, observed, changed bool
		certainty                    toolcontract.EffectCertainty
	}{
		{"before-attempt", false, false, false, toolcontract.EffectNone},
		{"unobserved", true, false, false, toolcontract.EffectUnknown},
		{"observed-unchanged", true, true, false, toolcontract.EffectNone},
		{"observed-changed", true, true, true, toolcontract.EffectCompleted},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newApplyHarness(t)
			result := git.OperationResult{Attempted: test.attempted, AfterObserved: test.observed, Status: "failed", Before: git.RepositoryState{Index: "before"}, After: git.RepositoryState{Index: "before"}}
			if test.changed {
				result.After.Index = "after"
			}
			h.owners.Git = stageResultBackend{Backend: h.owners.Git, result: result, failure: fmt.Errorf("fixture index failure")}
			got := h.exec("git", "rm", "-f", "--cached", "--", "sub/b.txt")
			if got.result.EffectCertainty != test.certainty || h.absent("sub/b.txt") {
				t.Fatalf("certainty %+v", got.result)
			}
		})
	}
}

func TestMoveRefusesDestinationCreatedDuringReview(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	before := h.git("ls-files", "--stage")
	// Another program creates the named file while a move is under review.
	create := func(name string) {
		h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			if len(changes) > 0 && changes[0].Preview.Target != "index" && h.absent(name) {
				h.write(name, "created during review\n")
			}
			return nil
		}
	}
	create("destination")
	got := h.exec("git", "mv", "--", "sub/b.txt", "destination")
	if got.result.StopCode != policycode.GitOperationPrecondition || got.result.EffectCertainty != toolcontract.EffectNone || h.read("sub/b.txt") != "bee\n" || h.read("destination") != "created during review\n" || h.git("ls-files", "--stage") != before {
		t.Fatalf("concurrent destination %+v %v", got.result, got.err)
	}

	h.write("into/kept.txt", "kept\n")
	create("into/b.txt")
	got = h.exec("git", "mv", "--", "staged.txt", "sub/b.txt", "into")
	if got.result.StopCode != policycode.GitOperationPrecondition || h.read("into/b.txt") != "created during review\n" || h.read("sub/b.txt") != "bee\n" || !strings.Contains(h.git("ls-files"), "sub/b.txt\n") {
		t.Fatalf("concurrent destination of a later move %+v %v", got.result, got.err)
	}
	// The first move was complete before the refusal.
	if !h.absent("staged.txt") || h.read("into/staged.txt") != "s\n" {
		t.Fatalf("completed first move was lost: %+v", got.result)
	}
}

func TestMoveDirectoryVerboseAndDryRun(t *testing.T) {
	t.Parallel()
	for _, flag := range []string{"-v", "-n"} {
		t.Run(flag, func(t *testing.T) {
			t.Parallel()
			h := newApplyHarness(t)
			got := h.exec("git", "mv", flag, "--", "sub", "renamed")
			testutil.FailErr(t, "directory move", got.err)
			want := "Renaming sub to renamed\nRenaming sub/b.txt to renamed/b.txt\n"
			if flag == "-n" {
				want = "Checking rename of 'sub' to 'renamed'\nChecking rename of 'sub/b.txt' to 'renamed/b.txt'\n" + want
			}
			if got.result.Status != 0 || got.stdout != want {
				t.Fatalf("directory move %+v %q %q", got.result, got.stdout, got.stderr)
			}
		})
	}
}

func TestRemoveSelectedConflict(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	oid := strings.TrimSpace(h.git("rev-parse", ":a.txt"))
	_, err := h.owners.Git.Operate(t.Context(), h.root, git.OperationRequest{
		Kind:            "stage",
		Entries:         []git.IndexEntry{{Path: "a.txt", Mode: "100644", Stages: &[3][]byte{[]byte("base\n"), []byte("ours\n"), []byte("theirs\n")}}},
		ExpectedEntries: []git.ExpectedIndexEntry{{Path: "a.txt", Stage: 0, Mode: "100644", ObjectID: oid}},
	})
	testutil.FailErr(t, "seed conflict", err)
	got := h.exec("git", "rm", "--", "a.txt")
	testutil.FailErr(t, "remove selected conflict", got.err)
	if got.result.Status != 0 || !h.absent("a.txt") || h.git("ls-files", "--unmerged", "--", "a.txt") != "" || !strings.Contains(h.git("diff", "--cached", "--name-only"), "staged.txt") {
		t.Fatalf("conflict removal %+v %q", got.result, got.stderr)
	}
}

func TestRemovePrunesEmptiedDirectoriesUpToTheWorkingDirectory(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	for _, name := range []string{"deep/a/b/leaf", "deep/a/kept/other", "cwd/inner/leaf", "cwd/sibling"} {
		h.write(name, name+"\n")
	}
	h.git("add", ".")
	h.git("commit", "-q", "-m", "nested")
	got := h.exec("git", "rm", "-q", "--", "deep/a/b/leaf", "deep/a/kept/other")
	testutil.FailErr(t, "remove nested", got.err)
	if got.result.Status != 0 || !h.absent("deep") {
		t.Fatalf("remove %+v %q; deep retained=%v", got.result, got.stderr, !h.absent("deep"))
	}
	var err error
	h.paths, err = projectpaths.NewProgramPaths(t.Context(), h.owners.Boundary, h.tc, filepath.Join(h.root, "cwd", "inner"))
	testutil.FailErr(t, "working directory", err)
	got = h.exec("git", "rm", "-q", "--", "leaf")
	testutil.FailErr(t, "remove in working directory", got.err)
	if got.result.Status != 0 || h.absent("cwd/inner") || !h.absent("cwd/inner/leaf") {
		t.Fatalf("remove %+v %q; working directory removed=%v", got.result, got.stderr, h.absent("cwd/inner"))
	}
	if staged := h.git("diff", "--cached", "--name-status"); staged != "D\tcwd/inner/leaf\nD\tdeep/a/b/leaf\nD\tdeep/a/kept/other\n" {
		t.Fatalf("staged %q", staged)
	}
}

func TestCachedRemovalAndMoveKeepParentDirectories(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	got := h.exec("git", "rm", "-q", "--cached", "--", "sub/b.txt")
	testutil.FailErr(t, "cached removal", got.err)
	if got.result.Status != 0 || h.absent("sub/b.txt") {
		t.Fatalf("cached removal %+v %q", got.result, got.stderr)
	}
	h.git("add", "sub/b.txt")
	got = h.exec("git", "mv", "--", "sub/b.txt", "moved.txt")
	testutil.FailErr(t, "move", got.err)
	if got.result.Status != 0 || h.absent("sub") {
		t.Fatalf("move %+v %q; source directory removed=%v", got.result, got.stderr, h.absent("sub"))
	}
}

// A tracked file that changes while git rm waits on the file-change review is
// kept and the removal refuses: a restaged index record, or unstaged edits.
func TestRemoveRefusesAFileThatChangedDuringReview(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(h *harness){
		"restaged": func(h *harness) {
			testutil.FailErr(h.t, "edit", os.WriteFile(filepath.Join(h.root, "sub", "b.txt"), []byte("restaged\n"), 0o644))
			h.git("add", "--", "sub/b.txt")
		},
		"edited": func(h *harness) {
			testutil.FailErr(h.t, "edit", os.WriteFile(filepath.Join(h.root, "sub", "b.txt"), []byte("edited\n"), 0o644))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newApplyHarness(t)
			h.tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error {
				change(h)
				return nil
			}
			got := h.exec("git", "rm", "--", "sub/b.txt")
			if reject := toolrejection.AsToolReject(got.err); reject == nil || reject.Code != policycode.GitOperationPrecondition || got.result.StopCode != policycode.GitOperationPrecondition {
				t.Fatalf("result %+v err %v", got.result, got.err)
			}
			if h.absent("sub/b.txt") {
				t.Fatal("changed file removed")
			}
		})
	}
}

func TestMoveOntoTrackedFolderShowsVanishedIndexEntriesForApproval(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	h.write("src.txt", "moved-body\n")
	h.write("t/x", "vanishing-body\n")
	h.git("add", "--", "src.txt", "t/x")
	// Remove t/ from the working tree while t/x remains tracked in the index.
	testutil.FailErr(t, "remove worktree t", os.RemoveAll(filepath.Join(h.root, "t")))

	var indexChanges []tools.FileChange
	h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		for _, ch := range changes {
			if ch.Preview.Target == tools.FileChangeTargetIndex {
				indexChanges = append(indexChanges, ch)
			}
		}
		return nil
	}

	got := h.exec("git", "mv", "--", "src.txt", "t")
	testutil.FailErr(t, "git mv onto tracked folder", got.err)
	if got.result.Status != 0 {
		t.Fatalf("git mv status=%d stderr=%q", got.result.Status, got.stderr)
	}
	if h.read("t") != "moved-body\n" {
		t.Fatalf("worktree t = %q, want moved-body\\n", h.read("t"))
	}
	if gotIdx := h.git("show", ":t"); gotIdx != "moved-body\n" {
		t.Fatalf("index :t = %q, want moved-body\\n", gotIdx)
	}
	if rem := h.git("ls-files", "--", "t/x"); rem != "" {
		t.Fatalf("t/x still in index: %q", rem)
	}
	sawVanished := false
	for _, ch := range indexChanges {
		if filepath.ToSlash(ch.Preview.Path) == "t/x" || strings.HasSuffix(filepath.ToSlash(ch.Path), "/t/x") {
			if ch.Preview.Operation == "delete" {
				sawVanished = true
			}
		}
	}
	if !sawVanished {
		t.Fatalf("vanished index entry t/x was not shown as delete in FileChangeReview: %+v", indexChanges)
	}
}

func TestMoveAndRemoveRefuseForeignIndexChangeBetweenReadAndStage(t *testing.T) {
	t.Parallel()
	t.Run("mv", func(t *testing.T) {
		t.Parallel()
		h := newApplyHarness(t)
		h.write("mvsrc/kept.txt", "original\n")
		h.write("mvsrc/gone.txt", "gone\n")
		h.git("add", "--", "mvsrc")
		h.git("commit", "-q", "-m", "add mvsrc")
		testutil.FailErr(t, "remove a tracked file", os.Remove(filepath.Join(h.root, "mvsrc", "gone.txt")))

		// Let the worktree move review (call 1) succeed; stage a foreign change
		// during the index review of the missing file (call 2), after the
		// worktree move landed.
		reviews := 0
		h.tc.Files.FileChangeReview = func(ctx context.Context, _ []tools.FileChange) error {
			reviews++
			if reviews == 2 {
				stageIndexBlob(t, ctx, h.root, "mvsrc/kept.txt", "foreign-staged-mv\n")
			}
			return nil
		}
		got := h.exec("git", "mv", "--", "mvsrc", "mvdst")
		if got.err == nil && got.result.Status == 0 {
			t.Fatalf("git mv succeeded over foreign staged change: stdout=%q stderr=%q", got.stdout, got.stderr)
		}
		if gotIdx := h.git("show", ":mvsrc/kept.txt"); gotIdx != "foreign-staged-mv\n" {
			t.Fatalf("foreign staged mvsrc/kept.txt lost: got %q", gotIdx)
		}
		if !strings.Contains(got.stderr, "working tree files were written, but the index was not updated") {
			t.Fatalf("stderr = %q, want working-tree-written warning", got.stderr)
		}
		if !strings.Contains(got.stderr, "git add -A --") || strings.Contains(got.stderr, "git restore") {
			t.Fatalf("stderr = %q, want git add -A -- without git restore", got.stderr)
		}
	})

	t.Run("rm", func(t *testing.T) {
		t.Parallel()
		h := newApplyHarness(t)
		h.write("rmsrc/kept.txt", "original\n")
		h.write("rmsrc/gone.txt", "gone\n")
		h.git("add", "--", "rmsrc")
		h.git("commit", "-q", "-m", "add rmsrc")
		testutil.FailErr(t, "remove a tracked file", os.Remove(filepath.Join(h.root, "rmsrc", "gone.txt")))

		// Let the worktree delete review (call 1) succeed; stage a foreign change
		// during the index review of the missing file (call 2), after the worktree
		// delete landed.
		reviews := 0
		h.tc.Files.FileChangeReview = func(ctx context.Context, _ []tools.FileChange) error {
			reviews++
			if reviews == 2 {
				stageIndexBlob(t, ctx, h.root, "rmsrc/kept.txt", "foreign-staged-rm\n")
			}
			return nil
		}
		got := h.exec("git", "rm", "-r", "--", "rmsrc")
		if got.err == nil && got.result.Status == 0 {
			t.Fatalf("git rm succeeded over foreign staged change: stdout=%q stderr=%q", got.stdout, got.stderr)
		}
		if gotIdx := h.git("show", ":rmsrc/kept.txt"); gotIdx != "foreign-staged-rm\n" {
			t.Fatalf("foreign staged rmsrc/kept.txt lost: got %q", gotIdx)
		}
		if !strings.Contains(got.stderr, "working tree files were written, but the index was not updated") {
			t.Fatalf("stderr = %q, want working-tree-written warning", got.stderr)
		}
		if !strings.Contains(got.stderr, "git add -A --") || strings.Contains(got.stderr, "git restore") {
			t.Fatalf("stderr = %q, want git add -A -- without git restore", got.stderr)
		}
	})
}

func TestWorktreeWrittenIndexRefusedMessageQuotesAndCapsPaths(t *testing.T) {
	t.Parallel()

	special := worktreeWrittenIndexRefusedMessage([]string{"a b.txt", "it's;echo pwn", "$(id)"})
	if !strings.Contains(special, "git add -A -- 'a b.txt' 'it'\"'\"'s;echo pwn' '$(id)'") {
		t.Fatalf("special paths not shell-quoted: %q", special)
	}
	if strings.Contains(special, "git restore") {
		t.Fatalf("message must not mention git restore: %q", special)
	}

	twelve := []string{"p01", "p02", "p03", "p04", "p05", "p06", "p07", "p08", "p09", "p10", "p11", "p12"}
	capped := worktreeWrittenIndexRefusedMessage(twelve)
	if !strings.Contains(capped, "git add -A -- 'p01' 'p02' 'p03' 'p04' 'p05' 'p06' 'p07' 'p08' 'p09' 'p10'") {
		t.Fatalf("first 10 paths missing or unquoted: %q", capped)
	}
	if !strings.Contains(capped, "and 2 more") || strings.Contains(capped, "p11") || strings.Contains(capped, "p12") {
		t.Fatalf("expected cap at 10 with 'and 2 more': %q", capped)
	}
	if strings.Contains(capped, "git restore") {
		t.Fatalf("capped message must not mention git restore: %q", capped)
	}

	empty := worktreeWrittenIndexRefusedMessage(nil)
	if !strings.Contains(empty, "git add -A") || strings.Contains(empty, "git restore") {
		t.Fatalf("empty message = %q, want git add -A without git restore", empty)
	}
}
