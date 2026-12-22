package contract

import (
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/contract/internal/profilematrix"
)

func TestToolProfilePermissions(t *testing.T) {
	loaded, err := sandbox.LoadToolProfiles()
	if err != nil {
		t.Fatalf("load tool profiles: %v", err)
	}
	byID := map[string]sandbox.ToolProfile{}
	for _, p := range loaded {
		byID[p.ID] = p
	}
	for _, row := range profilematrix.Rows {
		t.Run(row.ID, func(t *testing.T) {
			p, ok := byID[row.ID]
			if !ok {
				t.Fatal("tool profile is not declared")
			}
			for _, tool := range row.Grants {
				if !p.Tools[tool] {
					t.Errorf("missing grant for %s", tool)
				}
			}
			for _, tool := range row.Eager {
				if !p.ToolAllowed(tool) || !p.ToolSticky(tool) {
					t.Errorf("%s must be allowed and eager", tool)
				}
			}
			for _, tool := range row.Deferred {
				if !p.ToolAllowed(tool) || !p.ToolDeferred(tool) {
					t.Errorf("%s must be allowed and requestable", tool)
				}
			}
			for _, tool := range row.Denied {
				if p.ToolAllowed(tool) {
					t.Errorf("%s must be denied", tool)
				}
			}
			if row.Effects != nil {
				want, err := toolcontract.NewCommandEffects(row.Effects...)
				if err != nil {
					t.Fatalf("build expected command effects: %v", err)
				}
				if p.CommandEffects != want {
					t.Errorf("command effects %v, want %v", p.CommandEffects.Classes(), want.Classes())
				}
			}
		})
	}
}
