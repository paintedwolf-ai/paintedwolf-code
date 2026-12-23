package catalog

import (
	"context"

	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/registered"
)

// PolicyCode resolves a code a session stored by identifier against the
// policy rows of the catalog in effect for that session, so a code only a pack
// or the project declares keeps its identity. A session whose catalog is
// unavailable resolves stock codes only.
func (m *Service) PolicyCode(ctx context.Context, sessionID, id string) (policycode.Code, bool) {
	var policy []hintregistry.Entry
	if view := m.ViewForSessionID(ctx, sessionID); view != nil {
		policy = view.Policy
	}
	return registered.In(policy, id)
}
