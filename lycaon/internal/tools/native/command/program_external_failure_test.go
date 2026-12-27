package command

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestExternalLaunchFailurePreservesTypedRefusal(t *testing.T) {
	fallback := toolcontract.ProducerResult{Status: 127, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}
	var absent *confine.SocketResolveError
	for _, tc := range []struct {
		err  error
		code policycode.Code
	}{
		{&toolrejection.ToolReject{Code: policycode.RootNotAttached}, policycode.RootNotAttached},
		{&confine.SocketResolveError{Code: confine.SocketResolveChanged}, policycode.SandboxSocketPathChanged},
		{absent, policycode.SandboxSocketPathRefused},
	} {
		got, cause := externalLaunchFailure(errors.Join(errors.New("launch admission"), tc.err), fallback)
		if reject := toolrejection.AsToolReject(cause); reject == nil || reject.Code != tc.code {
			t.Fatalf("launch cause = %T, want rejection %s", cause, tc.code)
		}
		if got.Status != 2 || got.Terminal != toolcontract.ProducerRefused || got.StopCode != tc.code || got.EffectCertainty != toolcontract.EffectNone || got.PublicationEligible {
			t.Fatalf("typed launch refusal = %+v, want %s without effect or publication", got, tc.code)
		}
	}
	err := errors.New("executable unavailable")
	if ordinary, cause := externalLaunchFailure(err, fallback); ordinary != fallback || !errors.Is(cause, err) {
		t.Fatalf("ordinary launch failure = %+v, %v, want %+v and original error", ordinary, cause, fallback)
	}
}

func TestObservationMergePreservesEarlierRefusalsAndFailedStagesAcrossPipeline(t *testing.T) {
	first := confine.Observation{
		Applied:           true,
		Signals:           []string{confine.SignalBoundaryRefused},
		FailedStages:      []string{"/usr/local/bin/gh pr view"},
		TerminationReason: "exited",
		Refusals: confine.SandboxRefusals{
			Witness: confine.WitnessKernel,
			Refusals: []confine.SandboxRefusal{
				{
					Operation: "file-read-data",
					Target:    "/Users/person/Library/Keychains/login.keychain-db",
					Count:     1,
					Recovery:  confine.RecoverReadPath,
					Grant:     "/Users/person/Library/Keychains/login.keychain-db",
				},
			},
		},
	}
	second := confine.Observation{
		Applied:           true,
		TerminationReason: "exited",
		Refusals: confine.SandboxRefusals{
			Witness: confine.WitnessKernel,
		},
	}

	merged := first.Merge(second)
	if !merged.Applied || !merged.HasSignal(confine.SignalBoundaryRefused) {
		t.Fatalf("merged signals lost refusal: %+v", merged)
	}
	if !slices.Equal(merged.FailedStages, []string{"/usr/local/bin/gh pr view"}) {
		t.Fatalf("merged failed stages = %v", merged.FailedStages)
	}
	if len(merged.Refusals.Refusals) != 1 || merged.Refusals.Refusals[0].Grant != "/Users/person/Library/Keychains/login.keychain-db" {
		t.Fatalf("merged refusals = %+v", merged.Refusals)
	}

	repeated := merged.Merge(confine.Observation{
		Applied:      true,
		FailedStages: []string{"/usr/local/bin/gh pr view", "/usr/bin/curl https://api.github.com"},
		Refusals: confine.SandboxRefusals{
			Witness: confine.WitnessIncomplete,
			Refusals: []confine.SandboxRefusal{
				{
					Operation: "file-read-data",
					Target:    "/Users/person/Library/Keychains/login.keychain-db",
					Count:     2,
					Recovery:  confine.RecoverReadPath,
					Grant:     "/Users/person/Library/Keychains/login.keychain-db",
				},
			},
		},
	})
	if repeated.Refusals.Witness != confine.WitnessIncomplete {
		t.Fatalf("merged witness = %q, want %q", repeated.Refusals.Witness, confine.WitnessIncomplete)
	}
	if len(repeated.Refusals.Refusals) != 1 || repeated.Refusals.Refusals[0].Count != 3 {
		t.Fatalf("merged count = %+v", repeated.Refusals.Refusals)
	}
	if !slices.Equal(repeated.FailedStages, []string{"/usr/local/bin/gh pr view", "/usr/bin/curl https://api.github.com"}) {
		t.Fatalf("merged failed stages = %v", repeated.FailedStages)
	}
}

func TestExternalSocketStopFollowsProcessOutput(t *testing.T) {
	definition, err := compiledExternalDefinition()
	testutil.FailErr(t, "load external command", err)
	facts := definition.ReadOnlyFacts()
	spec := facts.Commands[0]
	inv := toolcontract.OperationInvocation{
		Kind:          toolcontract.ProgramChildInvocation,
		ActorID:       "actor",
		SessionID:     "session",
		Identity:      toolcontract.ExecutionIdentity{ProgramID: "program", NodeID: "node", ExecutionID: "child"},
		Scope:         toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope},
		Span:          toolcontract.SourceSpan{Line: 1, Column: 1, EndByte: 12},
		SourceUnitID:  "source",
		CatalogDigest: facts.CatalogDigest,
	}
	bound, err := toolcontract.BindOperation(definition, inv, spec.Name, spec.Effects[0].Mode, nil)
	testutil.FailErr(t, "bind external command", err)
	for _, warning := range []string{"", "child warning\n"} {
		d := &ProgramDispatcher{shared: &dispatchShared{}}
		var output strings.Builder
		stderr := &trackingWriter{w: &output}
		_, err := io.WriteString(stderr, warning)
		testutil.FailErr(t, "write process output", err)
		reject := capabilityrequest.SocketResolveReject(&confine.SocketResolveError{Code: confine.SocketResolveChanged, Path: "service.sock"})
		result := toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, StopCode: reject.Code, EffectCertainty: toolcontract.EffectAttempted}
		cause := d.noteStatementStop(bound, result, stderr, reject)
		line, ok := strings.CutPrefix(output.String(), warning)
		if !ok || strings.Count(line, "\n") != 1 || !strings.Contains(line, reject.Code.String()) {
			t.Fatalf("process output %q and socket stop became %q", warning, output.String())
		}
		first := d.firstRejection()
		if !errors.Is(cause, reject) || first == nil || first.operation.Invocation() != inv {
			t.Fatalf("lost external rejection: %v, first=%+v", cause, first)
		}
	}
}
