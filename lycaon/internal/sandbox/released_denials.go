package sandbox

import (
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ReleasedDenialReason classifies why a released selector could not be
// translated into typed record-write permission successor operations at load.
type ReleasedDenialReason string

const (
	DenialMissingSuccessor   ReleasedDenialReason = "missing_permission_successor"
	DenialAmbiguousSuccessor ReleasedDenialReason = "ambiguous_permission_successor"
	DenialUnknownSelector    ReleasedDenialReason = "unknown_selector"
)

// ReleasedDenialError is a typed diagnostic returned at load when a
// released selector matches a tool with a missing or ambiguous permission
// successor mapping, or names an unknown tool selector.
type ReleasedDenialError struct {
	Selector    string
	MatchedTool string
	Reason      ReleasedDenialReason
	Detail      string
}

func (e *ReleasedDenialError) Error() string {
	if e.MatchedTool != "" && e.Detail != "" {
		return fmt.Sprintf("deny_tools selector %q (matched %q): %s: %s", e.Selector, e.MatchedTool, e.Reason, e.Detail)
	}
	if e.Detail != "" {
		return fmt.Sprintf("deny_tools selector %q: %s: %s", e.Selector, e.Reason, e.Detail)
	}
	return fmt.Sprintf("deny_tools selector %q: %s", e.Selector, e.Reason)
}

// TranslateReleasedSelectors returns the record operations that stand for the
// v1.0.2 tools the selectors match. A glob matches the tools of that release
// only, so later tools never widen it.
//
// unknown lists the selectors that name no released tool, no current tool and
// no command. They deny nothing, so whoever wrote one has to be told.
func TranslateReleasedSelectors(
	selectors []string,
	inventory []string,
	relations []recordrelations.Relation,
	retiredLookup func(string) (toolcontract.Retirement, bool),
) (operations, unknown []string, err error) {
	if len(selectors) == 0 {
		return nil, nil, nil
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
	toolToOps, err := recordrelations.ResolveReleasedToolOperations(relations, inventory, retiredLookup)
	if err != nil {
		return nil, nil, &ReleasedDenialError{
			Reason: DenialAmbiguousSuccessor,
			Detail: err.Error(),
		}
	}

	seen := map[string]bool{}
	addOp := func(op string) {
		op = strings.TrimSpace(op)
		if op != "" && !seen[op] {
			seen[op] = true
			operations = append(operations, op)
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
			// A live tool outside v1.0.2 or a command stays a live denial.
			if _, ok := toolcontract.Lookup(sel); !ok && !toolcontract.IsCatalogCommand(sel) {
				unknown = append(unknown, sel)
			}
			continue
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
				return nil, nil, &ReleasedDenialError{
					Selector:    sel,
					MatchedTool: matched,
					Reason:      DenialMissingSuccessor,
					Detail:      "retired tool declares neither successors nor typed permission_operations",
				}
			}
			for _, succ := range ret.Successors {
				if succ == "command" {
					if _, isCmdForm := toolcontract.RetiredCommandForms(matched); isCmdForm {
						continue
					}
					return nil, nil, &ReleasedDenialError{
						Selector:    sel,
						MatchedTool: matched,
						Reason:      DenialMissingSuccessor,
						Detail:      "public successor \"command\" alone conveys no record-write permission mapping; declare typed permission_operations",
					}
				}
				if _, isLive := toolcontract.Lookup(succ); isLive {
					continue
				}
				return nil, nil, &ReleasedDenialError{
					Selector:    sel,
					MatchedTool: matched,
					Reason:      DenialMissingSuccessor,
					Detail:      fmt.Sprintf("successor %q has no validated catalog operation or live tool contract", succ),
				}
			}
		}
	}
	sort.Strings(operations)
	return operations, unknown, nil
}

func unknownDenial(selector string) error {
	return &ReleasedDenialError{
		Selector: selector,
		Reason:   DenialUnknownSelector,
		Detail:   "selector names no tool of v1.0.2, no current tool and no command",
	}
}
