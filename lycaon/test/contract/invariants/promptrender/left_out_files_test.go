package promptrender

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// leftOutCells are the cells, one for each set of tools, with a tool that can
// come to a file a path rule covers. Some have page tools and no command.
func leftOutCells(cells []oarproducers.AuthCell) []oarproducers.AuthCell {
	var out []oarproducers.AuthCell
	seen := map[string]bool{}
	for _, cell := range cells {
		offered := slices.Clone(cell.Auth.Offered)
		slices.Sort(offered)
		key := fmt.Sprint(cell.Role, offered)
		if seen[key] || !slices.ContainsFunc(oarproducers.LeftOutTools, func(tool string) bool { return slices.Contains(offered, tool) }) {
			continue
		}
		seen[key] = true
		out = append(out, cell)
	}
	return out
}

// A result names each file that a path rule kept out of it, for every tool that
// can come to one, and says of a file that it can be asked for only if it can.
func TestResultsNameEveryFileThatPathRulesKeptOut(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "load stock", err)
	coordinators, err := hoststate.CoordinatorStates(ctx)
	contractcheck.FailErr(t, "load coordinator states", err)
	workers, err := hoststate.WorkerStates(ctx)
	contractcheck.FailErr(t, "load worker states", err)
	all, err := buildOARAuthorityCells(ctx, stock, coordinators, workers)
	contractcheck.FailErr(t, "build authority cells", err)
	h, err := oarproducers.NewHarness(stock.Catalog, stock.Schemas, stock.Engine())
	contractcheck.FailErr(t, "build harness", err)

	states := map[string]oarproducers.LeftOutState{}
	for _, state := range oarproducers.LeftOutStates {
		states[state.Name] = state
	}
	seen, offers := map[string]map[string]bool{}, map[bool]bool{}
	outcomes, err := h.RunLifecycleHookProducers(ctx, leftOutCells(all))
	contractcheck.FailErr(t, "raise left-out files", err)
	for _, out := range outcomes {
		_, label, ok := strings.Cut(out.EventLabel, policycode.PathRuleLeftOut.String()+":")
		if !ok {
			continue
		}
		tool, name, _ := strings.Cut(label, ":")
		if seen[tool] == nil {
			seen[tool] = map[string]bool{}
		}
		seen[tool][name] = true
		for _, left := range states[name].Left {
			if !strings.Contains(out.WhatCopy, left.Path) || !strings.Contains(out.ActionCopy, left.Path) {
				t.Errorf("%s (%s): the result does not name %s: %s / %s", out.EventLabel, out.Cell.Label, left.Path, out.WhatCopy, out.ActionCopy)
			}
		}
		// The advice names a command only where the agent has one.
		if asked := slices.ContainsFunc(states[name].Left, func(left guidance.LeftOutPath) bool { return left.Asks }); asked {
			offered := slices.Contains(out.Cell.Auth.Offered, "command")
			if told := strings.Contains(out.ActionCopy, "command"); told != offered {
				t.Errorf("%s (%s): command offered %t, advised %t: %s", out.EventLabel, out.Cell.Label, offered, told, out.ActionCopy)
			}
			offers[offered] = true
		}
		if viols := checkClaimsOnce(stock, out.EventLabel, out.ActionCopy, out.Cell.Auth, out.Cell.Mode, out.Cell.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, false); len(viols) > 0 {
			t.Errorf("%s (%s): %v", out.EventLabel, out.Cell.Label, viols)
		}
	}
	if len(offers) != 2 {
		t.Errorf("states with and without a command: %v", offers)
	}
	for _, tool := range oarproducers.LeftOutTools {
		if len(seen[tool]) != len(states) {
			t.Errorf("%s: %d of %d states raised", tool, len(seen[tool]), len(states))
		}
	}
}
