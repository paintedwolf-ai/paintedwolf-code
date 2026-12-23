package prompts_test

import "testing"

func TestToolProfileCapabilityVarsFollowCommandReach(t *testing.T) {
	t.Parallel()
	// Read-only command leg: command is reachable, mutating commands are not.
	readonly := loadProfileCapabilityVars(t, "explore_readonly")
	if readonly["profile_has_command"] != true {
		t.Errorf("explore_readonly profile_has_command = %v, want true", readonly["profile_has_command"])
	}
	if readonly["profile_command_mutation"] != false {
		t.Errorf("explore_readonly profile_command_mutation = %v, want false", readonly["profile_command_mutation"])
	}
	if _, exists := readonly["profile_has_code_rewrite"]; exists {
		t.Errorf("retired profile_has_code_rewrite unexpectedly present on explore_readonly")
	}
	// Mutating command leg: profile_command_mutation is true and retired profile_has_code_rewrite is absent.
	implement := loadProfileCapabilityVars(t, "implement")
	if implement["profile_command_mutation"] != true {
		t.Errorf("implement profile_command_mutation = %v, want true", implement["profile_command_mutation"])
	}
	if _, exists := implement["profile_has_code_rewrite"]; exists {
		t.Errorf("retired profile_has_code_rewrite unexpectedly present on implement")
	}
}
