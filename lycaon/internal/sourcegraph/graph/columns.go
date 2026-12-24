package graph

// Positions of the columns this package reads back from rows it wrote. The
// SQL schema declares the order. Source analysis cannot import that package,
// so a test holds these to it.
const (
	callCallee   = 1
	callSite     = 5
	callCalleeID = 7

	refID     = 0
	refTarget = 2

	diagnosticRelation = 2

	changeID      = 0
	changeKind    = 1
	changePath    = 3
	changeLine    = 4
	changeBefore  = 5
	changeAfter   = 6
	changeOldPath = 8
	changeOldLine = 9
)
