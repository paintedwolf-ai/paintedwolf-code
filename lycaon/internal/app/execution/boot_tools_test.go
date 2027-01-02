package execution

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestValidateBootToolClaimsHonest(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	for _, name := range bootToolClaimNames {
		if err := reg.Register(name, func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
			return "ok", nil
		}); err != nil {
			testutil.FailErr(t, "reg.Register failed", err)
		}
	}
	if err := ValidateBootToolClaimsHonest(reg); err != nil {
		testutil.FailErr(t, "ValidateBootToolClaimsHonest failed", err)
	}
	reg2 := tools.NewDefaultRegistry()
	if err := ValidateBootToolClaimsHonest(reg2); err == nil {
		t.Fatal("expected missing claims error")
	}
}
