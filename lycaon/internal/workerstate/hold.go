package workerstate

// HoldReason is what a held job waits for.
type HoldReason string

const (
	// HeldForRound waits until its worker's round is recorded.
	HeldForRound HoldReason = "round"
	// HeldByPause waits until the pause of its workflow run ends. Triggers of the
	// schema set and release it, so a job that becomes ready in a paused run is
	// held although its caller wrote 'pending'.
	HeldByPause HoldReason = "pause"
	// HeldForDecision waits for the answer to its worker's question.
	HeldForDecision HoldReason = "decision"
)

// Hold reads what the round's held job waits for.
func (r *Round) Hold(reason HoldReason) {
	switch reason {
	case HeldByPause:
		r.RunPaused = true
	case HeldForDecision:
		r.DecisionPending = true
	case HeldForRound:
		// The round is recorded; its release follows.
		r.Queued = true
	}
}
