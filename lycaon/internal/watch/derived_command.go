package watch

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
)

// DerivedCommandHandoff carries the quiet derived watch handoff for an unjoined command job or promoted program.
type DerivedCommandHandoff struct {
	Handle        string               `json:"handle"`
	WatchHandle   string               `json:"watch_handle"`
	WaitCondition awaitstore.Condition `json:"wait_condition"`
	OutputCursor  int64                `json:"output_cursor"`
}

// HandoffDerivedCommand registers or replays a quiet one-shot completion watch for commandHandle
// without consuming explicit watch quota.
func (s *Store) HandoffDerivedCommand(
	ctx context.Context,
	owner Owner,
	authority Authority,
	commandHandle string,
	outputCursor int64,
) (DerivedCommandHandoff, error) {
	commandHandle = strings.TrimSpace(commandHandle)
	receipt, err := s.Register(ctx, RegisterRequest{
		Owner:                owner,
		DerivedCommandHandle: commandHandle,
		Authority:            authority,
		Delivery:             DeliveryCollect,
		Conditions: []awaitstore.Condition{{
			Kind:    ConditionProcessDone,
			Handles: []string{commandHandle},
		}},
	})
	if err != nil {
		return DerivedCommandHandoff{}, err
	}
	return DerivedCommandHandoff{
		Handle:        commandHandle,
		WatchHandle:   receipt.Handle,
		WaitCondition: receipt.WaitCondition,
		OutputCursor:  max(0, outputCursor),
	}, nil
}

// DerivedCommandHandoffBound is the widest handoff HandoffDerivedCommand can
// return for commandHandle, so a result can reserve its room before the watch
// is registered.
func DerivedCommandHandoffBound(commandHandle string, outputCursor int64) DerivedCommandHandoff {
	handle := watchHandle(math.MaxInt)
	return DerivedCommandHandoff{
		Handle:        strings.TrimSpace(commandHandle),
		WatchHandle:   handle,
		WaitCondition: watchMatchCondition(handle),
		OutputCursor:  max(0, outputCursor),
	}
}

// WatchedCommandHandles returns a map from command handle to watch handle for active or undrained
// process_done watches in sessionID.
func (s *Store) WatchedCommandHandles(ctx context.Context, sessionID string) map[string]string {
	return watchedCommandHandles(ctx, s, sessionID)
}

func watchedCommandHandles(ctx context.Context, s *Store, sessionID string) map[string]string {
	if !s.Configured() || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT handle, COALESCE(derived_command_handle, ''), conditions_json
		FROM watch_registrations wr
		WHERE wr.session_id = ?
		  AND (wr.state = 'live' OR EXISTS (
		      SELECT 1 FROM watch_matches wm WHERE wm.watch_id = wr.watch_id AND wm.reservation_state = 'pending'
		  ))
		ORDER BY wr.seq ASC`, strings.TrimSpace(sessionID))
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()

	out := map[string]string{}
	for rows.Next() {
		var watchHandle, derivedHandle, condJSON string
		if err := rows.Scan(&watchHandle, &derivedHandle, &condJSON); err != nil {
			continue
		}
		if derivedHandle != "" {
			out[derivedHandle] = watchHandle
			continue
		}
		var conds []awaitstore.Condition
		if json.Unmarshal([]byte(condJSON), &conds) != nil {
			continue
		}
		for _, c := range conds {
			if c.Kind != ConditionProcessDone {
				continue
			}
			for _, h := range c.Handles {
				if h = strings.TrimSpace(h); h != "" && out[h] == "" {
					out[h] = watchHandle
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil
	}
	return out
}
