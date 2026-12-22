package prompts

import (
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
)

func TestCanOrientFollowsWorkersReachNotPackBoardTool(t *testing.T) {
	coordProfile := sandbox.ToolProfile{
		ID:      "coordinator",
		Tools:   map[string]bool{"command": true},
		Records: []recordrelations.Kind{recordrelations.SessionKind, recordrelations.CoordinationKind},
	}
	reader, err := NewReader(
		HostFacts{Profiles: []sandbox.ToolProfile{coordProfile}, RootCount: 1},
		TurnProjection{ProfileID: "coordinator", Offered: []string{"command"}, Declared: true},
	)
	if err != nil {
		t.Fatalf("NewReader coordinator: %v", err)
	}
	if got, _ := reader.Facts()["can_orient"].(bool); !got {
		t.Fatalf("expected can_orient=true when workers relation is reachable without pack_board tool")
	}

	noCoordProfile := sandbox.ToolProfile{
		ID:      "limited",
		Tools:   map[string]bool{"command": true},
		Records: []recordrelations.Kind{recordrelations.SessionKind},
	}
	limited, err := NewReader(
		HostFacts{Profiles: []sandbox.ToolProfile{noCoordProfile}, RootCount: 1},
		TurnProjection{ProfileID: "limited", Offered: []string{"command"}, Declared: true},
	)
	if err != nil {
		t.Fatalf("NewReader limited: %v", err)
	}
	if got, _ := limited.Facts()["can_orient"].(bool); got {
		t.Fatalf("expected can_orient=false when neither workers relation nor list_dir is reachable")
	}

	denied, err := NewReader(
		HostFacts{
			Profiles:          []sandbox.ToolProfile{coordProfile},
			RootCount:         1,
			DeniedRecordKinds: map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true},
		},
		TurnProjection{ProfileID: "coordinator", Offered: []string{"command"}, Declared: true},
	)
	if err != nil {
		t.Fatalf("NewReader denied: %v", err)
	}
	if got, _ := denied.Facts()["can_orient"].(bool); got {
		t.Fatalf("expected can_orient=false when coordination record kind is denied in effective reach")
	}
}
