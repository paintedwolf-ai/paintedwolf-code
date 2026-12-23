package nativemanifest

import "testing"

// ask_allowed is refused for exactly the declared protected capabilities.
func TestAskAllowedRefusesEachProtectedCapability(t *testing.T) {
	for capability, props := range executionCapabilities {
		cfg := Config{AskAllowed: []string{"probe"}, ApprovalReversibility: map[string]string{"probe": "reversible"}, ExecutionCapabilities: map[string][]string{"probe": {capability}}}
		if err := cfg.validateAskAllowed(); (err != nil) != props.protected {
			t.Fatalf("%s (protected=%v): err=%v", capability, props.protected, err)
		}
	}
	if validExecutionCapability("network") {
		t.Fatal("an undeclared capability is valid")
	}
}
