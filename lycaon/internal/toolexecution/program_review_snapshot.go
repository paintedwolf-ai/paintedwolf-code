package toolexecution

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// ProgramOutcomeLedger retains the aggregate snapshot through feedback delivery.
type ProgramOutcomeLedger interface {
	ReadProgramOutcomeFeedback(context.Context, string, string, int, invocation.ProgramFeedbackAdmission) (*invocation.ProgramFeedbackLease, error)
}

func evaluatorOutcomeFacts(parent toolcontract.OperationInvocation, tc tools.ToolContext, projection invocation.ProgramProjection) (map[string]any, error) {
	if projection.ParentTool != "command" || projection.ParentToolCallID != tc.Identity.ToolCallID || projection.ParentSessionID != parent.SessionID || projection.Program.ID != parent.Identity.ProgramID || projection.Program.CatalogDigest != parent.CatalogDigest {
		return nil, fmt.Errorf("evaluator feedback does not match its invocation")
	}
	return programOutcomeFacts(projection)
}

// Boundary normalization may grow the original expanded object. Admit its
// actual final shape before review serialization, retaining that immutable
// object and its canonical encodings through the complete owner invocation.
// The resolved-secret copy stays with its existing ephemeral owner.
func admitReviewedOperationInputs(ctx context.Context, admission *toolcontract.ProgramMemory, canonical map[string]any) (*nativeArguments, toolcontract.ReviewedOperationInputs, error) {
	snapshot, err := prepareNativeArguments(ctx, admission, canonical)
	if err != nil {
		return nil, toolcontract.ReviewedOperationInputs{}, err
	}
	reviewed, release, err := toolcontract.NewReviewedOperationInputs(ctx, admission, snapshot.values)
	if err != nil {
		snapshot.close()
		return nil, toolcontract.ReviewedOperationInputs{}, err
	}
	snapshot.leases = append(snapshot.leases, release)
	return snapshot, reviewed, nil
}
