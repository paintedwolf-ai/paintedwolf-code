package workeroutcomes

import (
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A report that fails a host check keeps the worker's words and the references
// it cited in the worker's part, and the check in the host's.
func TestAFailedReportCheckLeavesTheWorkersWordsItsOwn(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	for _, brief := range []string{"brief-by-worker", ""} {
		cards := &capturedCards{}
		m := NewCancellations(CancellationPorts{Cards: cards})
		testutil.FailErr(t, "append", m.Append(t.Context(), "coord", CancellationInput{
			JobID: "job-1", AgentType: "implementer",
			CompletionReport: workercompletion.WorkerCompletionReport{LegStatus: "complete", Brief: brief, ObjectivesMet: []string{"done"}},
			Result: api.WorkerResult{Status: "canceled", Summary: brief, HintCode: "FIXTURE_CHECK", PolicyFeedback: &api.WorkerPolicyFeedback{
				Code: "FIXTURE_CHECK", Effect: "block",
				Copy:    map[string]string{"message": "message-by-host", "why": "reference-by-worker", "fix": "advice-to-worker"},
				Details: map[string]any{"offenders_sample": "reference-by-worker", "offender_count": float64(3), "offenders_omitted": float64(2)},
			}},
		}))
		env, ok := workercompletion.ParseWorkerCompletionEnvelope(cards.envelope)
		if !ok {
			t.Fatalf("unreadable card: %s", cards.envelope)
		}
		said := map[bool]string{}
		for _, part := range workercompletion.FormatWorkerModelParts(env, workercompletion.ReportSpill{}, time.Now()) {
			said[part.Origin == api.MessageOriginHost] += part.Content
		}
		for text, byHost := range map[string]bool{"FIXTURE_CHECK": true, "message-by-host": true, "reference-by-worker": false, "brief-by-worker": false} {
			if want := text != "brief-by-worker" || brief != ""; strings.Contains(said[byHost], text) != want || strings.Contains(said[!byHost], text) {
				t.Errorf("brief %q: %q is not said by its author alone:\nhost: %s\nworker: %s", brief, text, said[true], said[false])
			}
		}
		if strings.Contains(cards.envelope, "advice-to-worker") {
			t.Errorf("the coordinator is given advice written for the worker: %s", cards.envelope)
		}
	}
}
