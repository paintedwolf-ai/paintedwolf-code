package promptrender

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// checkCoordinatingReadOnlyInvariant enforces systemic invariant I14:
//  1. In every state where CoordinatorState.CoordinatingReadOnly() holds, no
//     rendered coordinator prompt, kick, inject or rejection names a
//     file-mutating or executing call as available.
//  2. In every state where CoordinatorState.DirectWorkReturns is false, no
//     render carries the return clause (verified by reading the gating
//     template variable direct_work_returns from the render inputs).
func checkCoordinatingReadOnlyInvariant(r *invariants.Run) {
	sum := cartesianSummary(r)
	for _, v := range sum.CoordinatingReadOnlyViolations {
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s", v)
	}
}

// checkCoordinatingReadOnlyRender verifies I14 part 1 for one coordinator
// render using the typed reach and claim results (extended with the state's
// resolved CommandEffects) and the shared mutationMention matcher from family.go.
func checkCoordinatingReadOnlyRender(
	label, text string,
	st hoststate.CoordinatorState,
	auth hoststate.TurnAuthority,
	claimViols []string,
) []string {
	if !st.CoordinatingReadOnly() {
		return nil
	}
	var out []string
	if auth.Reader.Valid() {
		if auth.Reader.Effects() != st.CommandEffects {
			out = append(out, fmt.Sprintf("%s: reader effects %v disagree with state CommandEffects %v", label, auth.Reader.Effects(), st.CommandEffects))
		}
		if auth.Reader.Held()[toolcontract.ReachCommandMutation] {
			out = append(out, fmt.Sprintf("%s: reader holds command_mutation in a CoordinatingReadOnly state", label))
		}
		if execEff, err := toolcontract.NewCommandEffects(toolcontract.CommandExternalExec); err == nil && !st.CommandEffects.Allows(execEff) {
			if auth.Reader.Held()[toolcontract.ReachCommandExternalExec] {
				out = append(out, fmt.Sprintf("%s: reader holds command_external_exec when CommandEffects excludes external_exec", label))
			}
		}
	}
	out = append(out, claimViols...)
	if msg := mutationMentionViolation(label, text); msg != "" {
		out = append(out, msg)
	}
	return out
}

// checkCoordinatingReadOnlyCellRender verifies I14 part 1 for one OAR rejection
// or advisory rendered against a CoordinatingReadOnly coordinator AuthCell.
func checkCoordinatingReadOnlyCellRender(
	label, text string,
	cell oarproducers.AuthCell,
	claimViols []string,
) []string {
	if !cell.CoordinatingReadOnly {
		return nil
	}
	var out []string
	if cell.Auth.Reader.Valid() && cell.Auth.Reader.Held()[toolcontract.ReachCommandMutation] {
		out = append(out, fmt.Sprintf("%s: cell reader holds command_mutation in a CoordinatingReadOnly state", label))
	}
	out = append(out, claimViols...)
	if msg := mutationMentionViolation(label, text); msg != "" {
		out = append(out, msg)
	}
	return out
}

// mutationMentionViolation reuses family.go's mutationMention matcher so
// coordinator coordinating-read-only renders follow the same check personas use.
func mutationMentionViolation(label, text string) string {
	loc := mutationMention.FindStringIndex(text)
	if loc == nil {
		return ""
	}
	line := 1 + strings.Count(text[:loc[0]], "\n")
	shown, _, _ := strings.Cut(text[loc[0]:], "\n")
	return fmt.Sprintf("%s names a mutating command at line %d: %q", label, line, shown)
}

// checkDirectWorkReturnsInput verifies I14 part 2 by reading the gating
// direct_work_returns variable directly from the render inputs.
func checkDirectWorkReturnsInput(directWorkReturns bool, label string, vars map[string]any) string {
	if directWorkReturns || vars == nil {
		return ""
	}
	if v, ok := vars["direct_work_returns"].(bool); ok && v {
		return fmt.Sprintf("%s sets direct_work_returns=true in a state where DirectWorkReturns is false", label)
	}
	return ""
}

// coordinatingROAuthKey partitions claim-cache keys by CoordinatingReadOnly so
// a non-coordinating-read-only render sharing the same authority digest cannot
// shadow a coordinating-read-only I14 check.
func coordinatingROAuthKey(base string, cro bool) string {
	if cro {
		return base + "|cro=1"
	}
	return base
}
