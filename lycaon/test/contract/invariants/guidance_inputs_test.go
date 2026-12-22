package invariants_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
)

const (
	hintDir     = platformPack + "policy/"
	kickSource  = "lycaon/internal/coordinator/kick/kick.go"
	kickDecl    = "package kick\ntype KickEngine struct{}\nfunc (*KickEngine) QueuePendingText() {}\n"
	hintChannel = "x-paintedwolf-emit: "
	hintRetry   = "x-paintedwolf-evidence: {in_session_retry: true}"
)

// Keep the names fixed while changing one declared channel, or remove
// one production reference when the rule only requires emission.
func channelPair(name, channel string, needGo bool, codes ...string) inputPair {
	files := map[string]string{}
	source := kickDecl
	for _, code := range codes {
		files[hintDir+code+".yaml"] = hintChannel + channel
		source += "var _ = " + strconv.Quote(code) + "\n"
	}
	code := codes[0]
	file := hintDir + code + ".yaml"
	if channel == "" {
		pair := catalogPair(name, file, 1, code, "", "", files)
		pair.input = kickSource
		pair.invalid = strings.Replace(source, strconv.Quote(code), strconv.Quote("UNKNOWN"), 1)
		pair.valid = source
		return pair
	}
	if needGo {
		files[kickSource] = source
	}
	return catalogPair(name, file, 1, code, hintChannel+"banner", hintChannel+channel, files)
}

func TestGuidanceInputs(t *testing.T) {
	worker := append([]string{"WORKER_SUMMARY_NO_ARTIFACT", "WORKER_SUMMARY_TOO_LONG", "WORKER_TURN_NO_PROSE"}, catalogload.WorkerGroundingCodes...)
	retries := map[string]string{}
	for _, code := range catalogload.SynthesisGroundingCodes {
		retries[hintDir+code+".yaml"] = hintRetry
	}
	feedback := map[string]string{}
	for _, code := range []string{"WORKFLOW_GATE_BLOCKED", "WORKFLOW_ADVANCE_INACTIVE", "WORKFLOW_ADVANCE_NOT_COORDINATOR_MODE",
		"WORKFLOW_TRANSITION_INACTIVE", "WORKFLOW_TRANSITION_UNKNOWN", "WORKFLOW_TRANSITION_ACTOR_DENIED",
		"WORKFLOW_TRANSITION_NOT_ARMED", "WORKFLOW_DELEGATION_NOT_READY", "DOOM_LOOP_REPEAT", "DOOM_LOOP_REPEAT_WARN"} {
		feedback[hintDir+code+".yaml"] = "message: Retry"
	}
	banner := catalogPair("banner-hint-codes-have-production-reference", hintDir+"ALERT.yaml", 1, "ALERT", "", "", map[string]string{
		hintDir + "ALERT.yaml":           hintChannel + "banner",
		"lycaon/internal/guidance/go.go": "package guidance\nconst EmitBanner = \"banner\"\n",
	})
	banner.input, banner.invalid, banner.valid = kickSource, kickDecl, kickDecl+"var _ = \"ALERT\"\n"
	checkInputs(t, catalogload.Family, []inputPair{
		channelPair("ambient-grounding-codes-emit-on-their-guard", "guard:ambient_grounding", true, catalogload.AmbientGroundingCodes...),
		channelPair("coordinator-batch-guard-codes-emit-on-their-guard", "guard:coordinator", true, guard.CoordinatorBatchAlreadyClosedCode, guard.CoordinatorBatchWrongPhaseCode),
		channelPair("investigate-guard-codes-emit-on-their-guard", "guard:coordinator_investigate", true, catalogload.InvestigateGroundingCodes...),
		channelPair("synthesis-guard-codes-emit-on-their-guard", "guard:coordinator_synthesis", true, catalogload.SynthesisGroundingCodes...),
		channelPair("worker-summary-guard-codes-have-emission-sites", "", true, worker...),
		channelPair("worker-grounding-codes-emit-on-the-worker-summary-guard", "guard:worker_summary", false, catalogload.WorkerGroundingCodes...),
		channelPair("host-turn-requires-wait-code-emits-on-the-coordinator-guard", "guard:coordinator", true, guard.CoordinatorHostTurnRequiresWaitCode),
		channelPair("tool-envelope-hint-codes-have-production-emission", "", true, "SCAN_LIST_EMPTY", "REPO_MAP_EMPTY", "TOOL_SURVEY_BYTE_CLAMPED"),
		channelPair("doom-loop-hint-codes-emit-on-their-guard", "guard:doom_loop", false, "DOOM_LOOP_REPEAT", "DOOM_LOOP_REPEAT_WARN"),
		catalogPair("synthesis-grounding-retry-policy", hintDir+guidance.SynthCitationsRequiredCode+".yaml", 1, guidance.SynthCitationsRequiredCode, hintRetry, "{}", retries),
		banner,
		catalogPair("prompt-hint-codes-registered", platformPack+"agents/prompts/example.md", 2, "UNKNOWN", "Hint\nCode: UNKNOWN", "Hint\nCode: ALERT", map[string]string{hintDir + "ALERT.yaml": "message: Retry"}),
		catalogPair("workflow-feedback-deny-codes-registered", hintDir+"WORKFLOW_GATE_BLOCKED.yaml", 1, "WORKFLOW_GATE_BLOCKED", "{}", "message: Retry", feedback),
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
