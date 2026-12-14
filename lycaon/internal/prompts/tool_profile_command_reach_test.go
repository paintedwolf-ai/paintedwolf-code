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
	for _, key := range []string{"profile_has_code_rewrite", "profile_command_mutation"} {
		if readonly[key] != false {
			t.Errorf("explore_readonly %s = %v, want false", key, readonly[key])
		}
	}
	// Mutating command leg with the form tools held: code-rewrite reachable.
	implement := loadProfileCapabilityVars(t, "implement")
	for _, key := range []string{"profile_has_code_rewrite", "profile_command_mutation"} {
		if implement[key] != true {
			t.Errorf("implement %s = %v, want true", key, implement[key])
		}
	}
}
