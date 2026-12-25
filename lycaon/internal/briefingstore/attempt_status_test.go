package briefingstore

import (
	"slices"
	"testing"

	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestStoredAttemptStatusesPublishEveryDeclaredWireStatus(t *testing.T) {
	published := []wire.BriefingAttemptStatus{wire.BriefingAttemptStatusAbsent}
	for _, stored := range []AttemptStatus{AttemptIdle, AttemptPending, AttemptComplete, AttemptFailed, AttemptCancelled} {
		status, err := stored.Wire()
		if err != nil {
			t.Fatalf("%q: %v", stored, err)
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
