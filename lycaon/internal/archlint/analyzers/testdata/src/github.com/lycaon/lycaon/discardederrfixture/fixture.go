package discardederrfixture

type customErr struct{}

func (customErr) Error() string { return "custom" }

type handle struct{}

func (handle) Close() error    { return nil }
func (handle) Stop() error     { return nil }
func (handle) Cancel() error   { return nil }
func (handle) Shutdown() error { return nil }

func Stop() error                { return nil }
func readState() (string, error) { return "", nil }
func writeState() error          { return nil }
func genericRead[T any]() (T, error) {
	var zero T
	return zero, nil
}
func customErrWithBool() (customErr, bool) { return customErr{}, false }

func exercise() {
	var h handle
	_, _ = readState()        // want "discarded error from github.com/lycaon/lycaon/discardederrfixture.readState"
	_ = writeState()          // want "discarded error from github.com/lycaon/lycaon/discardederrfixture.writeState"
	_ = (writeState())        // want "discarded error from github.com/lycaon/lycaon/discardederrfixture.writeState"
	_ = Stop()                // want "discarded error from github.com/lycaon/lycaon/discardederrfixture.Stop"
	_, _ = genericRead[int]() // want "discarded error from github.com/lycaon/lycaon/discardederrfixture.genericRead"
	_ = h.Cancel()            // want "discarded error from \\(github.com/lycaon/lycaon/discardederrfixture.handle\\).Cancel"
	_ = h.Shutdown()          // want "discarded error from \\(github.com/lycaon/lycaon/discardederrfixture.handle\\).Shutdown"
	writeState()              // want "discarded error from github.com/lycaon/lycaon/discardederrfixture.writeState"
	h.Cancel()                // want "discarded error from \\(github.com/lycaon/lycaon/discardederrfixture.handle\\).Cancel"
	defer writeState()        // want "discarded error from github.com/lycaon/lycaon/discardederrfixture.writeState"
	go h.Cancel()             // want "discarded error from \\(github.com/lycaon/lycaon/discardederrfixture.handle\\).Cancel"
	h.Close()
	defer h.Close()
	go h.Stop()

	_ = h.Close()
	_ = h.Stop()
	_, _ = customErrWithBool()
}
