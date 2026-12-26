package profiles

import (
	"context"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// SessionRecordsReadable reports whether the session's prompt profile can query
// what the session said and saw. It selects how much history stays in context;
// the text a request carries follows that request's own reach.
func (m *Service) SessionRecordsReadable(ctx context.Context, sess *api.Session) bool {
	profileID, err := m.PromptToolProfile(ctx, sess)
	if err != nil {
		return false
	}
	profile, ok := m.ToolProfile(ctx, sess, profileID)
	if !ok || !profile.ToolAllowed(toolcontract.ToolCommand) {
		return false
	}
	denied, _ := m.DeniedRecordKinds(ctx, sess)
	return sandbox.ProfileReach(profile, nil, recordrelations.CommandScopeUnscoped, denied, nil,
		recordrelations.Topology{IsWorker: sess.IsWorkerChild()}).CanRead(recordrelations.Messages)
}
