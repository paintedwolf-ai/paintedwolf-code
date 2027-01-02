package invocation_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestActivitySummaryNamesAllFilesWrittenInLoop(t *testing.T) {
	f := newProgramReceiptFixture(t)
	contract, ok := toolcontract.Lookup("write")
	if !ok {
		t.Fatal("write contract missing")
	}
	definition, err := toolcontract.ToolOperation("write", json.RawMessage(`{"type":"object"}`), contract)
	testutil.FailErr(t, "freeze write operation", err)
	command := definition.Facts().Commands[0]
	for _, attached := range definition.Facts().Commands {
		if attached.Name == "tee" {
			command = attached
		}
	}

	files := []string{"first.txt", "second.txt", "third.txt"}
	for _, name := range files {
		in := toolcontract.OperationInvocation{
			Kind: toolcontract.ProgramChildInvocation,
			Identity: toolcontract.ExecutionIdentity{
				ProgramID:         f.program,
				NodeID:            "cat-node",
				ExecutionID:       uuid.NewString(),
				ParentExecutionID: f.root,
			},
			ActorID:       "fixture-person",
			SessionID:     f.session,
			Scope:         toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope},
			SourceUnitID:  "submitted",
			Span:          f.span,
			CatalogDigest: toolcontract.LanguageCatalogDigest(),
		}
		raw := map[string]any{
			"path_targets": map[string]any{"write": []any{name}},
		}
		expanded, release, err := toolcontract.NewReviewedOperationInputs(t.Context(), programMemory(t), raw)
		testutil.FailErr(t, "freeze expanded inputs", err)
		err = f.recorder.PrepareChild(t.Context(), toolcontract.ProgramChildStart{
			ParentReceiptID:    f.parent,
			Invocation:         in,
			Definition:         definition,
			ArgumentsReference: "output:expanded-" + name,
			ExpandedInputs:     expanded,
			Canonical:          command.Name + " " + name,
		})
		release()
		testutil.FailErr(t, "prepare loop write child", err)
		bound, err := toolcontract.BindOperation(definition, in, command.Name, command.Effects[0].Mode, nil)
		testutil.FailErr(t, "bind loop write child", err)
		f.startReviewed(t, bound, raw)
		err = f.recorder.SettleChild(t.Context(), bound.Invocation().Identity.ExecutionID, toolcontract.ProgramChildSettlement{
			Result: toolcontract.ProducerResult{
				Status:          0,
				Terminal:        toolcontract.ProducerCompleted,
				Complete:        true,
				EffectCertainty: toolcontract.EffectCompleted,
			},
			OwnerInvoked:    true,
			DetailReference: "output:done-" + name,
		})
		testutil.FailErr(t, "settle loop write child", err)
	}
	status := 0
	err = f.recorder.SettleProgram(t.Context(), f.program, toolcontract.ProgramSettlement{
		State:           "completed",
		Status:          &status,
		DetailReference: "output:program",
	})
	testutil.FailErr(t, "settle program", err)

	summary, err := f.recorder.ActivitySummary(t.Context(), f.session, f.program)
	testutil.FailErr(t, "read activity summary", err)
	if len(summary.Activities) != 1 {
		t.Fatalf("activities = %+v, want 1 folded write activity", summary.Activities)
	}
	got := summary.Activities[0]
	if got.ExecutionCount != len(files) {
		t.Fatalf("ExecutionCount = %d, want %d", got.ExecutionCount, len(files))
	}
	for _, name := range files {
		if !strings.Contains(got.Subject, name) {
			t.Fatalf("Subject = %q, missing written file %q", got.Subject, name)
		}
	}
}
