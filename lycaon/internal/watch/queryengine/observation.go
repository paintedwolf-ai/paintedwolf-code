package queryengine

import (
	"slices"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

// Live reports whether a subscription can still run.
func (e *Engine) Live(watchID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	sub := e.subsByID[watchID]
	return sub != nil && sub.State != StateTerminal
}

// ProjectsReading lists the projects in which a live subscription has an input
// that matches.
func (e *Engine) ProjectsReading(matches func(sqlshape.RevisionInput) bool) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var projects []string
	for _, sub := range e.subsByID {
		if sub.State == StateTerminal || sub.Route.ProjectID == "" || slices.Contains(projects, sub.Route.ProjectID) {
			continue
		}
		if slices.ContainsFunc(sub.Analysis.RevisionInputs, matches) {
			projects = append(projects, sub.Route.ProjectID)
		}
	}
	return projects
}
