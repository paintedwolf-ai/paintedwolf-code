package workerstate

// ResultStanding is what a finished worker result asks of its coordinator.
type ResultStanding string

const (
	// StandingContinues is a part whose worker carries on into a further round.
	StandingContinues ResultStanding = "continues"
	// StandingNeedsCoordinator is a result whose worker cannot go on without its coordinator.
	StandingNeedsCoordinator ResultStanding = "needs_coordinator"
	// StandingComplete is a result that finished the assignment.
	StandingComplete ResultStanding = "complete"
	// StandingStopped is a round that was stopped before it finished.
	StandingStopped ResultStanding = "stopped"
)

// ResultStandings lists every standing a finished result can have.
func ResultStandings() []ResultStanding {
	return []ResultStanding{StandingContinues, StandingNeedsCoordinator, StandingComplete, StandingStopped}
}

// CarriesOn reports whether the worker works on by itself, so nothing waits on this result.
func (s ResultStanding) CarriesOn() bool { return s == StandingContinues }

// StartsCoordinatorTurn reports whether the result starts a coordinator turn. A stop starts none:
// whoever stopped the worker decided it.
func (s ResultStanding) StartsCoordinatorTurn() bool {
	return s == StandingNeedsCoordinator || s == StandingComplete
}
