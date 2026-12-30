package queryengine

import (
	"slices"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

// Live reports whether a subscription can still run.
func (e *Engine) Live(watchID string) bool {
	e.live.mu.Lock()
	defer e.live.mu.Unlock()
	sub := e.live.byID[watchID]
	return sub != nil && sub.State != StateTerminal
}

// ProjectsReading lists the projects in which a live subscription has an input
// that matches.
func (e *Engine) ProjectsReading(matches func(sqlshape.RevisionInput) bool) []string {
	e.live.live.mu.Lock()
	defer e.live.live.mu.Unlock()
	var projects []string
	for _, sub := range e.live.byID {
		if sub.Analysis == nil || sub.State == StateTerminal || sub.Route.ProjectID == "" || slices.Contains(projects, sub.Route.ProjectID) {
			continue
		}
		if slices.ContainsFunc(sub.Analysis.RevisionInputs, matches) {
			projects = append(projects, sub.Route.ProjectID)
		}
	}
	return projects
}
