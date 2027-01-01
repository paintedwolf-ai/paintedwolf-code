package toolpresentation

import "strings"

// ProgramWait is what a parked command waits for.
type ProgramWait struct {
	// Jobs holds if the end of a command ends the wait.
	Jobs bool
	// Subjects are what the records hold whose change ends the wait.
	Subjects []string
	// Timed holds if the wait ends at a set time and nothing else can end it.
	Timed bool
}

// Label says what the command waits for, without the words of its statement.
func (w ProgramWait) Label() string {
	switch {
	case len(w.Subjects) > 0:
		return programWaitRecords + " " + strings.Join(w.Subjects, ", ")
	case w.Timed && !w.Jobs:
		return programWaitTime
	default:
		return programWaitJob
	}
}
