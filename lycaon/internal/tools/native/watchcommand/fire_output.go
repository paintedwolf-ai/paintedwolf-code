package watchcommand

import (
	"math"
	"strconv"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// watchFire is what a wait prints of a fire: what the reader needs, without the
// host's bookkeeping. Rows are arrays in the order of Columns.
type watchFire struct {
	Handle            string                         `json:"handle"`
	Mode              sqlshape.Mode                  `json:"mode"`
	Reason            queryengine.DeliveryReason     `json:"reason"`
	TerminalReason    queryengine.TerminalReason     `json:"terminal_reason,omitempty"`
	Complete          bool                           `json:"complete"`
	Incomplete        []queryengine.Gap              `json:"incomplete,omitempty"`
	ChangesToldFrom   *time.Time                     `json:"changes_told_from,omitempty"`
	TotalCount        int                            `json:"total_count"`
	DeliveredCount    int                            `json:"delivered_count"`
	CompactedCount    int                            `json:"compacted_count,omitempty"`
	OmittedCount      int                            `json:"omitted_count,omitempty"`
	CollectingStopped bool                           `json:"collecting_stopped,omitempty"`
	EvidenceExpired   bool                           `json:"evidence_expired,omitempty"`
	Change            *queryengine.ChangeDescription `json:"change,omitempty"`
	Overflow          *queryengine.OverflowNotice    `json:"overflow,omitempty"`
	Missed            *queryengine.MissedInstants    `json:"missed,omitempty"`
	Untrusted         bool                           `json:"untrusted,omitempty"`
	Columns           []string                       `json:"columns,omitempty"`
	Rows              [][]any                        `json:"rows,omitempty"`
	DeliveredAt       time.Time                      `json:"delivered_at"`
}

func formatEnvelopeOutput(env queryengine.DeliveryEnvelope) (string, error) {
	out := watchFire{
		Handle: env.Handle, Mode: env.Mode, Reason: env.Reason,
		TerminalReason: env.TerminalReason,
		Complete:       env.Complete, Incomplete: env.Incomplete, ChangesToldFrom: env.ChangesToldFrom,
		TotalCount: env.TotalCount, DeliveredCount: env.DeliveredCount,
		CompactedCount: env.CompactedCount, OmittedCount: env.OmittedCount,
		CollectingStopped: env.CollectingStopped, EvidenceExpired: env.EvidenceExpired,
		Change: env.Change, Overflow: env.Overflow, Missed: env.Missed,
		Untrusted: env.Untrusted, Columns: env.Columns, DeliveredAt: env.DeliveredAt,
	}
	for _, row := range env.Rows {
		values := make([]any, len(row.Values))
		for i, value := range row.Values {
			values[i] = value.Any()
			if real, ok := values[i].(float64); ok && (math.IsInf(real, 0) || math.IsNaN(real)) {
				values[i] = strconv.FormatFloat(real, 'g', -1, 64)
			}
		}
		out.Rows = append(out.Rows, values)
	}
	b, err := literaljson.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}
