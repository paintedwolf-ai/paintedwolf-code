package sandbox

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// A profile deny on any retired command operation denies every successor
// command form in the catalog and leaves neighbouring commands allowed.
// Putting a retired name in Tools (allowlist) grants nothing.
func TestProfileDenyForEveryRetiredCommandHoldsSuccessor(t *testing.T) {
	t.Parallel()
	ops, err := toolcontract.CommandOperations()
	if err != nil {
		t.Fatalf("CommandOperations: %v", err)
	}
	for _, name := range ops {
		if _, retired := toolcontract.Retired(name); !retired {
			continue
		}
		forms, ok := toolcontract.RetiredCommandForms(name)
		if !ok || len(forms) == 0 {
			continue
		}
		neighbour := "cp"
		if name == "copy" {
			neighbour = "rm"
		}
		b := NewBoundary(BoundaryConfig{
			Profiles: []ToolProfile{{
				ID:        "deny-" + name,
				DenyTools: []string{name},
			}},
		})
		for _, form := range forms {
			allowed, err := b.CommandOperationAllowed(context.Background(), "deny-"+name, form, form)
			if err != nil {
				t.Fatalf("CommandOperationAllowed(%s, %s): %v", name, form, err)
			}
			if allowed {
				t.Errorf("deny %s allowed successor command %q", name, form)
			}
		}
		allowed, err := b.CommandOperationAllowed(context.Background(), "deny-"+name, neighbour, neighbour)
		if err != nil {
			t.Fatalf("CommandOperationAllowed(%s, neighbour %s): %v", name, neighbour, err)
		}
		if !allowed {
			t.Errorf("deny %s unexpectedly denied neighbouring command %q", name, neighbour)
		}
	}
}
