// Package helperprocess names the first arguments that start an engine binary
// as an internal helper process instead of the engine.
package helperprocess

import "slices"

const (
	// CommandSupervisor supervises one confined command.
	CommandSupervisor = "__command-supervisor"
	// ConfineExec is the confined re-exec path.
	ConfineExec = "__confine-exec"
	// BrokerRelay is the engine image's broker relay mode.
	BrokerRelay = "__broker-relay"
	// CreatePerformer starts the Linux sandbox's performer.
	CreatePerformer = "--create-performer"
	// Fzf runs the bundled fzf on the process's own terminal and streams.
	Fzf = "__fzf"
)

var entries = []string{CommandSupervisor, ConfineExec, BrokerRelay, CreatePerformer, Fzf}

// Entry reports whether args start a helper process.
func Entry(args []string) bool {
	if len(args) < 2 {
		return false
	}
	return slices.Contains(entries, args[1])
}
