package workerstate

// HoldReason is what a held job waits for.
type HoldReason string

const (
	// HeldForRound waits until its worker's round is recorded.
	HeldForRound HoldReason = "round"
	// HeldByPause waits until its paused workflow run goes on.
	HeldByPause HoldReason = "pause"
	// HeldForDecision waits for the answer to its worker's question.
	HeldForDecision HoldReason = "decision"
)
