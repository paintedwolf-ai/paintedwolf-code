package watch

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
)

// Proposed is a watch as an agent proposed it.
type Proposed struct{ Handle, Overlaps string }

// Propose inserts a standing_watches row from chat-1 as the host applies it.
func Propose(ctx context.Context, s *Store, projectID string, root projectroot.RootRef, name, prompt, replaces string, conditions ...map[string]any) (Proposed, error) {
	list, err := json.Marshal(conditions)
	if err != nil {
		return Proposed{}, err
	}
	rows := &ProposalRows{Store: s}
	commit := recordcommits.Commit{Key: recordcommits.Key{OperationID: uuid.NewString()}}
	request := recordrelations.WriteRequest{Relation: "standing_watches", Position: 1, Values: map[string]any{
		"name": name, "prompt": prompt, "replaces": replaces, "conditions": string(list),
	}}
	prepared, err := ProposalPreparer{
		Rows: rows, ProjectChat: func(context.Context, string) bool { return true },
		Tool: tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: projectID, SessionID: "chat-1", Agent: "coordinator"},
			Source:   tools.InvocationSource{ActiveRootID: root.Label, Roots: []projectroot.RootRef{root}},
		},
	}.Prepare(ctx, commit, []recordrelations.WriteRequest{request})
	if err != nil {
		return Proposed{}, err
	}
	request.Prepared = prepared[0]
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Proposed{}, err
	}
	defer func() { _ = tx.Rollback() }()
	applied, err := rows.Apply(ctx, tx, commit, []recordrelations.WriteRequest{request})
	if err != nil {
		return Proposed{}, err
	}
	watch, err := loadRegistrationByIDTx(ctx, tx, applied[0].RowID)
	if err != nil {
		return Proposed{}, err
	}
	if err := tx.Commit(); err != nil {
		return Proposed{}, err
	}
	rows.Committed(ctx, commit, applied)
	return Proposed{Handle: watch.Handle, Overlaps: applied[0].Other}, nil
}

// OnWeekdays is a condition of a proposal.
func OnWeekdays(at, zone string) map[string]any {
	return map[string]any{"kind": "timer", "calendar": map[string]any{"days": []string{"weekdays"}, "times": []string{at}}, "time_zone": zone}
}

// OnMain is a condition of a proposal.
func OnMain() map[string]any {
	return map[string]any{"kind": "git_ref", "root": "repo", "ref": "refs/heads/main"}
}

// MatchOf is the condition of a stored wait for a match of a watch.
func MatchOf(handle string) awaitstore.Condition {
	return awaitstore.Condition{Kind: ConditionWatchMatch, Handles: []string{handle}}
}
