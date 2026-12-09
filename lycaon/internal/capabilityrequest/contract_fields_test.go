package capabilityrequest

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Every declared capability_request field has a presence reading and a
// capability, so a field added to the table is checked against contracts.
func TestEveryRequestFieldIsCheckedAgainstItsCapability(t *testing.T) {
	fields := toolcontract.CapabilityRequestFields()
	if len(requestFieldPresence) != len(fields) {
		t.Fatalf("presence readings %d, declared fields %d", len(requestFieldPresence), len(fields))
	}
	for _, field := range fields {
		if requestFieldPresence[field] == nil {
			t.Fatalf("%s has no presence reading", field)
		}
		if _, ok := toolcontract.CapabilityForRequestField(field); !ok {
			t.Fatalf("%s has no capability", field)
		}
	}
	if _, ok := toolcontract.CapabilityForRequestField("network"); ok {
		t.Fatal("an undeclared field has a capability")
	}
	if got := (*CapabilityRequest)(nil).requestedFields(); got != nil {
		t.Fatalf("nil request asks for %v", got)
	}
}

// A request is refused for the first field whose capability the contract
// does not declare.
func TestContractRefusesEachUndeclaredField(t *testing.T) {
	args := map[string]any{"capability_request": map[string]any{"process_control": true}}
	if reject := ValidateCapabilityContract("tool", toolcontract.Contract{}, args); reject == nil || reject.Data["capability"] != "process_control" {
		t.Fatalf("undeclared process_control: %+v", reject)
	}
	supported := toolcontract.Contract{Capabilities: toolcontract.CapabilityProcessControl}
	if reject := ValidateCapabilityContract("tool", supported, args); reject != nil {
		t.Fatalf("declared process_control refused: %+v", reject)
	}
}
