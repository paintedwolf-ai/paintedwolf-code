package api_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestActivityEventCI05RoundTripAndLegacyDecode(t *testing.T) {
	started := time.Date(2026, 12, 14, 22, 0, 0, 0, time.UTC)
	ev := api.ActivityEvent{
		ActivityID: "77777777-7777-4777-8777-777777777777",
		SessionID:  "11111111-1111-4111-8111-111111111111",
		Kind:       api.ActivityKindIndexingCredentials,
		Status:     api.ActivityStatusActive,
		StartedAt:  started,
		TurnID:     "turn-42",
		AttemptID:  "attempt-7",
		CallID:     "call-99",
		Role:       api.ActivityCallRoleCoordinator,
		LocalPhase: api.ActivityLocalPhaseCredentialWait,
		Stalled:    true,
		Indexing: &api.CredentialIndexingProgress{
			RootID:                        "33333333-3333-4333-8333-333333333333",
			RootLabel:                     "web_app",
			DirectoriesVisited:            12,
			CredentialFilesRead:           2,
			StepReason:                    api.CredentialIndexingStepReasonCoverageRepair,
			StepSequence:                  5,
			CumulativeDirectoriesVisited:  140,
			CumulativeCredentialFilesRead: 9,
		},
	}

	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal activity event: %v", err)
	}
	var decoded api.ActivityEvent
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal activity event: %v", err)
	}
	if decoded.TurnID != ev.TurnID || decoded.AttemptID != ev.AttemptID || decoded.CallID != ev.CallID ||
		decoded.Role != ev.Role || decoded.LocalPhase != ev.LocalPhase || !decoded.Stalled {
		t.Fatalf("decoded correlation mismatch: got %+v want %+v", decoded, ev)
	}
	if decoded.Indexing == nil || *decoded.Indexing != *ev.Indexing {
		t.Fatalf("decoded indexing mismatch: got %+v want %+v", decoded.Indexing, ev.Indexing)
	}

	// Older payloads without CI05 optional fields must continue decoding cleanly.
	legacyJSON := `{"activity_id":"77777777-7777-4777-8777-777777777777","session_id":"11111111-1111-4111-8111-111111111111","kind":"indexing_credentials","status":"active","started_at":"2026-12-14T22:00:00Z","indexing":{"root_id":"33333333-3333-4333-8333-333333333333","root_label":"legacy_repo","directories_visited":8,"credential_files_read":1}}`
	var legacy api.ActivityEvent
	if err := json.Unmarshal([]byte(legacyJSON), &legacy); err != nil {
		t.Fatalf("unmarshal legacy activity event: %v", err)
	}
	if legacy.Role != "" || legacy.LocalPhase != "" || legacy.TurnID != "" || legacy.AttemptID != "" || legacy.CallID != "" || legacy.Stalled {
		t.Fatalf("legacy event should leave optional attribution empty: %+v", legacy)
	}
	if legacy.Indexing == nil || legacy.Indexing.RootLabel != "legacy_repo" || legacy.Indexing.DirectoriesVisited != 8 ||
		legacy.Indexing.CredentialFilesRead != 1 || legacy.Indexing.StepSequence != 0 || legacy.Indexing.CumulativeDirectoriesVisited != 0 {
		t.Fatalf("legacy indexing mismatch: %+v", legacy.Indexing)
	}
}
