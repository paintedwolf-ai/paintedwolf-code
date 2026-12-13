package rejectinventory

import (
	"fmt"
	"reflect"
	"runtime"
	"slices"

	"github.com/lycaon/lycaon/internal/approvaloutcome"
	"github.com/lycaon/lycaon/internal/isolation"
)

// Witness records one observed refusal: the typed decision that denied the
// call, the inputs it was decided on, and the receipt the call settled with.
type Witness struct {
	Sources   []Source `json:",omitempty"`
	Tool      string
	Recipient string
	State     string
	// Decision is the producer identity of the typed admission decision.
	Decision     string
	Inputs       map[string]any
	Code         string
	FailureClass string
	Disposition  string
	Status       string
	Invoked      bool
}

// DecisionIdentity returns the producer identity the inventory gives a
// package-level decision function.
func DecisionIdentity(fn any) string {
	return runtime.FuncForPC(reflect.ValueOf(fn).Pointer()).Name()
}

// MethodIdentity returns the producer identity the inventory gives a method
// on recv's Go type, matching go/types.Func.FullName().
func MethodIdentity(recv any, method string) string {
	t := reflect.TypeOf(recv)
	if t.Kind() == reflect.Pointer {
		elem := t.Elem()
		return fmt.Sprintf("(*%s.%s).%s", elem.PkgPath(), elem.Name(), method)
	}
	return fmt.Sprintf("(%s.%s).%s", t.PkgPath(), t.Name(), method)
}

// Finding is one authority site no witness covers.
type Finding struct {
	Site   Site
	Detail string
}

func (f Finding) String() string {
	if f.Site.Func == "" {
		return f.Detail
	}
	return fmt.Sprintf("%s in %s via %s %v: %s", f.Site.Location(), f.Site.Func, f.Site.Target, f.Site.Codes, f.Detail)
}

// UnwitnessedDecisions attributes each observed refusal to its typed emission.
// A code and producer suffice only when exactly one source emits that pair.
func UnwitnessedDecisions(inv Inventory, witnesses []Witness) []Finding {
	var out []Finding
	covered := make([]bool, len(inv.Sites))
	for _, w := range witnesses {
		var candidates []int
		knownCode := false
		for i, site := range inv.Sites {
			if !site.Authority || !slices.Contains(site.Codes, w.Code) {
				continue
			}
			knownCode = true
			if site.hasDecision(w.Decision) {
				candidates = append(candidates, i)
			}
		}
		// A later human approval decline can appear beside admission observations.
		// Admit it only by its typed disposition or declared approval-outcome code
		// when it claims no source and its code is outside this inventory.
		if !knownCode && isOutOfScopeHumanDecline(w) {
			continue
		}
		if len(w.Sources) == 0 {
			if len(candidates) == 1 {
				covered[candidates[0]] = true
			} else if !knownCode && w.Decision == "" {
				out = append(out, Finding{Detail: fmt.Sprintf("%s: unexpected unidentified authority observation %q", w.State, w.Code)})
			} else {
				out = append(out, Finding{Detail: fmt.Sprintf("%s: %s from %s resolves to %d emissions; declare the executing source",
					w.State, w.Code, w.Decision, len(candidates))})
			}
			continue
		}
		for _, source := range w.Sources {
			var matched []int
			for _, i := range candidates {
				if source.identifies(inv.Sites[i]) {
					matched = append(matched, i)
				}
			}
			if len(matched) == 1 {
				covered[matched[0]] = true
				continue
			}
			out = append(out, Finding{Detail: fmt.Sprintf("%s via %s (branch %q): %s from %s resolves to %d sites",
				source.Function, source.Target, source.Branch, w.Code, w.Decision, len(matched))})
		}
	}
	for i, site := range inv.Sites {
		if site.Authority && !covered[i] {
			out = append(out, Finding{Site: site, Detail: "no witness uniquely resolves this emission: " + describeRoutes(site)})
		}
	}
	return out
}

// IsApprovalOutcomeCode reports whether code is one of the declared
// approval-outcome codes (denied, expired, or canceled).
func IsApprovalOutcomeCode(code string) bool {
	return code == approvaloutcome.CodeApprovalDenied ||
		code == approvaloutcome.CodeApprovalExpired ||
		code == approvaloutcome.CodeApprovalCanceled
}

func isOutOfScopeHumanDecline(w Witness) bool {
	if w.Decision != "" || len(w.Sources) != 0 {
		return false
	}
	return isolation.Disposition(w.Disposition) == isolation.DispositionHumanDecision ||
		IsApprovalOutcomeCode(w.Code)
}

func (site Site) hasDecision(decision string) bool {
	for _, route := range site.Decisions {
		if slices.Contains(route.Producers(), decision) {
			return true
		}
	}
	return false
}

func describeRoutes(site Site) string {
	var out string
	for i, route := range site.Decisions {
		if i > 0 {
			out += "; "
		}
		out += fmt.Sprintf("route %s:%d inputs %v", route.Rel, route.Line, route.Producers())
	}
	return out
}

// Source identifies an emission by its typed enclosing function and the
// function called or carrier constructed there. Branch selects a lexical arm
// when the same function emits the same code through the same target.
type Source struct {
	Function string
	Target   string
	Branch   string `json:",omitempty"`
}

func (src Source) identifies(site Site) bool {
	return site.Func == src.Function && site.Target == src.Target && (src.Branch == "" || slices.Contains(site.Branches, src.Branch))
}
