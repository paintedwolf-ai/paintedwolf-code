// Package workersource is the single strict read scope for a worker's own copy
// of a project: selector rules, workspace resolution, root narrowing and the
// fault codes every API surface reports for it.
package workersource

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Selector names a worker workspace and the incarnation the caller last saw.
type Selector struct {
	WorkspaceKey        string
	ExpectedIncarnation string
}

// Invalid reports a selector field the request cannot use.
type Invalid struct {
	Field  string
	Reason string
}

// QuerySelector reads the selector from query parameters; worker_id was
// removed in favour of workspace_key and is refused.
func QuerySelector(q url.Values) (Selector, *Invalid) {
	if q.Has("worker_id") {
		return Selector{}, &Invalid{Field: "worker_id", Reason: "is no longer supported; use workspace_key"}
	}
	return NewSelector(q.Get("workspace_key"), q.Get("expected_incarnation"))
}

// NewSelector validates a selector; an empty key selects no worker workspace.
func NewSelector(workspaceKey, expectedIncarnation string) (Selector, *Invalid) {
	sel := Selector{WorkspaceKey: strings.TrimSpace(workspaceKey), ExpectedIncarnation: strings.TrimSpace(expectedIncarnation)}
	if sel.ExpectedIncarnation != "" && sel.WorkspaceKey == "" {
		return Selector{}, &Invalid{Field: "expected_incarnation", Reason: "requires workspace_key"}
	}
	if sel.WorkspaceKey != "" && uuid.Validate(sel.WorkspaceKey) != nil {
		return Selector{}, &Invalid{Field: "workspace_key", Reason: "must be a UUID"}
	}
	return sel, nil
}

// Selected reports whether the selector names a worker workspace.
func (s Selector) Selected() bool { return s.WorkspaceKey != "" }

// Scope is a resolved worker workspace and the project narrowed to its roots.
// Callers read through Project, then Revalidate before answering.
type Scope struct {
	Project  *project.Project
	resolved *workerworkspace.Resolved
}

// Open resolves sel strictly in the session family of sessionID; it never
// falls back to the project's copy. A non-empty rootID must be one of the
// workspace's roots.
func Open(
	ctx context.Context,
	workspaces *workerworkspace.Service,
	person people.Person,
	p *project.Project,
	sessionID string,
	sel Selector,
	rootID string,
) (*Scope, error) {
	if workspaces == nil {
		return nil, &workerworkspace.Fault{Kind: workerworkspace.FaultNotFound, Message: "worker workspace not found"}
	}
	resolved, err := workspaces.Resolve(ctx, person, p.ID, strings.TrimSpace(sessionID), sel.WorkspaceKey, sel.ExpectedIncarnation, workerworkspace.IntentLive)
	if err != nil {
		return nil, err
	}
	scope := &Scope{resolved: resolved}
	if err := resolved.Revalidate(); err != nil {
		scope.Release()
		return nil, err
	}
	scope.Project, err = narrowProject(p, resolved.RootMap)
	if err != nil {
		scope.Release()
		return nil, err
	}
	if rootID = strings.TrimSpace(rootID); rootID != "" && !hasRoot(scope.Project, rootID) {
		scope.Release()
		return nil, projectsource.ErrSourceNotFound
	}
	return scope, nil
}

func (s *Scope) Incarnation() string { return s.resolved.Incarnation }

func (s *Scope) RootMap() []projectroot.RootRef { return s.resolved.RootMap }

// Revalidate confirms the workspace was not replaced while it was read.
func (s *Scope) Revalidate() error { return s.resolved.Revalidate() }

func (s *Scope) Release() { s.resolved.Release() }

func narrowProject(p *project.Project, rootMap []projectroot.RootRef) (*project.Project, error) {
	if p == nil || len(rootMap) == 0 {
		return nil, projectsource.ErrSourceNoRoot
	}
	attached := make(map[string]bool, len(p.Roots))
	for _, r := range p.Roots {
		attached[r.ID] = true
	}
	scoped := *p
	scoped.Outside = project.Root{}
	scoped.Roots = make([]project.Root, 0, len(rootMap))
	for _, r := range rootMap {
		if !attached[r.ID] {
			continue
		}
		scoped.Roots = append(scoped.Roots, project.Root{
			ID:        r.ID,
			Path:      r.Path,
			Label:     r.Label,
			Variable:  r.Variable,
			IsPrimary: r.IsPrimary,
		})
	}
	if len(scoped.Roots) == 0 {
		return nil, projectsource.ErrSourceNoRoot
	}
	return &scoped, nil
}

func hasRoot(p *project.Project, rootID string) bool {
	for _, r := range p.Roots {
		if r.ID == rootID {
			return true
		}
	}
	return false
}

// Failure is the API answer for a worker workspace fault.
type Failure struct {
	Code    wire.ApiErrorCode
	Message string
	Details map[string]any
}

// FailureFor maps a worker workspace fault; ok is false for any other error.
func FailureFor(err error) (Failure, bool) {
	var fault *workerworkspace.Fault
	if errors.As(err, &fault) {
		switch fault.Kind {
		case workerworkspace.FaultNotFound:
			return Failure{Code: wire.ApiErrorCodeWorkerWorkspaceNotFound, Message: "worker workspace not found"}, true
		case workerworkspace.FaultReplaced:
			return Failure{Code: wire.ApiErrorCodeWorkerWorkspaceReplaced, Message: "worker workspace was replaced"}, true
		case workerworkspace.FaultCleared:
			return Failure{Code: wire.ApiErrorCodeWorkerWorkspaceCleared, Message: "worker workspace was cleared to save space", Details: map[string]any{"restorable": true}}, true
		case workerworkspace.FaultGone:
			return Failure{Code: wire.ApiErrorCodeWorkerWorkspaceGone, Message: "worker workspace is no longer available"}, true
		case workerworkspace.FaultVolumeUnavailable:
			return Failure{Code: wire.ApiErrorCodeWorkerWorkspaceVolumeUnavailable, Message: "worker workspace volume is not connected"}, true
		default:
			return Failure{Code: wire.ApiErrorCodeSourceUnavailable, Message: "worker workspace is temporarily unavailable"}, true
		}
	}
	return Failure{}, false
}
