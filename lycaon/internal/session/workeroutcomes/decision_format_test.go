package workeroutcomes

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The coordinator gets the whole question, its options and the ID to answer it
// under.
func TestAWorkersQuestionIsWhole(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	question := strings.Repeat("Refactor the shared type or work around it? ", 8) + "End."
	summary, body, err := FormatWorkerDecision(t.Context(), "implementer", api.WorkerDecisionRequest{
		DecisionID: "request-9", WorkerID: "job-9", Question: question, Options: []string{"refactor", "work around"},
	})
	testutil.FailErr(t, "format", err)
	for _, part := range []string{question, "refactor", "work around", "request-9"} {
		if !strings.Contains(body, part) {
			t.Errorf("the message lacks %q: %s", part, body)
		}
	}
	if strings.Contains(summary, "End.") {
		t.Errorf("the summary line is not cut: %q", summary)
	}
}
