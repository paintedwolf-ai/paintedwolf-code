package recall

import (
	"context"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// ReachReader resolves only a caller's current session output binding.
type ReachReader interface {
	ReadReachGeneration(ctx context.Context, session, projectID, dir, host string) (body, digest string, ok bool)
}

// Reserve exact reach selectors, including malformed and compound attempts,
// so an invalid selector never becomes a search over transcript text.
var reachSelector = regexp.MustCompile(`(?i)\bhandle\s*:\s*["']?reach(?:#|$)`)

func answerReach(ctx context.Context, req Request) (*Result, error) {
	const querySize = len("handle:reach#") + 36
	if len(req.Query) != querySize {
		return nil, &ErrWindowInvalid{Field: "query", Reason: "use one exact handle:reach# identifier"}
	}
	query := req.Query
	raw, ok := strings.CutPrefix(query, "handle:reach#")
	host, err := uuid.Parse(raw)
	if !ok || err != nil || host.String() != raw {
		return nil, &ErrWindowInvalid{Field: "query", Reason: "use one exact handle:reach# identifier"}
	}
	caller := req.Caller
	if caller.Role() != RoleRoot || req.Widen != WidenDefault || req.Reach == nil || caller.SessionID == "" || caller.ProjectID == "" {
		return nil, &ErrScopeDenied{Role: caller.Role(), Widen: req.Widen}
	}
	body, digest, available := req.Reach.ReadReachGeneration(ctx, caller.SessionID, caller.ProjectID, req.OutputDir, raw)
	if !available {
		return nil, &ErrScopeDenied{Role: caller.Role(), Widen: req.Widen}
	}
	scope := Scope{Role: RoleRoot, ProjectID: caller.ProjectID, Sessions: []string{caller.SessionID}, Stated: "this session only"}
	target := windowTarget{sessionID: caller.SessionID, handle: strings.TrimPrefix(query, "handle:")}
	out := &Result{Resolution: ResolutionMatched, ScopeStated: scope.Stated, QueryStated: query}
	if req.Window == nil {
		req.Window = &WindowRequest{}
	}
	complete := strings.HasPrefix(body, "state: complete\n")
	status := "partial"
	if complete {
		status = "complete"
	}
	if want := strings.TrimSpace(req.Window.BodyDigest); want != "" && want != digest {
		out.Window = &WindowPage{Status: WindowStatusChanged, SessionID: caller.SessionID, Handle: target.handle, BodyDigest: digest, CaptureComplete: complete, CaptureStatus: status, Segments: []WindowSegment{}}
		out.NextAction = "The reach list advanced. Reopen this handle without the stale window."
		out.Count = Count{Relation: RelationExact}
		out.Receipt = receiptFor(req, scope, 0, 0, false)
		return out, nil
	}
	page, err := buildWindowPage(SplitPhysicalLines([]string{body}), target, digest, complete, status, req)
	if err != nil {
		return nil, err
	}
	out.setWindow(req, scope, page, 1)
	return out, nil
}
