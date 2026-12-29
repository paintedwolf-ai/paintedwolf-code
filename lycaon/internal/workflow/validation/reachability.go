package validation

import (
	"fmt"
	"strings"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflowdiag"
	"github.com/lycaon/lycaon/pkg/api"
)

// ValidatePhaseReachability checks next-links, orphans, and cycles.
// Choice-transition targets (transitions[].to) count as reachable.
func ValidatePhaseReachability(m workflowdef.Manifest) []api.ComposeValidationError {
	if m.Attach.Policy == workflowdef.AttachPolicySessionCreate {
		return validateAmbientReachability(m)
	}
	defs := m.PhaseDefs
	if len(defs) == 0 {
		return nil
	}
	byID := make(map[string]workflowdef.PhaseDef, len(defs))
	for _, d := range defs {
		if d.ID == "" {
			continue
		}
		byID[d.ID] = d
	}
	var out []api.ComposeValidationError
	for _, d := range defs {
		if n := strings.TrimSpace(d.Next); n != "" {
			if _, ok := byID[n]; !ok {
				out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("phase_dangling_next"),
					fmt.Sprintf("phases[%s].next", d.ID),
					map[string]any{"phase": d.ID, "next": n}))
			}
		}
		if cn := strings.TrimSpace(d.ChildNext); cn != "" {
			if _, ok := byID[cn]; !ok {
				out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("phase_dangling_next"),
					fmt.Sprintf("phases[%s].child_next", d.ID),
					map[string]any{"phase": d.ID, "next": cn}))
			}
		}
	}
	start := firstPhaseID(m)
	if start == "" {
		return out
	}
	if _, ok := byID[start]; !ok {
		out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("phase_unreachable"), "phases",
			map[string]any{"phase": start}))
		return out
	}
	// Cycle detection walks next: links from the entry phase and every child_next
	// target (choice transitions may legitimately form cycles).
	entryPoints := []string{start}
	for _, d := range defs {
		if cn := strings.TrimSpace(d.ChildNext); cn != "" {
			if _, ok := byID[cn]; ok {
				entryPoints = append(entryPoints, cn)
			}
		}
	}
	globallyVisited := map[string]bool{}
	for _, entry := range entryPoints {
		if globallyVisited[entry] {
			continue
		}
		pathVisited := map[string]bool{}
		cur := entry
		for cur != "" {
			if pathVisited[cur] {
				out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("phase_cycle"),
					fmt.Sprintf("phases[%s].next", cur),
					map[string]any{"phase": cur}))
				break
			}
			if globallyVisited[cur] {
				break
			}
			pathVisited[cur] = true
			globallyVisited[cur] = true
			next := strings.TrimSpace(byID[cur].Next)
			if next == cur {
				break
			}
			if _, exists := byID[next]; !exists {
				break
			}
			cur = next
		}
	}
	reachable := workflowdef.ReachablePhaseIDs(defs)
	for id, def := range byID {
		if _, ok := reachable[id]; ok {
			continue
		}
		if def.Terminal {
			continue
		}
		out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("phase_unreachable"),
			fmt.Sprintf("phases[%s]", id),
			map[string]any{"phase": id}))
	}
	return out
}

func validateAmbientReachability(m workflowdef.Manifest) []api.ComposeValidationError {
	// Ambient system manifests may use a sparse graph; still reject dangling next/child_next.
	byID := map[string]struct{}{}
	for _, d := range m.PhaseDefs {
		byID[d.ID] = struct{}{}
	}
	var out []api.ComposeValidationError
	for _, d := range m.PhaseDefs {
		if n := strings.TrimSpace(d.Next); n != "" {
			if _, ok := byID[n]; !ok {
				out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("phase_dangling_next"),
					fmt.Sprintf("phases[%s].next", d.ID),
					map[string]any{"phase": d.ID, "next": n}))
			}
		}
		if cn := strings.TrimSpace(d.ChildNext); cn != "" {
			if _, ok := byID[cn]; !ok {
				out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("phase_dangling_next"),
					fmt.Sprintf("phases[%s].child_next", d.ID),
					map[string]any{"phase": d.ID, "next": cn}))
			}
		}
	}
	return out
}

func firstPhaseID(m workflowdef.Manifest) string {
	if len(m.Phases) > 0 {
		return strings.TrimSpace(m.Phases[0])
	}
	if len(m.PhaseDefs) > 0 {
		return m.PhaseDefs[0].ID
	}
	return ""
}
