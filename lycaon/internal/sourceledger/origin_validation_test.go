package sourceledger

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestSourceLedgerRefusesUnknownOriginAtBoundary(t *testing.T) {
	store, ctx := openLedger(t)

	for _, badOrigin := range []api.SourceChangeOrigin{"", "unknown_origin", "system"} {
		prep, err := store.Prepare(ctx, []RecordInput{{
			RecordLocation: RecordLocation{RootID: "r1", Path: "bad.go"},
			ProjectID:      "p1",
			Op:             api.SourceChangeOpCreate,
			Origin:         badOrigin,
			After:          []byte("package main\n"),
		}})
		if err == nil {
			prep.Close()
			t.Fatalf("Prepare accepted invalid origin %q; expected error", badOrigin)
		}
		if _, err := normalizedInput(RecordInput{Origin: badOrigin}); err == nil {
			t.Fatalf("normalizedInput accepted invalid origin %q; expected error", badOrigin)
		}
	}

	for _, tc := range []struct {
		origin  api.SourceChangeOrigin
		cause   string
		capture string
	}{
		{api.SourceChangeOriginAgent, "agent_tool", "exact"},
		{api.SourceChangeOriginUser, "human_edit", "exact"},
		{api.SourceChangeOriginExternal, "external_observation", "observed"},
	} {
		norm, err := normalizedInput(RecordInput{Origin: tc.origin})
		if err != nil {
			t.Fatalf("normalizedInput(%q) failed: %v", tc.origin, err)
		}
		if norm.Cause != tc.cause || norm.CaptureQuality != tc.capture {
			t.Fatalf("normalizedInput(%q) = (cause=%q, capture=%q), want (%q, %q)",
				tc.origin, norm.Cause, norm.CaptureQuality, tc.cause, tc.capture)
		}
	}
}
