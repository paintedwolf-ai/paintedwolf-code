package definition

import "strings"

// LaterPhaseSurfaces returns the deduplicated coordinator surfaces of all
// non-terminal phases reachable after currentPhaseID in the workflow manifest.
// Returns nil when currentPhaseID is empty, unknown, or has no non-terminal
// following phases.
func LaterPhaseSurfaces(m Manifest, currentPhaseID, workflowID string) []string {
	currentPhaseID = strings.TrimSpace(currentPhaseID)
	if currentPhaseID == "" || len(m.PhaseDefs) == 0 {
		return nil
	}
	cur, ok := m.PhaseByID(currentPhaseID)
	if !ok || cur.Terminal {
		return nil
	}
	visited := map[string]struct{}{currentPhaseID: {}}
	var queue []string
	enqueue := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, seen := visited[id]; seen {
			return
		}
		if _, exists := m.PhaseByID(id); !exists {
			return
		}
		visited[id] = struct{}{}
		queue = append(queue, id)
	}
	enqueueEdges := func(def PhaseDef) {
		if next, hasNext := m.nextPhase(def.ID); hasNext {
			enqueue(next)
		}
		enqueue(def.ChildNext)
		for _, tr := range def.Transitions {
			enqueue(tr.To)
		}
	}

	enqueueEdges(cur)
	seenSurfaces := map[string]struct{}{}
	var out []string
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		def, exists := m.PhaseByID(id)
		if !exists || def.Terminal {
			continue
		}
		enqueueEdges(def)
		binding, err := ResolveSurfaceBinding(m, id, workflowID)
		if err != nil {
			continue
		}
		if surf := strings.TrimSpace(binding.CoordinatorSurface); surf != "" {
			if _, seen := seenSurfaces[surf]; !seen {
				seenSurfaces[surf] = struct{}{}
				out = append(out, surf)
			}
		}
	}
	return out
}
