//go:build !linux && !darwin

package osprocess

// StateOf reports whether inc is exited or alive when kernel stop state is unavailable.
func StateOf(inc Incarnation) ProcessState {
	if inc.Ended() {
		return StateExited
	}
	if inc.Alive() {
		return StateRunning
	}
	return StateUnknown
}
