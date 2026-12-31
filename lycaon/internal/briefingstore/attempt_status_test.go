package briefingstore

import (
	"slices"
	"testing"

	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestStoredAttemptStatusesPublishEveryDeclaredWireStatus(t *testing.T) {
	expected := map[AttemptStatus]wire.BriefingAttemptStatus{
		AttemptIdle:      wire.BriefingAttemptStatusIdle,
		AttemptPending:   wire.BriefingAttemptStatusPending,
		AttemptComplete:  wire.BriefingAttemptStatusComplete,
		AttemptFailed:    wire.BriefingAttemptStatusFailed,
		AttemptCancelled: wire.BriefingAttemptStatusCanceled,
	}
	published := []wire.BriefingAttemptStatus{wire.BriefingAttemptStatusAbsent}
	for stored, want := range expected {
		status, err := stored.Wire()
		if err != nil {
			t.Fatalf("%q: %v", stored, err)
		}
		if status != want {
			t.Fatalf("%q.Wire() = %q, want %q", stored, status, want)
		}
		published = append(published, status)
	}
	declared := wire.AllBriefingAttemptStatusValues()
	slices.Sort(published)
	slices.Sort(declared)
	if !slices.Equal(published, declared) {
		t.Fatalf("published %v, declared %v", published, declared)
	}
	if _, err := AttemptStatus("undeclared").Wire(); err == nil {
		t.Fatal("an undeclared stored status must be refused")
	}
}
