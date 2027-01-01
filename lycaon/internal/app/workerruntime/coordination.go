package workerruntime

import (
	"context"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
)

func coordinationProfiles(deps Dependencies) *workeradmission.Coordination {
	profile := func(agent string) (string, error) {
		if deps.Agents.Registry == nil || agent == "" {
			return "", workeradmission.ErrCoordinationUnavailable
		}
		def, err := deps.Agents.Registry.Get(agent)
		if err != nil {
			return "", err
		}
		return def.ToolProfile, nil
	}
	return &workeradmission.Coordination{
		AgentProfile: profile,
		CallerProfile: func(ctx context.Context, id string) (string, error) {
			sess, err := deps.Storage.Sessions.Sessions.Get(ctx, id)
			if err != nil {
				return "", err
			}
			if sess == nil {
				return "", workeradmission.ErrCoordinationUnavailable
			}
			if sess.AgentType == "" {
				return profile(orchestration.ProfileCoordinator)
			}
			return profile(sess.AgentType)
		},
		Allows: deps.Execution.Host.Boundary.CoordinationAllowed,
	}
}
