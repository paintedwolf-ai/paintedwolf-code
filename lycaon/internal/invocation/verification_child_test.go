package invocation_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestVerificationChildSelectsOnlyScopedTerminalChild(t *testing.T) {
	f := newProgramReceiptFixture(t)
	ctx := t.Context()
	receipts := f.recorder.VerificationReceipts()
	tx := store.NewSQL(f.database.(db.ReadHandle)).Transcript
	testutil.FailErr(t, "store originating intent", tx.AppendMessages(ctx, f.session, api.Message{ID: "intent", Role: api.MessageRoleUser, Content: "Check result"}, api.Message{ID: "assistant", Role: api.MessageRoleAssistant, Content: "Run checker"}, api.Message{ID: "new-intent", Role: api.MessageRoleUser, Content: "Next"}))
	_, err := f.database.ExecContext(ctx, "UPDATE invocation_receipts SET assistant_message_id=? WHERE id=?", "assistant", f.parent)
	testutil.FailErr(t, "attach original invocation", err)
	child := f.child(t)
	id := child.Invocation().Identity.ExecutionID
	pins := revisionPinsFixture()
	testutil.FailErr(t, "freeze checked input", f.recorder.RecordRevisionPins(ctx, id, 0, pins))
	f.start(t, child)
	if _, err := receipts.ReadChild(ctx, f.session, "intent", id); err == nil {
		t.Fatal("accepted a running child")
	}
	result := toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, PublicationBasis: toolcontract.NativeComparisonPublication, EffectCertainty: toolcontract.EffectNone, Evidence: toolcontract.OperationEvidence{Owner: "filesystem", Kind: "result"}}
	testutil.FailErr(t, "settle failed checker", f.recorder.SettleChild(ctx, id, toolcontract.ProgramChildSettlement{Result: result, OwnerInvoked: true, OutputPublishable: true, DetailReference: "output:complete"}))
	observed, err := receipts.ReadChild(ctx, f.session, "intent", id)
	testutil.FailErr(t, "resolve child", err)
	if observed.Status != 1 || observed.Selector == "" || len(observed.Inputs) != len(pins) {
		t.Fatalf("wrong observation %+v", observed)
	}
	for _, scope := range [][3]string{{"sibling", "intent", id}, {f.session, "new-intent", id}, {f.session, "intent", f.root}} {
		if _, err := receipts.ReadChild(ctx, scope[0], scope[1], scope[2]); err == nil {
			t.Fatalf("accepted out-of-scope receipt %v", scope)
		}
	}
}
