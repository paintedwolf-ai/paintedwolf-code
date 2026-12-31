package hitl

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestNativeApprovalCapacityCoversAnsweringBeforePublication(t *testing.T) {
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "read production capacity", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "create production memory", err)
	option := CurrentActionOption()
	option.Coverage = strings.Repeat("x", 200<<16)
	projection, release, err := NewNativeAuthorityProjection(t.Context(), memory, []ApprovalOption{option})
	testutil.FailErr(t, "encode a plan that fits creation", err)
	release()
	var capacity *toolcontract.ProgramMemoryLimitError
	if err := admitAuthorityLifecycle(t.Context(), projection, []ApprovalOption{option}); !errors.As(err, &capacity) {
		t.Fatalf("unanswerable plan passed publication admission: %v", err)
	}
	lifecycle, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "create lifecycle ledger", err)
	capacity = nil
	if err := admitAuthorityLifecycleWith(t.Context(), lifecycle, projection, []ApprovalOption{option}); !errors.As(err, &capacity) {
		t.Fatalf("unanswerable plan passed bounded lifecycle admission: %v", err)
	}
	if lifecycle.Peak().State == 0 {
		t.Fatal("lifecycle admission never reserved state before refusing")
	}
	if lifecycle.InUse().State != 0 {
		t.Fatalf("lifecycle admission retained %d bytes after refusal", lifecycle.InUse().State)
	}
	if memory.InUse().State != 0 {
		t.Fatal("publication retained encoder state")
	}
}

func TestNativeAuthorityFailureReleasesEachAdmittedPhase(t *testing.T) {
	original := CurrentActionOption()
	generous := toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 64 << 20}
	source, err := toolcontract.NewProgramMemory(generous)
	testutil.FailErr(t, "create encoding ledger", err)
	projection, release, err := NewNativeAuthorityProjection(t.Context(), source, []ApprovalOption{original})
	testutil.FailErr(t, "encode authority fixture", err)
	release()

	// Measure each phase on the same fixture and confirm full restore succeeds.
	decodeMem, err := toolcontract.NewProgramMemory(generous)
	testutil.FailErr(t, "create decode ledger", err)
	_, releaseDecode, err := projection.value.Value(t.Context(), decodeMem)
	testutil.FailErr(t, "decode authority fixture", err)
	decodePeak, decodeRetained := decodeMem.Peak().State, decodeMem.InUse().State
	releaseDecode()
	if decodeMem.InUse().State != 0 {
		t.Fatalf("decode retained %d bytes after release", decodeMem.InUse().State)
	}

	reencodeMem, err := toolcontract.NewProgramMemory(generous)
	testutil.FailErr(t, "create reencode ledger", err)
	_, _, releaseReencode, err := toolcontract.RestoreNativeValue(
		t.Context(), reencodeMem, toolcontract.ApprovalAuthorityDomain,
		projection.Representation(), projection.Digest(), projection.Canonical(),
	)
	testutil.FailErr(t, "restore native value fixture", err)
	reencodePeak, reencodeRetained := reencodeMem.Peak().State, reencodeMem.InUse().State
	releaseReencode()
	if reencodeMem.InUse().State != 0 {
		t.Fatalf("reencode retained %d bytes after release", reencodeMem.InUse().State)
	}

	fullMem, err := toolcontract.NewProgramMemory(generous)
	testutil.FailErr(t, "create full restore ledger", err)
	restored, releaseFull, err := restoreNativeAuthority(
		t.Context(), fullMem,
		projection.Representation(), projection.Digest(), projection.Canonical(),
	)
	testutil.FailErr(t, "full restore of authority fixture", err)
	if !reflect.DeepEqual(restored.options, []ApprovalOption{original}) {
		t.Fatalf("restored options = %+v, want %+v", restored.options, []ApprovalOption{original})
	}
	fullPeak := fullMem.Peak().State
	releaseFull()
	if fullMem.InUse().State != 0 {
		t.Fatalf("full restore retained %d bytes after release", fullMem.InUse().State)
	}

	if !(decodePeak > 1 && reencodePeak > decodePeak && fullPeak > reencodePeak) {
		t.Fatalf("expected strictly increasing phase peaks, got decode=%d reencode=%d full=%d", decodePeak, reencodePeak, fullPeak)
	}

	phases := []struct {
		name    string
		limit   int64
		minPeak int64
	}{
		{name: "decode", limit: decodePeak - 1, minPeak: 0},
		{name: "reencode", limit: reencodePeak - 1, minPeak: decodeRetained},
		{name: "bind", limit: fullPeak - 1, minPeak: reencodeRetained},
	}
	for _, phase := range phases {
		t.Run(phase.name, func(t *testing.T) {
			state, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: phase.limit})
			testutil.FailErr(t, "create bounded phase ledger", err)
			_, _, err = restoreNativeAuthority(
				t.Context(), state,
				projection.Representation(), projection.Digest(), projection.Canonical(),
			)
			var capacity *toolcontract.ProgramMemoryLimitError
			if !errors.As(err, &capacity) {
				t.Fatalf("phase %s at limit %d: err = %v, want *ProgramMemoryLimitError", phase.name, phase.limit, err)
			}
			if state.Peak().State < phase.minPeak {
				t.Fatalf("phase %s failed before completing prior phase: peak=%d want >= %d", phase.name, state.Peak().State, phase.minPeak)
			}
			if state.InUse().State != 0 {
				t.Fatalf("phase %s at limit %d retained %d bytes", phase.name, phase.limit, state.InUse().State)
			}
		})
	}
}
