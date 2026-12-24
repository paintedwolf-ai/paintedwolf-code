package confine

// macOS keeps the terminals of every window and program of a user in one
// directory, each open to all of the user's programs.
const (
	terminalPattern = "^/dev/ttys"
	// allocatedTerminal marks a terminal for the process that allocated it and
	// the processes that one starts.
	allocatedTerminal = "com.apple.sandbox.pty"
)

// addTerminalRules lets a command open the terminal it was given and those it
// allocates. Every other one belongs to another program or to the person, who
// would see what is written to it and whose typing could be read from it, so
// no grant opens it.
func addTerminalRules(rules *FilesystemRules, given string) {
	own := []fsMatch{{regex: terminalPattern, extension: allocatedTerminal}}
	if given != "" {
		own = append(own, fsMatch{literal: given})
	}
	rules.add(fsRule{op: opRead, matches: []fsMatch{{regex: terminalPattern, layer: FloorReadControlPlane}}})
	rules.add(fsRule{op: opRead, allow: true, matches: own})
	// Finding the name of a held terminal looks through all of them.
	rules.add(fsRule{op: opReadMetadata, allow: true, matches: []fsMatch{{regex: terminalPattern}}})
	rules.add(fsRule{op: opWrite, matches: []fsMatch{{regex: terminalPattern, layer: FloorControlPlane}}})
	rules.add(fsRule{op: opWrite, allow: true, matches: own})
}
