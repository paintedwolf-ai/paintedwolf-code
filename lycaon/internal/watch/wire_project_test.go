package watch

import (
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestWireProjectRoundTripsDeclaredConditionAndGateKinds(t *testing.T) {
	for _, kind := range wire.AllWatchConditionKindValues() {
		dto := ConditionToWire(awaitstore.Condition{Kind: string(kind)})
		if dto.Kind != kind {
			t.Fatalf("ConditionToWire(%q).Kind = %q, want %q", kind, dto.Kind, kind)
		}
		roundTrip := ConditionFromWire(dto)
		if roundTrip.Kind != string(kind) {
			t.Fatalf("ConditionFromWire(%q).Kind = %q, want %q", kind, roundTrip.Kind, kind)
		}
	}
	for _, kind := range wire.AllWatchGateKindValues() {
		dto := GateToWire(&awaitstore.Condition{Kind: string(kind)})
		if dto == nil || dto.Kind != kind {
			t.Fatalf("GateToWire(%q) = %+v, want kind %q", kind, dto, kind)
		}
		roundTrip := GateFromWire(dto)
		if roundTrip == nil || roundTrip.Kind != string(kind) {
			t.Fatalf("GateFromWire(%q) = %+v, want kind %q", kind, roundTrip, kind)
		}
	}
}
