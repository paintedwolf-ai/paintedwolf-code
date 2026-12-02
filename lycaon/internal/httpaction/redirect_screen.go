package httpaction

import (
	"github.com/lycaon/lycaon/internal/secretcap"
)

// Redirects cannot place a credential in the next request line, even on a
// previously approved origin.
func reviewRedirect(resolved *secretcap.Resolution, run *secretcap.EchoScreen) func(string) (string, []string) {
	if !resolved.Resolved() && run == nil {
		return nil
	}
	if run == nil {
		run = new(secretcap.EchoScreen)
		run.Add(resolved)
	}
	return run.ReviewURL
}
