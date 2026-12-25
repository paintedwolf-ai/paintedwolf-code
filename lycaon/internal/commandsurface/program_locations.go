package commandsurface

// ExecutionLocations lists every static location an execution can begin at,
// once each: statements (nested and inside substitutions), substitutions and
// redirections.
func ExecutionLocations(statements []Statement) []SyntaxLocation {
	var out []SyntaxLocation
	seen := map[NodeID]bool{}
	add := func(location SyntaxLocation) {
		if !seen[location.ID] {
			seen[location.ID] = true
			out = append(out, location)
		}
	}
	WalkPlan(statements, PlanVisitor{
		Statement: func(s Statement) { add(s.SyntaxLocation) },
		Redirect:  func(r ProgramRedirect) { add(r.SyntaxLocation) },
		Part: func(part WordNode, _ Place) {
			if substitution, ok := part.(SubstitutionPart); ok {
				add(substitution.SyntaxLocation)
			}
		},
	})
	return out
}
