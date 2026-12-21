package hoststate

import "github.com/lycaon/lycaon/internal/workerrecords"

// ReplyToArity enumerates the reply_to argument shapes on worker messaging tools.
type ReplyToArity string

const (
	ReplyToNone    ReplyToArity = "none"
	ReplyToOne     ReplyToArity = "one"
	ReplyToSeveral ReplyToArity = "several"
)

// ReplyStates enumerates the closed set of reply request lifecycle states from
// workerrecords so a new state joins Cartesian sweeps automatically.
func ReplyStates() []workerrecords.ReplyState {
	return []workerrecords.ReplyState{
		workerrecords.ReplyStateWaiting,
		workerrecords.ReplyStateAnswered,
		workerrecords.ReplyStateEnded,
	}
}

// ReplyToArities enumerates the closed set of reply_to argument arities.
func ReplyToArities() []ReplyToArity {
	return []ReplyToArity{ReplyToNone, ReplyToOne, ReplyToSeveral}
}
