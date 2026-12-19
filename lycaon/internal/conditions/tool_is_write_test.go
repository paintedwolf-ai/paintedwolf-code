package conditions_test

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestToolIsWriteEnumeratedCatalogOperations(t *testing.T) {
	t.Parallel()
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "build conditions registry", err)

	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "load native manifest", err)

	// Enumerate every declared native tool/operation from the manifest.
	// tool_is_write must hold for every operation with execution_capabilities: file_change
	// or mutates_content, and must be false for all other declared operations.
	fileChangeChecked := 0
	nonMutatingChecked := 0
	for name := range cfg.Owner {
		contract, ok := toolcontract.Lookup(name)
		if !ok {
			continue
		}
		want := contract.Supports(toolcontract.CapabilityFileChange) || toolcontract.MutatesContent(name)
		got, err := reg.Evaluate("tool_is_write", conditions.EvalContext{ToolName: name})
		testutil.FailErr(t, "evaluate tool_is_write for "+name, err)
		if got != want {
			t.Errorf("tool_is_write(%q) = %v, want %v (file_change=%v mutates_content=%v)",
				name, got, want, contract.Supports(toolcontract.CapabilityFileChange), toolcontract.MutatesContent(name))
		}
		if want {
			fileChangeChecked++
		} else {
			nonMutatingChecked++
		}
	}
	if fileChangeChecked == 0 || nonMutatingChecked == 0 {
		t.Fatalf("insufficient coverage: fileChangeChecked=%d nonMutatingChecked=%d", fileChangeChecked, nonMutatingChecked)
	}
}

func TestToolIsWriteEnumeratedBoundNativeEffects(t *testing.T) {
	t.Parallel()
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "build conditions registry", err)

	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "load command language catalog", err)

	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	testutil.FailErr(t, "build mutation effect", err)

	inv := toolcontract.OperationInvocation{
		Kind:          toolcontract.ProgramChildInvocation,
		Identity:      toolcontract.ExecutionIdentity{ProgramID: "prog", NodeID: "node", ExecutionID: "exec"},
		ActorID:       "actor",
		SessionID:     "sess",
		Scope:         toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope},
		SourceUnitID:  "src",
		Span:          toolcontract.SourceSpan{StartByte: 0, EndByte: 1, Line: 1, Column: 1},
		CatalogDigest: toolcontract.LanguageCatalogDigest(),
	}

	// Enumerate every command and every effect mode in the language catalog.
	mutatingModes := 0
	readOnlyModes := 0
	for _, spec := range catalog.Commands {
		def, err := toolcontract.CatalogCommandOperation(spec, catalog.Language.Limits)
		testutil.FailErr(t, "compile catalog command "+spec.Name, err)
		for _, eff := range spec.Effects {
			var child *toolcontract.CommandEffects
			if len(eff.Requires) > 0 {
				// Skip modes whose effects depend on a composed child effect set.
				effects, reqErr := eff.CommandEffects(nil)
				if reqErr != nil {
					continue
				}
				_ = effects
			}
			bound, err := toolcontract.BindOperation(def, inv, spec.Name, eff.Mode, child)
			if err != nil {
				continue
			}
			want := bound.Effects().Allows(mutation)
			// ToolName is intentionally set to the outer model tool ("command")
			// to prove tool_is_write uses the typed NativeOperation, not ToolName.
			got, err := reg.Evaluate("tool_is_write", conditions.EvalContext{
				ToolName:        "command",
				NativeOperation: &bound,
			})
			testutil.FailErr(t, "evaluate tool_is_write for "+spec.Name+"/"+eff.Mode, err)
			if got != want {
				t.Errorf("tool_is_write(command=%q, mode=%q, effects=%v) = %v, want %v",
					spec.Name, eff.Mode, bound.Effects().Classes(), got, want)
			}
			if want {
				mutatingModes++
			} else {
				readOnlyModes++
			}
		}
	}
	if mutatingModes == 0 || readOnlyModes == 0 {
		t.Fatalf("insufficient bound effect coverage: mutating=%d readOnly=%d", mutatingModes, readOnlyModes)
	}

	// Redirect publication (e.g., > and >>) binds the write owner with CommandMutation.
	writeContract, ok := toolcontract.Lookup("write")
	if !ok {
		t.Fatal("missing write contract")
	}
	writeDef, err := toolcontract.ToolOperation("write", json.RawMessage(`{"type":"object"}`), writeContract)
	testutil.FailErr(t, "build write operation definition", err)
	for _, op := range []string{">", ">>"} {
		bound, err := toolcontract.BindPublication(writeDef, inv, toolcontract.RedirectPublication, op)
		testutil.FailErr(t, "bind redirect "+op, err)
		got, err := reg.Evaluate("tool_is_write", conditions.EvalContext{
			ToolName:        "command",
			NativeOperation: &bound,
		})
		testutil.FailErr(t, "evaluate tool_is_write for redirect "+op, err)
		if !got {
			t.Errorf("tool_is_write for redirect %q = false, want true", op)
		}
	}
}
