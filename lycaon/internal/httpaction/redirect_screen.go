package httpaction

import (
	"github.com/lycaon/lycaon/internal/secretcap"
)

// Redirects cannot place a credential in the next request line, even on a
// previously approved origin.
func reviewRedirect(resolved *secretcap.Resolution, run *secretcap.EchoScreen) func(string) string {
	if !resolved.Resolved() && run == nil {
		return nil
	}
	rewrite := resolved.ReferenceEchoes
	if run != nil {
		rewrite = run.ReferenceEchoes
	}
	return func(raw string) string { return secretcap.ReferenceURL(raw, rewrite) }
}
