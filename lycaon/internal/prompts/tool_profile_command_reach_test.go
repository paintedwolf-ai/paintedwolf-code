package prompts_test

import "testing"

func TestToolProfileCapabilityVarsFollowCommandReach(t *testing.T) {
	t.Parallel()
	// Read-only command leg: command is reachable, mutating
	// forms and replace-routine mutation commands not.
	readonly := loadProfileCapabilityVars(t, "explore_readonly")
	if readonly["profile_has_command"] != true {
		t.Errorf("explore_readonly profile_has_command = %v, want true", readonly["profile_has_command"])
	}
	if readonly["profile_command_mutation"] != false {
		t.Errorf("explore_readonly profile_command_mutation = %v, want false", readonly["profile_command_mutation"])
	}
	implement := loadProfileCapabilityVars(t, "implement")
	if implement["profile_command_mutation"] != true {
		t.Errorf("implement profile_command_mutation = %v, want true", implement["profile_command_mutation"])
	}
}
