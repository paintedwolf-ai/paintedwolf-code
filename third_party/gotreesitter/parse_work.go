package gotreesitter

// parseWork counts what a parse reads: runes that its lexers and scanners look
// at, and nodes and stack entries that its reductions visit. One step of the
// parser can read much of the text, so the limits are also asked here, by the
// amount read and not by the number of steps.
type parseWork struct {
	steps    uint64
	nextPoll uint64
	parser   *Parser
}

const parseWorkPollInterval = 1 << 16

func (w *parseWork) add(n int) {
	if w == nil {
		return
	}
	w.steps += uint64(n)
	if w.steps >= w.nextPoll {
		w.nextPoll = w.steps + parseWorkPollInterval
		w.parser.activeParseStopReason()
	}
}

// stopped reports that the parse reached a limit or was canceled. What runs
// then ends as if the text ended, and the parse loop reports the reason.
func (w *parseWork) stopped() bool {
	return w != nil && w.parser != nil && w.parser.parseBudgetDepth > 0 && parseStopReasonIsActive(w.parser.parseStoppedReason)
}

// WorkSteps returns how much p has read in all of its parses. It does not
// depend on the speed of the machine.
func (p *Parser) WorkSteps() uint64 {
	return p.work.steps
}
