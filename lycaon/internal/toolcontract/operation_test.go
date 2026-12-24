package toolcontract

import (
	"encoding/json"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"testing"
)

func TestOperationDefinitionIsDetachedAndUsesExistingContract(t *testing.T) {
	contract, _ := Lookup("write")
	contract.SecretReferenceArgs = []string{"content"}
	schema := json.RawMessage(`{"type":"object","required":["path","content"]}`)
	definition, err := ToolOperation("write", schema, contract)
	if err != nil {
		t.Fatalf("compile write: %v", err)
	}
	contract.SecretReferenceArgs[0] = "changed"
	schema[2] = 'X'
	facts := definition.Facts()
	if facts.Contract.Owner != "filesystem" || facts.Contract.Lifecycle != contract.Lifecycle || facts.Contract.SecretReferenceArgs[0] != "content" || definition.Digest() == "" {
		t.Fatalf("lost owner contract: %+v", facts.Contract)
	}
	facts.Resources[0].Maximum = -1
	facts.Streams.Statuses[0] = "changed"
	if again := definition.Facts(); again.Resources[0].Maximum < 0 || again.Streams.Statuses[0] == "changed" {
		t.Fatal("definition shares mutable data")
	}
	for _, invalid := range []OperationFacts{{}, {Identity: "write", Version: 1, Contract: contract, Arguments: json.RawMessage(`{"type":"string"}`), ProgressGate: ProgressExistingAdmission, RejectionContract: "write"}} {
		if _, err := NewOperationDefinition(invalid); err == nil {
			t.Fatal("invalid definition admitted")
		}
	}
	for _, schema := range []string{`{"type":"object","required":"path"}`, `{"type":"object","properties":{"path":17}}`} {
		invalid := definition.Facts()
		invalid.Arguments = json.RawMessage(schema)
		if _, err := NewOperationDefinition(invalid); err == nil {
			t.Fatalf("invalid schema admitted: %s", schema)
		}
	}
}

func TestProducerPublicationRequiresCompleteEligibleOutcome(t *testing.T) {
	completeNoMatch := ProducerResult{Status: 1, Terminal: ProducerCompleted, Complete: true, PublicationEligible: true, PublicationBasis: NativeComparisonPublication, EffectCertainty: EffectNone}
	if err := completeNoMatch.Validate(); err != nil {
		t.Fatalf("status one complete result: %v", err)
	}
	if (ProducerResult{Terminal: ProducerCompleted, EffectCertainty: "invented"}).Validate() == nil {
		t.Fatal("unclassified effect certainty admitted")
	}
	for _, result := range []ProducerResult{
		{Status: 0, Terminal: ProducerCompleted, PublicationEligible: true},
		{Status: 0, Terminal: ProducerInterrupted, Complete: true, PublicationEligible: true},
		{Status: 0, Terminal: ProducerCompleted, Complete: true, PublicationEligible: true, StopCode: policycode.CommandLimitExceeded},
		{Status: 1, Terminal: ProducerCompleted, Complete: true, PublicationEligible: true},
		{Status: -1, Terminal: ProducerCompleted}, {Terminal: "invented"},
	} {
		result.EffectCertainty = EffectNone
		if result.Validate() == nil {
			t.Fatalf("invalid producer admitted: %+v", result)
		}
	}
}

func TestRetainedOperationCatalogClosesOverTypedCommandReferences(t *testing.T) {
	catalog, err := LanguageV1()
	if err != nil {
		t.Fatalf("load catalog: %v", err)
	}
	for _, row := range catalog.Tools {
		contract, ok := Lookup(row.Tool)
		if !ok {
			t.Fatalf("missing owner declaration: %s", row.Tool)
		}
		definition, err := ToolOperation(row.Tool, json.RawMessage(`{"type":"object"}`), contract)
		if err != nil {
			t.Fatalf("compile %s: %v", row.Tool, err)
		}
		facts := definition.Facts()
		if facts.Contract.Owner != row.Owner || facts.RejectionContract != row.Tool || facts.Identity != row.Tool || facts.CatalogDigest != LanguageCatalogDigest() || len(facts.Commands) != len(row.CommandForms) {
			t.Fatalf("operation closure lost for %s", row.Tool)
		}
	}
}

func TestInvocationScopeAdmitsExplicitProjectlessSession(t *testing.T) {
	invocation := OperationInvocation{Kind: ProgramChildInvocation, Identity: ExecutionIdentity{ProgramID: "p", NodeID: "n", ExecutionID: "e"}, ActorID: "actor", SessionID: "s", Scope: OperationScope{Kind: SessionOperationScope}, SourceUnitID: "source", Span: SourceSpan{Line: 1, Column: 1}, CatalogDigest: LanguageCatalogDigest()}
	if err := invocation.Validate(); err != nil {
		t.Fatalf("projectless explicit session refused: %v", err)
	}
	for _, scope := range []OperationScope{{}, {Kind: "invented"}, {Kind: ProjectOperationScope}, {Kind: SessionOperationScope, ProjectID: "project"}, {Kind: SessionOperationScope, RootID: "root"}, {Kind: SessionOperationScope, BranchID: "branch"}} {
		invocation.Scope = scope
		if invocation.Validate() == nil {
			t.Fatalf("contradictory scope admitted: %+v", scope)
		}
	}
}

func TestStructuredInvocationUsesActualCallWithoutProgramIdentity(t *testing.T) {
	in := OperationInvocation{Kind: StructuredToolInvocation, ModelToolCallID: "actual-model-call", ActorID: "actor", SessionID: "session", Scope: OperationScope{Kind: SessionOperationScope}, CatalogDigest: LanguageCatalogDigest()}
	if err := in.Validate(); err != nil {
		t.Fatalf("retained structured context refused: %v", err)
	}
	for _, mutate := range []func(*OperationInvocation){
		func(i *OperationInvocation) { i.ModelToolCallID = "" },
		func(i *OperationInvocation) { i.Identity.ProgramID = "invented" },
		func(i *OperationInvocation) { i.SourceUnitID = "invented" },
		func(i *OperationInvocation) { i.Span.Line = 1 },
		func(i *OperationInvocation) { i.Kind = ProgramChildInvocation },
	} {
		invalid := in
		mutate(&invalid)
		if invalid.Validate() == nil {
			t.Fatalf("contradictory invocation admitted: %+v", invalid)
		}
	}
}

// A refused stage of any multi-mode catalog command is attributed to its own
// command and invocation without classing it as one of the command's modes.
func TestRefusedStageBindsMultiModeCommandsWithoutAMode(t *testing.T) {
	catalog, err := LanguageV1()
	testutil.FailErr(t, "LanguageV1 failed", err)
	invocation := OperationInvocation{Kind: ProgramChildInvocation, Identity: ExecutionIdentity{ProgramID: "p", NodeID: "n", ExecutionID: "e"}, ActorID: "actor", SessionID: "s", Scope: OperationScope{Kind: SessionOperationScope}, SourceUnitID: "source", Span: SourceSpan{Line: 1, Column: 1}, CatalogDigest: LanguageCatalogDigest()}
	multiMode := 0
	for _, spec := range catalog.Commands {
		if len(spec.Effects) < 2 {
			continue
		}
		multiMode++
		definition, err := CatalogCommandOperation(spec, catalog.Language.Limits)
		if err != nil {
			t.Fatalf("compile %s: %v", spec.Name, err)
		}
		if _, err := BindOperation(definition, invocation, spec.Name, "", nil); err == nil {
			t.Fatalf("%s bound without a selected mode", spec.Name)
		}
		bound, err := BindRefusedStage(definition, invocation, spec.Name)
		if err != nil {
			t.Fatalf("refused %s stage unattributed: %v", spec.Name, err)
		}
		if bound.Command() != spec.Name || bound.Invocation() != invocation || bound.Definition().Digest() != definition.Digest() || bound.Mode() != "" || bound.Effects() != 0 {
			t.Fatalf("refused %s stage classed or misattributed: %+v", spec.Name, bound)
		}
		if _, err := BindRefusedStage(definition, invocation, spec.Name+"-undeclared"); err == nil {
			t.Fatalf("%s definition attributed an undeclared command", spec.Name)
		}
		foreign := invocation
		foreign.CatalogDigest = "other"
		if _, err := BindRefusedStage(definition, foreign, spec.Name); err == nil {
			t.Fatalf("%s attributed under another catalog", spec.Name)
		}
	}
	if multiMode == 0 {
		t.Fatal("catalog declares no multi-mode command")
	}
}
