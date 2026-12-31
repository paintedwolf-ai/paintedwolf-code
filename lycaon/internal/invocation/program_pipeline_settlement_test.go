package invocation_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestPipelineClosureSettlementRequiresItsOwnSettledChild(t *testing.T) {
	f := newProgramReceiptFixture(t)
	aggregate := f.child(t).Invocation().Identity.ExecutionID
	stage := f.child(t).Invocation().Identity.ExecutionID
	completed := toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}
	submission := toolcontract.ProgramChildSettlement{Result: completed, DetailReference: "output:pipeline", ConsumerClosedExecutions: []string{stage}}
	ctx := t.Context()
	rawStage := toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}
	testutil.FailErr(t, "settle closure candidate", f.recorder.SettleChild(ctx, stage, toolcontract.ProgramChildSettlement{Result: rawStage, DetailReference: "output:stage"}))
	unsettled := f.child(t).Invocation().Identity.ExecutionID
	sibling := f.child(t).Invocation().Identity.ExecutionID
	testutil.FailErr(t, "settle sibling", f.recorder.SettleChild(ctx, sibling, toolcontract.ProgramChildSettlement{Result: rawStage, DetailReference: "output:sibling"}))
	_, err := f.database.ExecContext(ctx, `UPDATE invocation_program_executions SET parent_execution_id=? WHERE id IN (?, ?)`, aggregate, stage, unsettled)
	testutil.FailErr(t, "place fixture stages inside the aggregate", err)
	refuse := func(name, reason string, closed ...string) {
		t.Helper()
		in := submission
		in.ConsumerClosedExecutions = closed
		if err := f.recorder.SettleChild(ctx, aggregate, in); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("%s: settlement = %v, want %q", name, err, reason)
		}
		var state string
		testutil.FailErr(t, "read aggregate after refusal", f.database.QueryRowContext(ctx, `SELECT state FROM invocation_program_executions WHERE id=?`, aggregate).Scan(&state))
		var marked int
		testutil.FailErr(t, "count closure facts after refusal", f.database.QueryRowContext(ctx, `SELECT COUNT(*) FROM invocation_program_executions WHERE consumer_closed`).Scan(&marked))
		if state != "prepared" || marked != 0 {
			t.Fatalf("%s left aggregate state %q and %d closure facts", name, state, marked)
		}
	}
	refuse("ordinary invocation", "requires a complete pipeline settlement", stage)
	_, err = f.database.ExecContext(ctx, `UPDATE invocation_program_executions SET operation_id='program |' WHERE id=?`, aggregate)
	testutil.FailErr(t, "mark fixture aggregate as a pipeline", err)
	const uniqueChildren = "requires unique settled pipeline children"
	refuse("unsettled stage", uniqueChildren, unsettled)
	refuse("settled sibling", uniqueChildren, sibling)
	refuse("settled stage with a sibling", uniqueChildren, stage, sibling)
	refuse("settled stage twice", uniqueChildren, stage, stage)
	testutil.FailErr(t, "settle pipeline with verified closure", f.recorder.SettleChild(ctx, aggregate, submission))
	var rawStatus int
	var closed bool
	row := f.database.QueryRowContext(ctx, `SELECT status_code,consumer_closed FROM invocation_program_executions WHERE id=?`, stage)
	testutil.FailErr(t, "read stage closure facts", row.Scan(&rawStatus, &closed))
	if rawStatus != 2 || !closed {
		t.Fatalf("stage facts changed: status=%d closed=%t", rawStatus, closed)
	}
}
