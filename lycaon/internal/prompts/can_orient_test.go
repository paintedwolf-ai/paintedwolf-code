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

	// Under a rule the prompt answers as a call of the same turn does, whether
	// or not the coordinator has workers.
	rule := map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}
	for _, topology := range []recordrelations.Topology{
		{SessionID: "chat"},
		{SessionID: "chat", ChildWorkerSessions: map[string]string{"worker": "worker-chat"}},
	} {
		reader, err := NewReader(
			HostFacts{Profiles: []sandbox.ToolProfile{coordProfile}, RootCount: 1, DeniedRecordKinds: rule, RecordTopology: topology},
			TurnProjection{ProfileID: "coordinator", Offered: []string{"command"}, Declared: true},
		)
		if err != nil {
			t.Fatalf("NewReader under a rule: %v", err)
		}
		call := sandbox.ProfileReach(coordProfile, nil, recordrelations.CommandScopeUnscoped, rule, nil, topology)
		if got, _ := reader.Facts()["can_orient"].(bool); got != call.CanRead(recordrelations.Workers) {
			t.Errorf("with %d workers: can_orient = %v, a call reads workers = %v", len(topology.ChildWorkerSessions), got, !got)
		}
	}

	denied, err := NewReader(
		HostFacts{
			Profiles:          []sandbox.ToolProfile{coordProfile},
			RootCount:         1,
			DeniedRecordKinds: rule,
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
