package detectionpack

// EvaluateToolExec returns every rule one host-derived tool_exec observation
// matches, most severe first.
func EvaluateToolExec(m *Matcher, obs ActionObservation) []Match {
	if m == nil {
		return nil
	}
	return m.MatchAll(NewEvent(obs))
}
