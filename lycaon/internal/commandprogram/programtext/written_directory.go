package programtext

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
)

// writtenDirectory is the directory a program's text has a command run in. A
// loop, a function or a failed cd can put the run elsewhere, so whoever relies
// on it compares it with the directory the command is reached in.
type writtenDirectory struct {
	path string
	// undecided reports that only the run decides the directory.
	undecided bool
	previous  *writtenDirectory
}

// change follows one cd.
func (d *writtenDirectory) change(cd commandprogram.BoundArgv, undecided bool) {
	from := *d
	from.previous = nil
	next := writtenDirectory{undecided: true}
	_, physical := cd.Last("-P")
	switch operands := cd.Operands().Values(); {
	case undecided || physical || len(operands) > 1:
	case len(operands) == 0 || operands[0] == "":
		next = writtenDirectory{}
	case operands[0] == "-":
		if d.previous != nil {
			next = *d.previous
		}
	case strings.HasPrefix(operands[0], "@"):
	case filepath.IsAbs(operands[0]):
		next = writtenDirectory{path: filepath.Clean(operands[0])}
	case !d.undecided:
		next = writtenDirectory{path: filepath.Join(d.path, operands[0])}
	}
	next.previous = &from
	*d = next
}

// walkWrittenDirectories visits every simple command with the directory it is
// written to run in. A part that runs apart keeps its changes to itself.
func walkWrittenDirectories(statements []commandsurface.Statement, visit func(commandsurface.Statement, commandsurface.SimpleCommand, *writtenDirectory)) {
	var directory writtenDirectory
	commandsurface.WalkPlan(statements, commandsurface.PlanVisitor{
		Simple: func(statement commandsurface.Statement, command commandsurface.SimpleCommand) {
			visit(statement, command, &directory)
		},
		Apart: func(walk func()) {
			before := directory
			walk()
			directory = before
		},
	})
}
