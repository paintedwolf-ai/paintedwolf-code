package gitcmd

import (
	"errors"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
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

func TestTheFactsNameWhatWasNotKeptAndWhy(t *testing.T) {
	t.Parallel()
	own, other := t.TempDir(), t.TempDir()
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
