package watch

import (
	"context"
	"fmt"
)

// The ledger resolves text contributions before falling back to the operation.
// Suppress only when every contributor is attributable to this owner. A missing
// run binding, another turn in the same chat, or a different worker counts.
func classifyEffectRow(s *Store, ctx context.Context, watchID string, owner Owner, row ledgerEffectRow) (string, bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.origin,a.session_id,a.job_id,COALESCE(r.watch_id,'')
		FROM source_effect_authors a
		LEFT JOIN watch_run_invocations i ON i.session_id=a.session_id AND i.tool_call_id=a.tool_call_id
		LEFT JOIN watch_run_workers w ON w.job_id=a.job_id
		LEFT JOIN watch_runs r ON r.run_id=CASE WHEN a.job_id<>'' THEN w.run_id ELSE i.run_id END
			AND r.project_id=a.project_id
		WHERE a.effect_id=? AND a.project_id=? LIMIT ?`, row.EffectID, owner.ProjectID, MaxReconcileFiles+1)
	if err != nil {
		return "", false, fmt.Errorf("read effect authors: %w", err)
	}
	defer func() { _ = rows.Close() }()
	class, own := "", true
	for n := 0; rows.Next(); n++ {
		if n == MaxReconcileFiles {
			return "", false, errLedgerCoverage
		}
		var origin, session, job, authorWatch string
		if err := rows.Scan(&origin, &session, &job, &authorWatch); err != nil {
			return "", false, err
		}
		label := origin
		if owner.Kind == OwnerPerson {
			attributed := origin == "agent" || (origin == "external" && row.Cause == "command_window")
			own = own && attributed && authorWatch == watchID
		} else {
			if origin == "agent" && session == owner.SessionID {
				label = "you"
			}
			own = own && label == "you" && job == owner.WorkerJobID && row.Cause != "overlay_promote"
		}
		if class == "" {
			class = label
		} else if class != label {
			class = "mixed"
		}
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	if class == "" {
		return "unknown", false, nil
	}
	return class, own, nil
}
