package sandbox

import (
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// OverlayTranslationReason classifies why a released selector could not be
// translated into typed record-write permission successor operations at load.
type OverlayTranslationReason string

const (
	OverlayErrMissingSuccessor   OverlayTranslationReason = "missing_permission_successor"
	OverlayErrAmbiguousSuccessor OverlayTranslationReason = "ambiguous_permission_successor"
	OverlayErrUnknownSelector    OverlayTranslationReason = "unknown_selector"
)

// OverlayTranslationError is a typed diagnostic returned at load when a
// released selector matches a tool with a missing or ambiguous permission
// successor mapping, or names an unknown tool selector.
type OverlayTranslationError struct {
	Selector    string
	MatchedTool string
	Reason      OverlayTranslationReason
	Detail      string
}

func (e *OverlayTranslationError) Error() string {
	if e.MatchedTool != "" && e.Detail != "" {
		return fmt.Sprintf("deny_tools selector %q (matched %q): %s: %s", e.Selector, e.MatchedTool, e.Reason, e.Detail)
	}
	if e.Detail != "" {
		return fmt.Sprintf("deny_tools selector %q: %s: %s", e.Selector, e.Reason, e.Detail)
	}
	return fmt.Sprintf("deny_tools selector %q: %s", e.Selector, e.Reason)
}

// TranslateReleasedSelectors expands each released selector (including globs
// such as handoff_* and state_*) strictly against the frozen v1.0.2 tool
// inventory using matchToolPattern, then maps each match through the single
// authoritative catalog-closed mapping from ResolveReleasedToolOperations.
// Neither newly added live contracts nor future retirements expand the frozen
// wildcard set. Current live denials remain separate and are preserved.
func TranslateReleasedSelectors(
	selectors []string,
	inventory []string,
	relations []recordrelations.Relation,
	retiredLookup func(string) (toolcontract.Retirement, bool),
) ([]string, error) {
	if len(selectors) == 0 {
		return nil, nil
	}
	if len(inventory) == 0 {
		inventory = toolcontract.ReleasedV102ToolInventory()
	}
	if relations == nil {
		relations = recordrelations.All()
	}
	if retiredLookup == nil {
		retiredLookup = toolcontract.Retired
	}
	_, toolToOps, err := recordrelations.ResolveReleasedToolOperations(relations, inventory, retiredLookup)
	if err != nil {
		return nil, &OverlayTranslationError{
			Reason: OverlayErrAmbiguousSuccessor,
			Detail: err.Error(),
		}
	}

	seen := map[string]bool{}
	var out []string
	addOp := func(op string) {
		op = strings.TrimSpace(op)
		if op != "" && !seen[op] {
			seen[op] = true
			out = append(out, op)
		}
	}

	for _, rawSel := range selectors {
		sel := strings.TrimSpace(rawSel)
		if sel == "" {
			continue
		}
		// MCP dynamic prefix denials are preserved as live tool denials.
		if strings.HasPrefix(sel, "mcp_") {
			continue
		}

		// Expand selector strictly against the frozen released inventory.
		var matches []string
		for _, toolName := range inventory {
			if matchToolPattern(sel, toolName) {
				matches = append(matches, toolName)
			}
		}
		if len(matches) == 0 {
			if !strings.Contains(sel, "*") {
				// Current live tool outside v1.0.2: keep separate as a live denial.
				if _, ok := toolcontract.Lookup(sel); ok {
					continue
				}
				return nil, &OverlayTranslationError{
					Selector: sel,
					Reason:   OverlayErrUnknownSelector,
					Detail:   "selector matches no frozen v1.0.2 released tool or current live tool contract",
				}
			}
			return nil, &OverlayTranslationError{
				Selector: sel,
				Reason:   OverlayErrUnknownSelector,
				Detail:   "wildcard selector matches no tool in the frozen v1.0.2 released inventory",
			}
		}

		for _, matched := range matches {
			if ops := toolToOps[matched]; len(ops) > 0 {
				for _, op := range ops {
					addOp(op)
				}
				continue
			}
			ret, retired := retiredLookup(matched)
			if !retired || ret.ContentContract != "" {
				continue
			}
			if len(ret.Successors) == 0 {
				return nil, &OverlayTranslationError{
					Selector:    sel,
					MatchedTool: matched,
					Reason:      OverlayErrMissingSuccessor,
					Detail:      "retired tool declares neither successors nor typed permission_operations",
				}
			}
			for _, succ := range ret.Successors {
				if succ == "command" {
					if _, isCmdForm := toolcontract.RetiredCommandForms(matched); isCmdForm {
						continue
					}
					return nil, &OverlayTranslationError{
						Selector:    sel,
						MatchedTool: matched,
						Reason:      OverlayErrMissingSuccessor,
						Detail:      "public successor \"command\" alone conveys no record-write permission mapping; declare typed permission_operations",
					}
				}
				if _, isLive := toolcontract.Lookup(succ); isLive {
					continue
				}
				return nil, &OverlayTranslationError{
					Selector:    sel,
					MatchedTool: matched,
					Reason:      OverlayErrMissingSuccessor,
					Detail:      fmt.Sprintf("successor %q has no validated catalog operation or live tool contract", succ),
				}
			}
		}
	}
	sort.Strings(out)
	return out, nil
}
