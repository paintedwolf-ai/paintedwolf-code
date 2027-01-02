package confine

import "github.com/lycaon/lycaon/internal/osprocess"

// TerminationTimedOut is the termination reason of a command that reached its
// time limit.
const TerminationTimedOut = "timed_out"

// Settled are the programs that commands had left running and that the host ended.
// The flags say which commands those were and what ended them; a program of several
// commands can have more than one of each.
type Settled struct {
	osprocess.Ended
	Sandboxed, Unsandboxed     bool
	AtEnd, AtStop, AtTimeLimit bool
}

func settledBy(sandboxed bool, reason string, ended osprocess.Ended) Settled {
	if ended.Count <= 0 {
		return Settled{}
	}
	settled := Settled{Ended: ended, Sandboxed: sandboxed, Unsandboxed: !sandboxed}
	switch reason {
	case "", TerminationExited:
		settled.AtEnd = true
	case TerminationTimedOut:
		settled.AtTimeLimit = true
	default:
		settled.AtStop = true
	}
	return settled
}

// Merge adds what the host ended of another command.
func (s Settled) Merge(other Settled) Settled {
	return Settled{
		Ended:     s.Ended.Merge(other.Ended),
		Sandboxed: s.Sandboxed || other.Sandboxed, Unsandboxed: s.Unsandboxed || other.Unsandboxed,
		AtEnd: s.AtEnd || other.AtEnd, AtStop: s.AtStop || other.AtStop, AtTimeLimit: s.AtTimeLimit || other.AtTimeLimit,
	}
}
