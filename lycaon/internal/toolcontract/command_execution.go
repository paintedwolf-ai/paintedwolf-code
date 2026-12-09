package toolcontract

// CommandExecution is the command_execution fact: how far a command
// program's execution got, as its producer observed it. Producers and
// readers of the fact use these values; nothing else defines them.
type CommandExecution string

const (
	// CommandExecutionNotStarted is a program that ran no execution.
	CommandExecutionNotStarted CommandExecution = "not_started"
	// CommandExecutionObserved is a settled program whose executions the
	// host observed.
	CommandExecutionObserved CommandExecution = "observed"
	// CommandExecutionActive is a program that is still running.
	CommandExecutionActive CommandExecution = "active"
)

// AllCommandExecutions returns every command_execution value.
func AllCommandExecutions() []CommandExecution {
	return []CommandExecution{CommandExecutionNotStarted, CommandExecutionObserved, CommandExecutionActive}
}
