package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
)

const hintDir = platformPack + "policy/"

func TestPolicyCodeInputs(t *testing.T) {
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair("prompt-hint-codes-registered", platformPack+"agents/prompts/example.md", 2, "UNKNOWN", "Hint\nCode: UNKNOWN", "Hint\nCode: ALERT", map[string]string{hintDir + "ALERT.yaml": "message: Retry"}),
		catalogPair("policy-codes-say-what-happened", hintDir+"ALERT.yaml", 1, "ALERT", "effect: block", "message: Retry", nil),
	})
}

func TestPostureInputs(t *testing.T) {
	const file = hostConfig + "posture-rules/build.yaml"
	const when = "rules:\n  - id: check\n    when: "
	const deny = "rules:\n  - id: check\n    then: {deny: {code: "
	const agent = "agents:\n  - {id: probe"
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair("posture-rule-deny-codes-registered-or-namespaced", file, 2, "check", deny+"UNKNOWN}}", deny+"ALERT}}", map[string]string{hintDir + "ALERT.yaml": "message: Retry"}),
		catalogPair("rule-yaml-when-keys-are-implemented", file, 2, "check", when+"{}", when+"{posture_is: build}", map[string]string{
			"lycaon/internal/rules/config.go": "package rules\nfunc RegisterRuleConditions() {}\n",
		}),
		catalogPair("rule-canonical-when-matches-the-when-keys", file, 2, "check", when+"{unknown: true}", when+"{posture_is: build}", map[string]string{
			"lycaon/internal/rules/config.go":  "package rules\nfunc CanonicalWhenLeaves() {}\n",
			"lycaon/internal/boolexpr/expr.go": "package boolexpr\nfunc ValidateWhitelist() {}\n",
		}),
		catalogPair("workflow-agents-declare-a-tools-policy", platformPack+"workflows/build/workflow.yaml", 2, "probe", agent+"}", agent+", tools: native}", nil),
	})
}
