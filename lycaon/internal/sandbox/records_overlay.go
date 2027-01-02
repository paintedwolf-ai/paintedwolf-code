package sandbox

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// OverlayTranslationReason classifies why a released selector could not be
// translated into typed record-write permission successor operations at load.
type OverlayTranslationReason string

const (
	OverlayErrMissingSuccessor   OverlayTranslationReason = "missing_permission_successor"
	OverlayErrAmbiguousSuccessor OverlayTranslationReason = "ambiguous_permission_successor"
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

var releasedToolOperations = sync.OnceValues(func() (map[string][]string, error) {
	return releasedPermissions(recordrelations.All(), nil, nil)
})

// releasedPermissions maps each released tool to the operations that a grant or
// a denial of it means. The released tool that started a worker also continued
// one. A rule about it does not hold for every instruction, so the catalog does
// not name it there.
func releasedPermissions(
	relations []recordrelations.Relation,
	inventory []string,
	retiredLookup func(string) (toolcontract.Retirement, bool),
) (map[string][]string, error) {
	byTool, err := recordrelations.ResolveReleasedToolOperations(relations, inventory, retiredLookup)
	if err != nil {
		return nil, err
	}
	for tool, operations := range byTool {
		if slices.Contains(operations, startWorker) {
			byTool[tool] = append(operations, continueWorker)
		}
	}
	return byTool, nil
}

const (
	startWorker    = "workers.insert"
	continueWorker = "instructions.insert"
)

// ReleasedOperations returns the record operations that stand for the released
// tools a selector names, sorted.
func ReleasedOperations(selector string) ([]string, error) {
	byTool, err := releasedToolOperations()
	if err != nil {
		return nil, err
	}
	var out []string
	for tool, operations := range byTool {
		if matchToolPattern(strings.TrimSpace(selector), tool) {
			out = append(out, operations...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// grantReleasedOperations turns a profile's grants of released tools into the
// operations that stand for them, and takes the retired names out of tools.
func grantReleasedOperations(tools map[string]ToolMode, named []string) ([]string, error) {
	granted := slices.Clone(named)
	for name := range tools {
		operations, err := ReleasedOperations(name)
		if err != nil {
			return nil, err
		}
		granted = append(granted, operations...)
		if _, live := toolcontract.Lookup(name); !live && (len(operations) > 0 || recordrelations.RetiredNoEffect(name)) && !strings.Contains(name, "*") {
			delete(tools, name)
		}
	}
	slices.Sort(granted)
	return slices.Compact(granted), nil
}

// TranslateReleasedSelectors expands each released selector (including globs
// such as handoff_* and state_*) strictly against the frozen v1.0.2 tool
// inventory using matchToolPattern, then maps each match through the single
// authoritative catalog-closed mapping from ResolveReleasedToolOperations.
// Neither newly added live contracts nor future retirements expand the frozen
// wildcard set. A selector that matches no released tool denies a live tool, an
// MCP tool or a program, and translates to nothing; toolvocab.ValidateProfiles
// refuses one that names nothing at all.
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
	toolToOps, err := releasedPermissions(relations, inventory, retiredLookup)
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
		// Expand selector strictly against the frozen released inventory.
		var matches []string
		for _, toolName := range inventory {
			if matchToolPattern(sel, toolName) {
				matches = append(matches, toolName)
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
					if hasReleasedRead(relations, matched) {
						continue
					}
					if _, noRow := recordrelations.CommandForms(matched); noRow {
						continue
					}
					if _, isCmdForm := toolcontract.RetiredCommandForms(matched); isCmdForm || toolcontract.RetiredOperation(matched) {
						continue
					}
					if recordrelations.RetiredNoEffect(matched) {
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

func hasReleasedRead(relations []recordrelations.Relation, tool string) bool {
	for _, rel := range relations {
		if len(rel.ReleasedReads[tool]) > 0 {
			return true
		}
	}
	return false
}

// releasedCommandTokens carries what a profile says of the released wait tool
// over to the tokens of command: one that lists it may wait for the host, and
// one that denies it may not. The tools that waited or read a job's output
// leave the profile's list.
func releasedCommandTokens(raw toolProfileFile, effects, tokens toolcontract.CommandEffects) (toolcontract.CommandEffects, error) {
	_, waits := raw.Tools["wait"]
	delete(raw.Tools, "wait")
	delete(raw.Tools, "command_output")
	if slices.ContainsFunc(raw.DenyTools, func(pattern string) bool { return matchToolPattern(pattern, "wait") }) {
		denied, err := toolcontract.NewCommandTokens(toolcontract.TokenAwaitHostCondition, toolcontract.TokenRegisterSubscription)
		return tokens &^ denied, err
	}
	if !waits || effects == 0 {
		return tokens, nil
	}
	granted := []toolcontract.CommandToken{toolcontract.TokenAwaitHostCondition}
	if slices.Contains(raw.WaitConditions, "http_ready") || slices.Contains(raw.WaitConditions, "port_ready") {
		granted = append(granted, toolcontract.TokenLoopbackProbe)
	}
	carried, err := toolcontract.NewCommandTokens(granted...)
	return tokens | carried, err
}
