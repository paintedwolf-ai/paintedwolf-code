package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/toolhost"
)

// PhaseContentReviewSource reads active run scaffold vars for content_review policy.
type PhaseContentReviewSource struct {
	Runs RunScaffoldReader
}

// RunScaffoldReader loads scaffold vars for the active workflow run of a session.
type RunScaffoldReader interface {
	ScaffoldVarsForSession(ctx context.Context, sessionID string) (map[string]any, error)
}

// PhaseContentReview implements toolhost.SessionContentReviewSource.
func (s *PhaseContentReviewSource) PhaseContentReview(ctx context.Context, sessionID string) (*toolhost.PhaseContentReview, error) {
	if s == nil || s.Runs == nil || sessionID == "" {
		return nil, nil
	}
	vars, err := s.Runs.ScaffoldVarsForSession(ctx, sessionID)
	if err != nil || vars == nil {
		return nil, err
	}
	declared := vars["content_review"]
	if declared == nil {
		return nil, nil
	}
	raw, err := json.Marshal(declared)
	if err != nil {
		return nil, err
	}
	var out toolhost.PhaseContentReview
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode content_review: %w", err)
	}
	blank := func(name string) bool { return name == "" }
	out.Tools = slices.DeleteFunc(out.Tools, blank)
	out.Paths = slices.DeleteFunc(out.Paths, blank)
	return &out, nil
}
