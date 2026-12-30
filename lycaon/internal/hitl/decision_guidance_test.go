package hitl

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// Guidance is direction attached to a No. Stamping an approval's comments would
// project them as instruction nobody attached to a denial.
func TestDecisionMetaCarriesGuidanceOnlyOnRejection(t *testing.T) {
	row := StoredCheckpoint{
		ID: "cp-1", Kind: api.CheckpointKindToolApproval,
		Result: &DecisionResult{Comments: "looks fine"},
	}
	if got := checkpointDecisionMeta(row, api.CheckpointStatusApproved).Guidance; got != "" {
		t.Fatalf("approved decision carried guidance: %q", got)
	}
	if got := checkpointDecisionMeta(row, api.CheckpointStatusRejected).Guidance; got != "looks fine" {
		t.Fatalf("rejected decision guidance = %q", got)
	}
}
