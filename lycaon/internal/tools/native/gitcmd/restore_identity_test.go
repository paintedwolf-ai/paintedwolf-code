package gitcmd

import (
	"errors"
	"io"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestRestorePreconditionUsesTypedIdentity(t *testing.T) {
	t.Parallel()
	result, err := settleRestoreError(&git.OperationError{Reason: "repository_changed_during_review", Paths: []string{"file.txt"}}, io.Discard, "git_restore", toolcontract.EffectNone)
	reject := toolrejection.AsToolReject(err)
	if result.Terminal != toolcontract.ProducerRefused || reject == nil || reject.Code != policycode.GitOperationPrecondition || reject.Data["reason"] != "repository_changed_during_review" {
		t.Fatalf("typed restore refusal=%+v err=%v", result, err)
	}
	result, err = settleRestoreError(errors.New("file changed during restore review"), io.Discard, "git_restore", toolcontract.EffectNone)
	if err != nil || result.Terminal == toolcontract.ProducerRefused || result.Status != 128 {
		t.Fatalf("diagnostic prose acquired precondition authority: %+v err=%v", result, err)
	}
}
