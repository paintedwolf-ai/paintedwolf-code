package promptrender

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// checkCoordinatingReadOnlyRender reports a render that offers a mutating call
// in a state that may only coordinate.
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

// checkCoordinatingReadOnlyCellRender is the same check for a rejection or an
// advisory.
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

func mutationMentionViolation(label, text string) string {
	loc := mutationMention.FindStringIndex(text)
	if loc == nil {
		return ""
	}
	line := 1 + strings.Count(text[:loc[0]], "\n")
	shown, _, _ := strings.Cut(text[loc[0]:], "\n")
	return fmt.Sprintf("%s names a mutating command at line %d: %q", label, line, shown)
}

// checkDirectWorkReturnsInput reads the variable that gates the return clause,
// so the clause's wording may change.
func checkDirectWorkReturnsInput(directWorkReturns bool, label string, vars map[string]any) string {
	if directWorkReturns || vars == nil {
		return ""
	}
	if v, ok := vars["direct_work_returns"].(bool); ok && v {
		return fmt.Sprintf("%s sets direct_work_returns=true in a state where DirectWorkReturns is false", label)
	}
	return ""
}

// checkEditGrant reports a prompt whose word on project edits differs from what
// the host admits. It reads the facts behind the sentences, so their wording may
// change.
func checkEditGrant(label string, st hoststate.CoordinatorState, offered []string, vars map[string]any) []string {
	edit, _ := vars["card_may_edit"].(bool)
	limited, _ := vars["write_scope_set"].(bool)
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	if err != nil {
		return []string{fmt.Sprintf("%s: %v", label, err)}
	}
	changes := slices.Contains(offered, toolcontract.ToolRestoreVersion) ||
		slices.Contains(offered, toolcontract.ToolCommand) && st.CommandEffects.Allows(mutation)
	if admitted := changes && !limited; edit != admitted {
		return []string{fmt.Sprintf("%s: the prompt says edits=%t where the host admits project edits=%t", label, edit, admitted)}
	}
	if limited && toolcontract.SurfaceAdmitsProductWrites(st.TurnProfile.SurfaceID) {
		return []string{fmt.Sprintf("%s: the prompt limits the write scope where the surface admits every project path", label)}
	}
	return nil
}

// coordinatingROAuthKey partitions claim-cache keys by CoordinatingReadOnly so
// a non-coordinating-read-only render sharing the same authority digest cannot
// shadow a coordinating-read-only check.
func coordinatingROAuthKey(base string, cro bool) string {
	if cro {
		return base + "|cro=1"
	}
	return base
}
