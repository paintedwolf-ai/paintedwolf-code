package assembly

import (
	"context"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/pkg/api"
)

func (e *turnContextAssembler) prependSynthesisEvidenceInject(
	ctx context.Context,
	sess *api.Session,
	surfaceID string,
) []api.Message {
	if e == nil || sess == nil || sess.IsWorkerChild() {
		return nil
	}
	src := e.deps.SynthesisEvidence
	if src == nil {
		return nil
	}
	var state surface.ImplementSessionState
	if e.surface != nil {
		state = e.surface.sessionState(ctx, sess)
	}
	block := src.SynthesisEvidenceForAssembly(ctx, sess, surfaceID, state)
	if block == "" {
		return nil
	}
	return []api.Message{{
		Role: api.MessageRoleSystem, Content: block,
		Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
	}}
}
