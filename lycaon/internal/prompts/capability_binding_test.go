package prompts

import (
	"strings"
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

// A family with dotted members reserves its name and them. A longer name that
// begins alike belongs to nobody; under any other prefix it is reserved.
func TestReservedPrefixEndsAtTheFamilyName(t *testing.T) {
	for _, prefix := range reservedReaderFactPrefixes {
		joined := strings.HasSuffix(prefix, "_")
		for name, want := range map[string]bool{
			prefix:                 true,
			prefix + "probe":       joined,
			prefix + "_probe":      joined,
			prefix + "_probe.item": joined,
			prefix + ".item":       true,
		} {
			if got := HasReservedReaderFactPrefix(name); got != want {
				t.Errorf("%q is reserved %t, want %t", name, got, want)
			}
		}
	}
}

// For every stock skill, on or off the roster, with an earlier value of either
// kind: its membership fact is true exactly when the skill is on the roster,
// and keys outside the declared family pass through.
func TestSkillMembershipFollowsDeclaredFamily(t *testing.T) {
	vocab, err := BuildReaderFactVocabulary(nil)
	if err != nil {
		t.Fatalf("BuildReaderFactVocabulary: %v", err)
	}
	bindings, err := HostReaderBindings(nil)
	if err != nil {
		t.Fatalf("HostReaderBindings: %v", err)
	}
	for name, norm := range vocab.StockSkillKeys {
		key := agentSkillMembershipPrefix + norm
		for _, onRoster := range []bool{false, true} {
			for _, earlier := range []any{true, false, "text"} {
				data := map[string]any{key: earlier, "occurrence": "kept"}
				if onRoster {
					data["agent_skills"] = []AgentSkillView{{Name: name}}
				}
				if err := publishAgentSkillMembershipVars(bindings, "coordinator", data); err != nil {
					t.Fatalf("publishAgentSkillMembershipVars(%q, roster=%v): %v", name, onRoster, err)
				}
				if data[key] != onRoster {
					t.Fatalf("skill %q roster %v earlier %v: %s = %v", name, onRoster, earlier, key, data[key])
				}
				if data["occurrence"] != "kept" {
					t.Fatalf("occurrence key changed: %v", data["occurrence"])
				}
			}
		}
	}
}
