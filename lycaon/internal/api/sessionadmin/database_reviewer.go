package sessionadmin

import (
	"context"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// databaseReviewer is what the person may decide in one chat. The list offers
// actions by it, and the review route accepts no other.
type databaseReviewer struct {
	decides        bool
	transcript     history.Transcript
	session, actor string
}

func (s *Lifecycle) databaseReviewer(sess *wire.Session, profile string) databaseReviewer {
	return databaseReviewer{decides: sess.Mode != wire.SessionModeAsk, transcript: s.TranscriptStore, session: sess.ID, actor: profile}
}

// actions leaves out source changes whose command the chat no longer holds.
func (v databaseReviewer) actions(ctx context.Context, state workspace.ReviewState, origin relation.Origin) ([]string, error) {
	if !v.decides {
		return nil, nil
	}
	var out []string
	for _, action := range state.Actions() {
		if action == workspace.ActionInspect || action == workspace.ActionApply {
			anchors, err := history.DatabaseCommandAnchors(ctx, v.transcript, v.session, v.actor, origin)
			if err != nil {
				return nil, workspace.Unreadable(err)
			}
			if len(anchors) == 0 {
				continue
			}
		}
		out = append(out, string(action))
	}
	return out, nil
}
