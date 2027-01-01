package guidancedelivery

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
)

type verdictReading struct {
	WorkflowPolicy
	pending bool
	err     error
}

func (v verdictReading) ActiveReviewVerdictPending(context.Context, string) (bool, error) {
	return v.pending, v.err
}

// Queued review guidance is dropped only once the verdict is known to be in.
func TestReviewGuidanceIsClearedOnlyByAKnownVerdict(t *testing.T) {
	testutil.FailErr(t, "install anchors", anchorcatalog.InstallFile(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml")))
	for name, tc := range map[string]struct {
		reading verdictReading
		cleared bool
	}{
		"pending": {verdictReading{pending: true}, false},
		"unread":  {verdictReading{err: errors.New("run cannot be read")}, false},
		"in":      {verdictReading{}, true},
	} {
		svc := &Service{workflows: &WorkflowDomains{Policy: tc.reading}}
		got, _ := svc.cleared(t.Context(), "session", string(anchor.ReviewLoopContinue), "")
		if got != tc.cleared {
			t.Errorf("guidance cleared = %v with a verdict that is %s", got, name)
		}
	}
}
