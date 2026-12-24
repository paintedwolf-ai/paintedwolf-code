package queryengine

import (
	"slices"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

// ObservedProjects lists the projects in which a live subscription reads one of
// the given in-memory stores.
func (e *Engine) ObservedProjects(stores ...string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var projects []string
	for _, sub := range e.subsByID {
		if sub.State == StateTerminal || sub.Route.ProjectID == "" || slices.Contains(projects, sub.Route.ProjectID) {
			continue
		}
		if slices.ContainsFunc(sub.Analysis.RevisionInputs, func(input sqlshape.RevisionInput) bool {
			return input.Contract == sqlshape.ContractObserved && slices.Contains(stores, input.Store)
		}) {
			projects = append(projects, sub.Route.ProjectID)
		}
	}
	return projects
}
