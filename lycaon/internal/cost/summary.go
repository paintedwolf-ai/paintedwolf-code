package cost

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// Summary reads compact lifetime totals shared with project reporting.
func (t *SQLTracker) Summary(ctx context.Context, scope api.CostScope, sessionID, projectID string) (api.CostSummary, error) {
	var bucketCTE, arg string
	switch scope {
	case api.CostScopeProject:
		arg = strings.TrimSpace(projectID)
		bucketCTE = `WITH buckets AS MATERIALIZED (
 SELECT '@project' AS bucket, '' AS root_id, * FROM llm_cost_totals WHERE project_id = ?1
)`
	case api.CostScopeSession:
		arg = strings.TrimSpace(sessionID)
		bucketCTE = `WITH RECURSIVE tree(id) AS (
 SELECT ?1
 UNION
 SELECT s.id FROM sessions s JOIN tree t ON s.parent_session_id = t.id
 UNION
 SELECT c.session_id FROM llm_cost_totals c JOIN tree t ON c.parent_session_id = t.id WHERE c.session_id <> ''
), buckets AS MATERIALIZED (
 SELECT ?1 AS bucket, ?1 AS root_id, c.* FROM llm_cost_totals c
 WHERE c.session_id IN (SELECT id FROM tree) OR c.parent_session_id IN (SELECT id FROM tree)
)`
	default:
		return api.CostSummary{}, fmt.Errorf("unsupported cost scope: %s", scope)
	}
	if arg == "" {
		return api.CostSummary{}, fmt.Errorf("%s scope requires an id", scope)
	}
	// #nosec G202 -- bucketCTE is one of the closed scope queries above.
	rows, err := t.db.QueryContext(ctx, bucketCTE+costBucketSummarySQL, arg)
	if err != nil {
		return api.CostSummary{}, err
	}
	summaries, err := readCostSummaryRows(rows)
	if err != nil {
		return api.CostSummary{}, err
	}
	key := "@project"
	if scope == api.CostScopeSession {
		key = arg
	}
	summary := reportSummary(summaries, key, projectID)
	summary.Scope = scope
	if scope == api.CostScopeSession {
		summary.SessionID = arg
	}
	return summary, nil
}
