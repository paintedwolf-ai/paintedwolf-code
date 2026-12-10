package prompts

import (
	"testing"
)

// For every declared capability binding prefix and an unprefixed control: a
// stock template may bind the name exactly when no declared prefix covers it.
func TestCapabilityBindingFollowsDeclaredPrefixes(t *testing.T) {
	if len(capabilityBindingPrefixes) == 0 {
		t.Fatal("no capability binding prefixes declared")
	}
	names := map[string]bool{"probe_value": false}
	for _, prefix := range capabilityBindingPrefixes {
		names[prefix+"probe_value"] = true
	}
	for name, refused := range names {
		if IsDeclaredOrReservedReaderFact(name) {
			continue
		}
		_, err := checkSetBindings("probe", "stock", "{% set "+name+" = 1 %}{{ "+name+" }}", ReaderFactVocabulary{}, true)
		if refused != (err != nil) {
			t.Fatalf("binding %q: err = %v, want refused %v", name, err, refused)
		}
	}
}

// For every stock skill, on or off the roster, with an earlier value of either
// kind: its membership fact is true exactly when the skill is on the roster,
// and keys outside the declared family pass through.
func TestSkillMembershipFollowsDeclaredFamily(t *testing.T) {
	for name, key := range stockSkillMembershipKeys() {
		for _, onRoster := range []bool{false, true} {
			for _, earlier := range []any{true, false, "text"} {
				data := map[string]any{key: earlier, "occurrence": "kept"}
				if onRoster {
					data["agent_skills"] = []AgentSkillView{{Name: name}}
				}
				out := withAgentSkillMembershipVars(data)
				if out[key] != onRoster {
					t.Fatalf("skill %q roster %v earlier %v: %s = %v", name, onRoster, earlier, key, out[key])
				}
				if out["occurrence"] != "kept" {
					t.Fatalf("occurrence key changed: %v", out["occurrence"])
				}
			}
		}
	}
}
