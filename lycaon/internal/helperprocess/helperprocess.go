// Package helperprocess names the first arguments that start an engine binary
// as an internal helper process instead of the engine.
package helperprocess

const (
	// CommandSupervisor supervises one confined command.
	CommandSupervisor = "__command-supervisor"
	// ConfineExec is the confined re-exec path.
	ConfineExec = "__confine-exec"
	// BrokerRelay is the engine image's broker relay mode.
	BrokerRelay = "__broker-relay"
	// CreatePerformer starts the Linux sandbox's performer.
	CreatePerformer = "--create-performer"
)

var entries = []string{CommandSupervisor, ConfineExec, BrokerRelay, CreatePerformer}

// Entry reports whether args start a helper process.
func Entry(args []string) bool {
	if len(args) < 2 {
		return false
	}
	for _, entry := range entries {
		if args[1] == entry {
			return true
		}
	}
	return false
}
