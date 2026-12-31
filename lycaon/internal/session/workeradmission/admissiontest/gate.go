// Package admissiontest supplies worker profiles to tests of other worker behavior.
package admissiontest

import (
	"context"

	"github.com/lycaon/lycaon/internal/session/workeradmission"
)

// Allow admits both participants in a round.
func Allow() *workeradmission.Coordination {
	return &workeradmission.Coordination{
		CallerProfile: func(context.Context, string) (string, error) { return "coordinator", nil },
		AgentProfile:  func(string) (string, error) { return "worker", nil },
		Allows:        func(context.Context, string, string, bool) (bool, bool) { return true, true },
	}
}
