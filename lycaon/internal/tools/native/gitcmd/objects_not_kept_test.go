package gitcmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// A command's own error and the host's failure to keep its objects are both reported.
func TestObjectsNotKeptStandBesideTheCommandsOwnResult(t *testing.T) {
	t.Parallel()
	own := errors.New("merge conflict")
	lost := &privategit.KeepError{Head: "abc", Objects: errors.New("damaged object")}
	for name, tc := range map[string]struct {
		status    int
		err       error
		succeeded bool
	}{
		"succeeded":           {0, nil, true},
		"ended with a status": {1, nil, false},
		"failed":              {2, own, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := Prepared{command: &command{spec: toolcontract.CommandSpecification{Name: "git merge"}}}
			result, err := p.settleNotKept(toolcontract.ProducerResult{Status: tc.status, Terminal: toolcontract.ProducerFailed, PublicationEligible: tc.status == 0}, tc.err, lost)
			if !errors.Is(err, lost) || (tc.err != nil && !errors.Is(err, own)) {
				t.Fatalf("an error was dropped: %v", err)
			}
			if result.Status == 0 || result.PublicationEligible || result.Terminal != toolcontract.ProducerRefused || result.StopCode != policycode.GitObjectsNotKept {
				t.Fatalf("reported as done: %+v", result)
			}
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != policycode.GitObjectsNotKept {
				t.Fatalf("rejection: %+v", reject)
			}
			if reject.Data["git_command_succeeded"] != tc.succeeded || reject.Data["git_head"] != "abc" {
				t.Fatalf("facts: %+v", reject.Data)
			}
		})
	}
}

func TestTheCommandsOwnEndStandsBeforeObjectsNotKept(t *testing.T) {
	t.Parallel()
	lost := &privategit.KeepError{Head: "abc", Objects: errors.New("damaged object")}
	p := Prepared{command: &command{spec: toolcontract.CommandSpecification{Name: "git merge"}}}
	for name, own := range map[string]error{
		"a refused path": &projectpaths.PathError{Code: policycode.GitPathDenied},
		"a refusal":      &toolrejection.ToolReject{Code: policycode.GitMergeConflict},
		"a stop":         context.Canceled,
	} {
		before, _ := settleMutationError(own, toolcontract.EffectUnknown)
		result, err := p.settleNotKept(before, own, lost)
		if result.Terminal != before.Terminal || result.StopCode != before.StopCode || result.Status != before.Status || !errors.Is(err, lost) || !errors.Is(err, own) {
			t.Errorf("%s became %+v: %v", name, result, err)
		}
		if reject := toolrejection.AsToolReject(err); reject != nil && reject.Code != before.StopCode {
			t.Errorf("%s: code %v beside %v", name, reject.Code, before.StopCode)
		}
	}
}

func TestABorrowingRepositoryNamesTheFolderToAttach(t *testing.T) {
	t.Parallel()
	borrowed := fmt.Errorf("prepare: %w", &privategit.BorrowedObjectsError{Folder: "/work/library/.git/objects"})
	result, err := settle(0, refuseBorrowed("git status", borrowed), "git status")
	reject := toolrejection.AsToolReject(err)
	if result.Terminal != toolcontract.ProducerRefused || result.StopCode != policycode.GitObjectsBorrowed || reject.Data["path"] != "/work/library/.git/objects" || !errors.Is(err, borrowed) {
		t.Fatalf("result %+v, error %v", result, err)
	}
	if other := errors.New("other"); refuseBorrowed("git status", other) != other { //nolint:errorlint // The same error comes back.
		t.Fatal("another error was changed")
	}
}

func TestTheFactsNameWhatWasNotKeptAndWhy(t *testing.T) {
	t.Parallel()
	own, other := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(own, "file"), []byte("x\n"), 0o644))
	gittest.InitCommit(t, own, "initial")
	failed := errors.New("failed")
	p := Prepared{command: &command{dirs: []string{own}}}
	for name, tc := range map[string]struct {
		kept privategit.KeepError
		want map[string]any
	}{
		"files only": {privategit.KeepError{Worktree: own, Head: "abc", Files: failed},
			map[string]any{"git_files_not_taken_over": true, "git_objects_not_copied": false, "git_head": "abc"}},
		"no time left": {privategit.KeepError{Worktree: own, Head: "abc", Objects: failed, Cause: privategit.CauseCheckTimedOut},
			map[string]any{"git_files_not_taken_over": false, "git_objects_not_copied": true, "git_head": "abc", "git_check_timed_out": true}},
		"a limit": {privategit.KeepError{Worktree: own, Objects: &privategit.TooManyEntriesError{Kind: privategit.EntriesRefs, Limit: 7}},
			map[string]any{"git_files_not_taken_over": false, "git_objects_not_copied": true, "git_head": "", "git_too_many_refs": true, "limit": 7}},
		"not known, in another repository": {privategit.KeepError{Worktree: other, Head: "abc", Objects: failed},
			map[string]any{"git_files_not_taken_over": false, "git_objects_not_copied": true, "git_repository": other}},
	} {
		if got := p.keepFacts(&tc.kept); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}
