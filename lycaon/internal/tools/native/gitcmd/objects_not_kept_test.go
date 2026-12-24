package gitcmd

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// A command's own error and the host's failure to keep its objects are both reported.
func TestObjectsNotKeptStandBesideTheCommandsOwnResult(t *testing.T) {
	t.Parallel()
	own := errors.New("merge conflict")
	lost := &privategit.KeepError{Head: "abc", Err: errors.New("damaged object")}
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
			result, err := p.settleNotKept(toolcontract.ProducerResult{Status: tc.status, PublicationEligible: tc.status == 0}, tc.err, lost)
			if !errors.Is(err, lost) || (tc.err != nil && !errors.Is(err, own)) {
				t.Fatalf("an error was dropped: %v", err)
			}
			if result.Status == 0 || result.PublicationEligible {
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
