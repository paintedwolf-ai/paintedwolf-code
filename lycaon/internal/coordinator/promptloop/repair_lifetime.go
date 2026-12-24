package promptloop

import (
	"context"

	"github.com/lycaon/lycaon/pkg/api"
)

// markCarried records that a request carries history. What a request has
// carried stays as it was sent.
func (st *promptLoopTurnState) markCarried(history []api.Message) {
	if st != nil && len(history) > 0 {
		st.carriedThrough = history[len(history)-1].ID
	}
}

// uncarriedStart returns the index of the first row no request has carried.
func (st *promptLoopTurnState) uncarriedStart(history []api.Message) int {
	if st == nil || st.carriedThrough == "" {
		return len(history)
	}
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].ID == st.carriedThrough {
			return i + 1
		}
	}
	return len(history)
}

// replaceUnsentNudges retires the rows that nudge replaces before any request
// carried them.
func (l *turnNudges) replaceUnsentNudges(
	ctx context.Context,
	sessionID string,
	history []api.Message,
	nudge api.Message,
	st *promptLoopTurnState,
) ([]api.Message, error) {
	from := st.uncarriedStart(history)
	out := append(make([]api.Message, 0, len(history)+1), history[:from]...)
	for _, msg := range history[from:] {
		if !api.ReplacesGuidance(nudge, msg) {
			out = append(out, msg)
			continue
		}
		if dropDeferredUserNudge(st, msg.ID) {
			continue
		}
		if err := l.withdrawHostRow(ctx, sessionID, &msg); err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, nil
}

func (l *turnNudges) withdrawHostRow(ctx context.Context, sessionID string, msg *api.Message) error {
	msg.DraftStatus = api.DraftStatusWithdrawn
	if l == nil || l.Projection.Deps.UpdateMessage == nil || msg.ID == "" {
		return nil
	}
	return l.Projection.Deps.UpdateMessage(ctx, sessionID, msg.ID, *msg)
}

func dropDeferredUserNudge(st *promptLoopTurnState, id string) bool {
	if st == nil || id == "" {
		return false
	}
	for i := range st.deferredUserNudges {
		if st.deferredUserNudges[i].ID == id {
			st.deferredUserNudges = append(st.deferredUserNudges[:i], st.deferredUserNudges[i+1:]...)
			return true
		}
	}
	return false
}
