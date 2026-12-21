package toolcontract_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestCompiledBatchContracts(t *testing.T) {
	for _, name := range []string{"read", "grep", "find", "list_dir", "git_status", "scan_query"} {
		if !mustContract(t, name).Concurrent() {
			t.Fatalf("%q should be concurrent", name)
		}
	}
	for _, name := range []string{"write", "command", "task", "workflow_advance", "scan_pack"} {
		if mustContract(t, name).Concurrent() {
			t.Fatalf("%q should be serial", name)
		}
	}
	for _, name := range []string{"web_search", "fetch_url"} {
		contract := mustContract(t, name)
		if contract.ConcurrentFor(nil) || contract.ConcurrentFor(map[string]any{"parallel": false}) {
			t.Fatalf("%q should remain serial without opt-in", name)
		}
		if !contract.ConcurrentFor(map[string]any{"parallel": true}) {
			t.Fatalf("%q should admit explicit parallel opt-in", name)
		}
		if contract.BatchConcurrencyLimit != 4 {
			t.Fatalf("%q concurrency cap = %d want 4", name, contract.BatchConcurrencyLimit)
		}
	}
}

func TestOptInBatchRequiresBothCalls(t *testing.T) {
	search := mustContract(t, "web_search")
	parallel := map[string]any{"parallel": true}
	if !toolcontract.BatchGroupableCalls("web_search", parallel, search, "web_search", parallel, search) {
		t.Fatal("two opted-in web searches should group")
	}
	if toolcontract.BatchGroupableCalls("web_search", parallel, search, "web_search", nil, search) {
		t.Fatal("an omitted opt-in must keep the pair serial")
	}
	fetch := mustContract(t, "fetch_url")
	if !toolcontract.BatchGroupableCalls("fetch_url", parallel, fetch, "fetch_url", parallel, fetch) {
		t.Fatal("independent research reads should group")
	}
}

func TestSameToolBatchIsolation(t *testing.T) {
	sameOnly := toolcontract.Contract{Owner: "fixture", Batch: toolcontract.BatchSameTool}
	read := mustContract(t, "read")
	grep := mustContract(t, "grep")
	if !toolcontract.BatchGroupableCalls("same_only", nil, sameOnly, "same_only", nil, sameOnly) {
		t.Fatal("same-tool batch should group with itself")
	}
	if toolcontract.BatchGroupableCalls("same_only", nil, sameOnly, "read", nil, read) {
		t.Fatal("same-tool batch must not group with read")
	}
	if !toolcontract.BatchGroupableCalls("read", nil, read, "grep", nil, grep) {
		t.Fatal("shared reads should group")
	}
}

func TestUnknownToolFailsConservative(t *testing.T) {
	if _, ok := toolcontract.Lookup("future_dynamic_tool"); ok {
		t.Fatal("unknown tool must not acquire a contract")
	}
	for _, name := range []string{" read", "read ", "READ"} {
		if _, ok := toolcontract.Lookup(name); ok {
			t.Fatalf("non-canonical tool %q acquired a contract", name)
		}
	}
}

func TestCompiledOrderAndLifecycle(t *testing.T) {
	for _, retired := range []string{"summarize", "survey_repo"} {
		if _, ok := toolcontract.Lookup(retired); ok {
			t.Fatalf("retired tool %q must not have an active compiled contract", retired)
		}
	}
	if got := mustContract(t, "wait").Order; got != toolcontract.TurnOrderTerminal {
		t.Fatalf("wait order = %v", got)
	}
	if got := mustContract(t, "write").Lifecycle; got != toolcontract.LifecycleEffectAttempt {
		t.Fatalf("write lifecycle = %v", got)
	}
	if got := mustContract(t, "scan_pack").Lifecycle; got != toolcontract.LifecycleDurableJob {
		t.Fatalf("scan_pack lifecycle = %v", got)
	}
	if got := mustContract(t, "command").Lifecycle; got != toolcontract.LifecycleEffectAttempt {
		t.Fatalf("command lifecycle = %v", got)
	}
	if got := mustContract(t, "promote_overlay").Lifecycle; got != toolcontract.LifecycleJournaledMutation {
		t.Fatalf("promote_overlay lifecycle = %v", got)
	}
}

func TestCompiledBoundedInProcess(t *testing.T) {
	for _, name := range []string{"git_status", "git_diff", "git_log", "git_show", "read", "write", "grep"} {
		if !mustContract(t, name).BoundedInProcess {
			t.Fatalf("%q should be bounded in process", name)
		}
	}
	for _, name := range []string{"command", "verify", "terminal_open", "wait", "http_request"} {
		if mustContract(t, name).BoundedInProcess {
			t.Fatalf("%q must not be marked bounded in process", name)
		}
	}
}

func TestCapabilityRequestFieldsParse(t *testing.T) {
	fields := toolcontract.CapabilityRequestFields()
	if len(fields) == 0 {
		t.Fatal("CapabilityRequestFields empty")
	}
	for _, field := range fields {
		if !toolcontract.IsCapabilityRequestField(field) {
			t.Fatalf("IsCapabilityRequestField(%q) = false", field)
		}
	}
	if toolcontract.IsCapabilityRequestField("network") {
		t.Fatal("unknown request field must not parse")
	}
}

func mustContract(t *testing.T, name string) toolcontract.Contract {
	t.Helper()
	contract, ok := toolcontract.Lookup(name)
	if !ok {
		t.Fatalf("contract %q is not declared", name)
	}
	return contract
}

// A dynamic tool declares its external subsystem owner.
func TestExternalContractIsHostDeclared(t *testing.T) {
	contract := toolcontract.External("mcp:coropa")
	if contract.Owner != "mcp:coropa" {
		t.Fatalf("owner = %q, want mcp:coropa", contract.Owner)
	}
	if contract.Lifecycle != toolcontract.LifecycleEffectAttempt {
		t.Fatalf("lifecycle = %v, want effect_attempt", contract.Lifecycle)
	}
	if contract.Reversibility != toolcontract.ReversibilityRecoverable {
		t.Fatalf("reversibility = %v, want recoverable", contract.Reversibility)
	}
	if contract.Evidence() != toolcontract.EvidenceAttempt {
		t.Fatalf("evidence = %v, want attempt", contract.Evidence())
	}
	if !contract.MutatesWorld() {
		t.Fatal("an external call the host cannot bound must count as mutating")
	}
}

func TestHistoricalCommandFormToolBoundary(t *testing.T) {
	// Derive the expected prior command-form set directly from the authoritative
	// schemas/agent-public-retirements.json catalog (zero repeated lists).
	repoRoot := filepath.Dir(configlayout.FindModuleRoot())
	raw, err := os.ReadFile(filepath.Join(repoRoot, "schemas", "agent-public-retirements.json"))
	if err != nil {
		t.Fatalf("read retirements schema: %v", err)
	}
	var doc struct {
		PriorToolDispositions map[string]string `json:"prior_tool_dispositions"`
		Vocabularies          struct {
			Tools map[string]json.RawMessage `json:"tools"`
		} `json:"vocabularies"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode retirements schema: %v", err)
	}
	if len(doc.PriorToolDispositions) == 0 {
		t.Fatal("schemas/agent-public-retirements.json declares no prior_tool_dispositions")
	}

	for name := range doc.Vocabularies.Tools {
		want := doc.PriorToolDispositions[name] == toolcontract.DispositionToolAndCommandForm
		if got := toolcontract.HistoricalCommandFormTool(name); got != want {
			t.Errorf("HistoricalCommandFormTool(%q) = %v, want %v", name, got, want)
		}
		if got := toolcontract.ProgramResultProvenanceTool(name); got != want {
			t.Errorf("ProgramResultProvenanceTool(%q) = %v, want %v", name, got, want)
		}
		if want && (toolcontract.CommandFormTool(name) || toolcontract.IsCommandOperation(name)) {
			t.Errorf("%q: retired prior command-form tool must not be active CommandFormTool or IsCommandOperation", name)
		}
	}

	for _, active := range []string{"command", "verify"} {
		if !toolcontract.ProgramResultTool(active) || !toolcontract.ProgramResultProvenanceTool(active) {
			t.Fatalf("%q: expected ProgramResultTool and ProgramResultProvenanceTool to be true", active)
		}
	}
}
