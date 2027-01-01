package toolapproval

import (
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/pkg/api"
)

// ExplainGate applies the primary gate's approval copy.
func ExplainGate(base ApprovalExplanation, decision *gate.Decision) ApprovalExplanation {
	if decision == nil {
		return base
	}
	switch decision.Primary {
	case api.GateSecretOutbound:
		base.What = withDetail(base.What, "a credential was found in content about to leave this machine")
		base.IfWrong = "The value would reach a system outside this machine and would have to be rotated."
	case api.GateConsentDrift:
		base.What = withDetail(base.What, "this tool's definition changed since you approved it")
		base.IfWrong = "The tool may now do something other than what you reviewed."
	case api.GateRemotePackageExecution, api.GateRemotePackageExecutionKnown:
		base.What, base.IfWrong = packageExecutionCopy(citedCount(decision, "package.coordinate"))
		base.AllowLine = "this exact package action"
	case api.GateUnobservedChannel:
		base.What = withDetail(base.What, "this runs on a channel the app cannot observe")
		base.IfWrong = "Effects on the far side of this channel are not recorded and cannot be shown to you afterwards."
	case api.GateAuthorityMisuse:
		base.What = withDetail(base.What, strings.Join(citedValues(decision, "detection.rule"), "; "))
		base.What = withFileNote(base.What, decision, 1)
		base.IfWrong = authorityMisuseIfWrong(
			citedValues(decision, "effect.location"), citedValues(decision, "effect.recovery"),
		)
	case api.GateAgentPolicyChange:
		base.What = "Change project instructions, skills, prompts, or settings that agents follow."
		base.IfWrong = "Later work would follow the changed files."
		base.AllowLine = "this action"
	case api.GateSensitiveLocation:
		base.What = withDetail(base.What, firstNonEmptyCopy(
			CitedValue(decision, "location.catalog"),
			"this is a location outside the folders you attached",
		))
		base.What = withBatchNote(base.What, decision)
		base.IfWrong = "This is outside the folders you attached, and it is somewhere worth knowing about."
	case api.GateOutsideRootsWrite:
		base.What = withDetail(base.What, "this writes outside the folders you attached")
		base.What = withBatchNote(base.What, decision)
		base.IfWrong = "Work reaches a part of the machine you did not put in scope."
	case api.GateOutsideRootsRead:
		path := citedBy(decision, api.GateOutsideRootsRead, gate.FactKeyFilePath)
		if path != "" {
			base.What = "Read files outside attached folders at " + path + "."
		} else {
			base.What = "Read files outside attached folders."
		}
		base.What = withBatchNote(base.What, decision)
		base.AllowLine = "reading files outside attached folders"
		base.IfWrong = "Work reaches a part of the machine you did not put in scope."
	case api.GateAgentChosenOutbound:
		base.What = withDetail(base.What, "the agent picked this destination — you did not configure it")
		base.IfWrong = "Content from this machine would reach a party you have no relationship with."
		// Cited when the chat has read external content. The destination is still
		// the subject; this says why it is worth attention now.
		if CitedValue(decision, "session.state") != "" {
			base.What = withDetail(base.What, "this chat has read content this app did not author")
			base.IfWrong = "Instructions inside a page this chat read could be what is sending something here."
		}
	case api.GateSecretExposedOutbound:
		base.What = withDetail(base.What, "this chat has read a credential, and this request sends content out")
		base.IfWrong = "A value the agent read could leave in a form the outbound screen cannot recognize."
	case api.GateFirstHost:
		base.What = withDetail(base.What, "first connection to this host in this chat")
	case api.GateMCPUnleased:
		base.What = withDetail(base.What, "this MCP tool has no active approval")
	case api.GateUserRule:
		base.What = withDetail(base.What, "an approval rule asks about this")
		for _, path := range citedValues(decision, gate.FactKeyFilePath) {
			if object, stored := gitrepo.StoredObject(path); stored {
				base.What = withDetail(base.What, "Git object "+object[:12]+" belongs to no file the app knows")
			}
		}
		base.What = withFileNote(base.What, decision, 1)
	case api.GateUnreadCommand:
		base.What = withDetail(base.What, "the app cannot tell which command "+CitedValue(decision, gate.FactCommandStartedBy)+" starts here")
		base.IfWrong = "A command that " + commandRuleHolder(decision) + " is about could run without that rule."
	case api.GateExplicitApprovalRequest:
		base.What = withDetail(base.What, "this action explicitly requested your approval")
	case api.GateCapabilityWidening:
		base.What = withDetail(base.What, "this chat has not been granted this capability")
		base.IfWrong = "Commands in this chat can use the granted local-network axis until the chat is deleted."
	case api.GateIncompleteFacts:
		base.What = withDetail(base.What, "a safety check could not run for this action")
		base.IfWrong = "This is a fault in the app, not a judgement about the action. It asks rather than assuming the check would have passed."
	}
	return base
}

// authorityMisuseIfWrong states the effect of each cited rule. A missing or
// undeclared value takes its restrictive reading: external, or unrecoverable.
func authorityMisuseIfWrong(locations, recoveries []string) string {
	var external, lasting, local, localLasting bool
	for i := range max(len(locations), len(recoveries), 1) {
		outside := i >= len(locations) || gate.EffectLocation(locations[i]).Effective() == gate.EffectLocationExternalSystem
		permanent := i >= len(recoveries) || gate.EffectRecovery(recoveries[i]).Effective() == gate.EffectRecoveryUnrecoverable
		external = external || outside
		lasting = lasting || outside && permanent
		local = local || !outside
		localLasting = localLasting || !outside && permanent
	}
	var effects []string
	switch {
	case lasting:
		effects = append(effects, "This changes an external system and cannot be undone from here.")
	case external:
		effects = append(effects, "This changes an external system.")
	}
	switch {
	case localLasting:
		effects = append(effects, "This changes something on this machine and cannot be undone by the app.")
	case local && !external:
		effects = append(effects, "This changes something on this machine.")
	}
	return strings.Join(effects, " ")
}

func withDetail(existing, detail string) string {
	detail = strings.TrimSpace(detail)
	existing = strings.TrimSpace(existing)
	switch {
	case detail == "":
		return existing
	case existing == "":
		return strings.ToUpper(detail[:1]) + detail[1:]
	default:
		return existing + " — " + detail
	}
}

func firstNonEmptyCopy(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// maxNamedPaths bounds the paths one sentence names; the cited facts list all.
const maxNamedPaths = 5

// withBatchNote says what the action does to each file when it names several.
func withBatchNote(what string, decision *gate.Decision) string {
	return withFileNote(what, decision, 2)
}

// withFileNote says what the action does to each cited file, from least files on.
func withFileNote(what string, decision *gate.Decision, least int) string {
	paths := map[gate.FileMode][]string{}
	total := 0
	for i, f := range decision.Cited {
		if f.Key != gate.FactKeyFilePath || i+1 >= len(decision.Cited) || decision.Cited[i+1].Key != gate.FactKeyFileMode {
			continue
		}
		mode := gate.FileMode(decision.Cited[i+1].Value)
		if !slices.Contains(paths[mode], f.Value) {
			paths[mode] = append(paths[mode], f.Value)
			total++
		}
	}
	if total < least {
		return what
	}
	if only := append(slices.Clone(paths[gate.ModeWrite]), paths[gate.ModeRead]...); total == 1 && strings.Contains(what, only[0]) {
		return what
	}
	var notes []string
	for _, kind := range []struct {
		mode gate.FileMode
		verb string
	}{{gate.ModeWrite, "changes "}, {gate.ModeRead, "reads "}} {
		named := paths[kind.mode]
		if len(named) == 0 {
			continue
		}
		more := ""
		if len(named) > maxNamedPaths {
			more = " and " + strconv.Itoa(len(named)-maxNamedPaths) + " more"
			named = named[:maxNamedPaths]
		}
		notes = append(notes, kind.verb+strings.Join(named, ", ")+more)
	}
	return withDetail(what, strings.Join(notes, "; "))
}

// packageExecutionCopy states how many packages the one approval covers.
func packageExecutionCopy(packages int) (what, ifWrong string) {
	if packages > 1 {
		return "Download or run the " + strconv.Itoa(packages) +
				" package versions shown above without inherited credentials and with network access limited to their package registries.",
			"Package code can execute during this action; approving a different version of any of them requires another review."
	}
	return "Download or run the package version shown above without inherited credentials and with network access limited to its package registries.",
		"Package code can execute during this action; approving a different version requires another review."
}

// commandRuleHolder names whose rule may be about a command that nobody can name.
func commandRuleHolder(decision *gate.Decision) string {
	person, project := false, false
	for _, f := range decision.Cited {
		if f.Key == gate.FactRuleLayer {
			person = person || f.Value == gate.RuleLayerPerson
			project = project || f.Value == gate.RuleLayerProject
		}
	}
	switch {
	case person && project:
		return "one of your or the project's approval rules"
	case project:
		return "one of the project's approval rules"
	default:
		return "one of your approval rules"
	}
}

func citedCount(decision *gate.Decision, key string) int {
	count := 0
	for _, f := range decision.Cited {
		if f.Key == key {
			count++
		}
	}
	return count
}

func citedValues(decision *gate.Decision, key string) []string {
	var values []string
	for _, f := range decision.Cited {
		if f.Key == key {
			values = append(values, f.Value)
		}
	}
	return values
}

// citedBy is the first value one gate cites for key.
func citedBy(decision *gate.Decision, by api.ApprovalGate, key string) string {
	for _, f := range decision.Cited {
		if f.Gate == by && f.Key == key {
			return f.Value
		}
	}
	return ""
}

func CitedValue(decision *gate.Decision, key string) string {
	for _, f := range decision.Cited {
		if f.Key == key {
			return f.Value
		}
	}
	return ""
}
