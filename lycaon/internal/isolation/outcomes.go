// Package isolation defines the closed outcome vocabulary for agent isolation.
package isolation

import (
	"strings"

	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/policycode"
)

// Outcome binds an agent-public code to its authorization disposition.
type Outcome struct {
	Code        policycode.Code
	Disposition Disposition
}

// Retryable reports whether a corrected invocation may retry.
func (o Outcome) Retryable() bool {
	return o.Disposition == DispositionRetry
}

// PathDenialCause classifies why a preflight refused path or local-network authority.
type PathDenialCause string

const (
	PathDenialNone               PathDenialCause = ""
	PathDenialUserDeclined       PathDenialCause = "user_declined"
	PathDenialPriorUserDeclined  PathDenialCause = "prior_user_declined"
	PathDenialNonHumanRejected   PathDenialCause = "nonhuman_rejected"
	PathDenialApprovalRule       PathDenialCause = "approval_rule"
	PathDenialControlPlanePolicy PathDenialCause = "control_plane_policy"
	PathDenialPathTooLong        PathDenialCause = "path_too_long"
	PathDenialOneUseTempPath     PathDenialCause = "one_use_temp_path"
)

// Outcomes returns every code the effective policy catalog declares in the
// isolation family, with the disposition its category declares.
func Outcomes() []Outcome {
	codes := hintregistry.CodesIn(hintregistry.FamilyIsolation)
	out := make([]Outcome, 0, len(codes))
	for _, code := range codes {
		if outcome, ok := Lookup(code); ok {
			out = append(out, outcome)
		}
	}
	return out
}

// Lookup returns the declared disposition for code.
func Lookup(code string) (Outcome, bool) {
	props := hintregistry.PropertiesOf(code)
	if !props.Has(hintregistry.FamilyIsolation) {
		return Outcome{}, false
	}
	stock, ok := policycode.Resolve(strings.TrimSpace(code))
	if !ok {
		return Outcome{}, false
	}
	return Outcome{Code: stock, Disposition: Disposition(props.IsolationDisposition)}, true
}
