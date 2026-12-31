package commandprogram

import (
	"path/filepath"
	"strings"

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
func (d *writtenDirectory) change(cd BoundArgv, undecided bool) {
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
// written to run in. A subshell, a pipeline and a command substitution
// keep their changes to themselves.
func walkWrittenDirectories(statements []commandsurface.Statement, visit func(commandsurface.SimpleCommand, *writtenDirectory)) {
	var directory writtenDirectory
	var entered []writtenDirectory
	commandsurface.WalkPlan(statements, commandsurface.PlanVisitor{
		Statement: func(statement commandsurface.Statement) {
			if restoresDirectory(statement.Command) {
				entered = append(entered, directory)
			}
		},
		Command: func(command commandsurface.CommandNode) {
			if restoresDirectory(command) {
				directory, entered = entered[len(entered)-1], entered[:len(entered)-1]
			}
			if simple, ok := command.(commandsurface.SimpleCommand); ok {
				visit(simple, &directory)
			}
		},
	})
}

// restoresDirectory reports whether what a command holds runs apart from the
// commands after it. The only command a simple command holds is a substitution.
func restoresDirectory(command commandsurface.CommandNode) bool {
	switch command := command.(type) {
	case commandsurface.SimpleCommand, commandsurface.EnvironmentDeclaration:
		return true
	case commandsurface.StatementGroup:
		return command.Isolated
	case commandsurface.BinaryCommand:
		return command.Operator == "|" || command.Operator == "|&"
	}
	return false
}
