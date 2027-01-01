package inputs

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
)

// The turn that repairs citations has no person waiting for it.
func TestTheCitationRepairTurnAsksNobody(t *testing.T) {
	p := QuestionPreparer{Tool: tools.ToolContext{Turn: tools.InvocationTurn{CitationRepair: true}}}
	_, err := p.Prepare(t.Context(), recordcommits.Commit{}, []recordrelations.WriteRequest{{
		Relation: recordrelations.UserQuestions, Op: recordrelations.RequestInsert, Values: map[string]any{"question": "Which port?"},
	}})
	refused, ok := errors.AsType[*recordrelations.RequestRefusedError](err)
	if !ok || refused.Code != policycode.AskUserDuringCitationRepair {
		t.Fatalf("the question got %v", err)
	}
}
