package phases

// AllTransitionReasons returns every reason in precedence order.
func AllTransitionReasons() []TransitionReason {
	out := make([]TransitionReason, 0, len(transitionReasons))
	for _, row := range transitionReasons {
		out = append(out, row.reason)
	}
	return out
}
