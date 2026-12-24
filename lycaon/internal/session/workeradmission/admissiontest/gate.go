// Package admissiontest provides worker admission authorities for tests whose
// subject is not admission itself.
package admissiontest

import (
	"context"

	"github.com/lycaon/lycaon/internal/session/workeradmission"
)

// Allow returns a gate under which every profile holds coordination and no rule
// denies it. A test that needs a refusal replaces the one source it is about.
func Allow() *workeradmission.CoordinationRecordsGate {
	return &workeradmission.CoordinationRecordsGate{
		ProfileAllowsCoordination: func(context.Context, string, string) (bool, bool) { return true, true },
		ResolveAgentProfile:       func(string) (string, bool) { return "worker", true },
		CheckRuleDenial: func(context.Context, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
			return nil, nil
		},
	}
}
