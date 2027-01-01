package watchqueries

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/security"
	appsessions "github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/endpointprobe"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Recipients reads who the recipient of a watch is and what it may see now.
// An authority that is nil is an outage: nothing is disclosed without it.
type Recipients struct {
	sessions sessionstore.SessionRepository
	projects *project.SQLRegistry
	agents   profiles.AgentProfileResolver
	matcher  *secretmatch.Matcher
	boundary *sandbox.Boundary
	manager  *session.Host
}

func NewRecipients(storage *persistence.Runtime, sessions *appsessions.Runtime, host execution.Runtime, screening *security.Runtime, agents profiles.AgentProfileResolver) *Recipients {
	recipients := &Recipients{projects: storage.Projects, agents: agents}
	if storage.Sessions != nil {
		recipients.sessions = storage.Sessions.Sessions
	}
	if sessions != nil {
		recipients.manager = sessions.Manager
	}
	if host.Host != nil {
		recipients.boundary = host.Host.Boundary
	}
	if screening != nil {
		recipients.matcher = screening.Matcher
	}
	return recipients
}

// screen redacts what a watch keeps. Without the authority nothing is kept.
func (r *Recipients) screen(ctx context.Context, text string) (string, error) {
	if r.matcher == nil {
		return "", queryengine.ErrScreeningUnavailable
	}
	return r.matcher.RedactString(ctx, text), nil
}

// route resolves who the recipient is and what it may see now: its session,
// profile, workspace, project roots and record rules. An authority that cannot
// be read is an outage, one that is gone is a revocation, and the stored
// fingerprint is kept in neither case.
func (r *Recipients) route(ctx context.Context, base queryengine.RouteContext) (queryengine.RouteContext, error) {
	if base.SessionID == "" || base.OwnerID == "" {
		return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
	}
	if r.matcher == nil {
		return queryengine.RouteContext{}, fmt.Errorf("%w: screening authority unavailable", queryengine.ErrAuthorityOutage)
	}

	out := base
	out.VisibilityFingerprint = ""

	// 1. Live session: principal, agent/profile, mode/posture, active workspace.
	sess, err := r.session(ctx, base.SessionID)
	if err != nil {
		return queryengine.RouteContext{}, err
	}
	if sess.ProjectID != "" && base.ProjectID != "" && sess.ProjectID != base.ProjectID {
		return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
	}
	if sess.ProjectID != "" {
		out.ProjectID = sess.ProjectID
	}
	if sess.AgentType != "" {
		out.Role = sess.AgentType
	}
	if sess.WorkspaceRootID != "" {
		out.RootID = sess.WorkspaceRootID
	}

	// 2. Live project: roots + root incarnation (RootsGeneration).
	var rootFingerprintParts []string
	if out.ProjectID != "" {
		if r.projects == nil {
			return queryengine.RouteContext{}, fmt.Errorf("%w: project registry unavailable", queryengine.ErrAuthorityOutage)
		}
		proj, pErr := r.projects.Get(ctx, out.ProjectID)
		if pErr != nil {
			if errors.Is(pErr, sql.ErrNoRows) || errors.Is(pErr, project.ErrNotFound) {
				return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
			}
			return queryengine.RouteContext{}, fmt.Errorf("%w: project lookup: %v", queryengine.ErrAuthorityOutage, pErr)
		}
		if proj == nil || proj.ID != out.ProjectID {
			return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
		}
		rootFingerprintParts = append(rootFingerprintParts, "roots_gen="+strconv.Itoa(proj.RootsGeneration))
		rootIDs := make([]string, 0, len(proj.Roots))
		for _, root := range proj.Roots {
			rootIDs = append(rootIDs, root.ID+"="+root.Path)
		}
		slices.Sort(rootIDs)
		rootFingerprintParts = append(rootFingerprintParts, rootIDs...)
	}

	// 3. The same profile grants as a direct read.
	profileID := r.profile(sess, base)
	grantParts, err := r.grants(ctx, sess, profileID, base)
	if err != nil {
		return queryengine.RouteContext{}, err
	}

	// 4. Live screening / redaction generation.
	screenGen := r.matcher.CatalogVersion()

	out.VisibilityFingerprint = computeLiveVisibilityFingerprint(
		out.ProjectID,
		sess.ID,
		sess.OwnerPersonID,
		out.OwnerID,
		out.Role,
		out.RootID,
		sess.WorkspacePath,
		screenGen,
		rootFingerprintParts,
		grantParts,
	)
	if out.VisibilityFingerprint == "" {
		return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
	}
	return out, nil
}

// grants names what an ordinary read of the session may see: the records its
// profile reaches, including the pinned profile, and the files and databases
// that the database access admits. Without its authority nothing is disclosed.
func (r *Recipients) grants(ctx context.Context, sess *wire.Session, profileID string, route queryengine.RouteContext) ([]string, error) {
	if r.boundary == nil {
		return nil, fmt.Errorf("%w: records authority unavailable", queryengine.ErrAuthorityOutage)
	}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			ProjectID: sess.ProjectID, SessionID: sess.ID, Agent: profileID,
			RootSessionID: sess.RootSessionID, ParentSessionID: sess.ParentSessionID,
		},
	}
	if route.OwnerID != sess.ID {
		tc.Identity.WorkerJobID = route.OwnerID
	}
	if r.manager != nil {
		tc.Host.CoordinationOpen = func(ctx context.Context) (bool, error) {
			bound, err := r.toolContext(ctx, sess, route, profileID)
			if err != nil || bound.Host.CoordinationOpen == nil {
				return false, err
			}
			return bound.Host.CoordinationOpen(ctx)
		}
	}
	reach, err := recordaccess.Reach(ctx, tc, r.boundary)
	if err != nil {
		return nil, watchAuthorityError("records profile", err)
	}
	// A run that belongs to one mode is not read under the other.
	root, err := r.sessions.ResolveEffectiveMode(ctx, sess.ID)
	if err != nil {
		return nil, watchAuthorityError("session mode", err)
	}
	readScope, readable, _ := r.boundary.DatabaseAuthority(tools.SandboxScopeContext(ctx, tc), sess.ID, profileID)
	return append(formatReachFingerprintParts(profileID, reach),
		"mode="+string(root.Mode), "databases="+strconv.FormatBool(readable), "read_scope="+readScope), nil
}

func formatReachFingerprintParts(profileID string, reach recordrelations.Reach) []string {
	parts := []string{
		"profile=" + profileID,
		"scope=" + string(reach.CommandScope),
		"cmd_exec=" + strconv.FormatBool(reach.CommandExecution),
		"loopback=" + strconv.FormatBool(reach.LoopbackProbe),
	}
	kinds := make([]string, 0, len(reach.Kinds))
	for k, allowed := range reach.Kinds {
		if allowed {
			kinds = append(kinds, "kind:"+string(k))
		}
	}
	slices.Sort(kinds)
	parts = append(parts, kinds...)

	rootRels := slices.Clone(reach.RootRelations)
	slices.Sort(rootRels)
	for _, r := range rootRels {
		parts = append(parts, "root_rel:"+r)
	}
	for _, name := range slices.Sorted(maps.Keys(reach.Withheld)) {
		parts = append(parts, "withheld:"+string(name))
	}
	return parts
}

func computeLiveVisibilityFingerprint(
	projectID, sessionID, principalID, ownerID, role, workspaceID, workspacePath, screenGen string,
	rootParts, grantParts []string,
) string {
	h := sha256.New()
	for _, part := range []string{
		projectID, sessionID, principalID, ownerID, role, workspaceID, workspacePath, screenGen,
	} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	for _, rp := range rootParts {
		h.Write([]byte(rp))
		h.Write([]byte{0})
	}
	h.Write([]byte{1})
	for _, gp := range grantParts {
		h.Write([]byte(gp))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func routeFromToolContext(tc tools.ToolContext) queryengine.RouteContext {
	ownerID := tc.Identity.WorkerJobID
	if ownerID == "" {
		ownerID = tc.Identity.SessionID
	}
	rootParts := make([]string, 0, len(tc.Source.Roots))
	for _, r := range tc.Source.Roots {
		rootParts = append(rootParts, r.ID+"="+r.Path)
	}
	slices.Sort(rootParts)
	return queryengine.RouteContext{
		ProjectID:             tc.Identity.ProjectID,
		SessionID:             tc.Identity.SessionID,
		OwnerID:               ownerID,
		Role:                  tc.ProfileID(),
		VisibilityFingerprint: computeLiveVisibilityFingerprint(tc.Identity.ProjectID, tc.Identity.SessionID, "", ownerID, tc.ProfileID(), tc.Source.ActiveRootID, tc.ActiveRootPath(), "", rootParts, nil),
		RootID:                tc.Source.ActiveRootID,
		Call: queryengine.CallAuthority{
			ToolCallID:       tc.Identity.ToolCallID,
			EveryLocalPort:   tc.Local.LoopbackConnectGranted && len(tc.Local.LoopbackConnectPorts) == 0,
			ListedLocalPorts: slices.Clone(tc.Local.LoopbackConnectPorts),
		},
	}
}

// endpointReader names who waits for an endpoint, and what its call was approved for.
func endpointReader(tc tools.ToolContext, route queryengine.RouteContext) endpointprobe.Reader {
	return endpointprobe.Reader{
		SessionID: route.SessionID, RootSessionID: tc.ChatSessionID(), OwnerID: route.OwnerID,
		ProjectID: route.ProjectID, ProjectDir: tc.ActiveRootPath(), ToolCallID: route.Call.ToolCallID,
		Approved: endpointprobe.Ports{All: route.Call.EveryLocalPort, Listed: route.Call.ListedLocalPorts},
	}
}

// open builds the recipient's ordinary tool context and read-only
// broker, so record readers, reach and source views have one assembly.
func (r *Recipients) open(ctx context.Context, route queryengine.RouteContext) (*watchSource, error) {
	if r.boundary == nil || r.manager == nil {
		return nil, fmt.Errorf("%w: database owners unavailable", queryengine.ErrAuthorityOutage)
	}
	sess, err := r.session(ctx, route.SessionID)
	if err != nil {
		return nil, err
	}
	profile := r.profile(sess, route)
	tc, err := r.toolContext(ctx, sess, route, profile)
	if err != nil {
		return nil, err
	}
	tc.Source.ReadOnly = true
	if tc.Host.Databases == nil {
		if tc.Host.DatabaseFault != nil {
			return nil, watchAuthorityError("database frame", tc.Host.DatabaseFault)
		}
		if _, visible, _ := r.boundary.DatabaseAuthority(tools.SandboxScopeContext(ctx, tc), sess.ID, profile); !visible {
			return nil, fmt.Errorf("%w: databases withheld", queryengine.ErrAuthorityRevoked)
		}
		return nil, fmt.Errorf("%w: databases unavailable", queryengine.ErrAuthorityOutage)
	}
	return newWatchSource(ctx, tc, r.boundary)
}

// session reads the recipient, separating a deleted session from a store
// that cannot answer now.
func (r *Recipients) session(ctx context.Context, sessionID string) (*wire.Session, error) {
	if r.sessions == nil {
		return nil, fmt.Errorf("%w: session store unavailable", queryengine.ErrAuthorityOutage)
	}
	sess, err := r.sessions.Get(ctx, sessionID)
	if err != nil {
		return nil, watchAuthorityError("session", err)
	}
	if sess == nil || sess.ID != sessionID {
		return nil, queryengine.ErrAuthorityRevoked
	}
	return sess, nil
}

func (r *Recipients) profile(sess *wire.Session, route queryengine.RouteContext) string {
	if sess.AgentType == "" && route.Role != "" {
		return route.Role
	}
	return profiles.ResolveToolProfile(sess, r.agents, "")
}

func (r *Recipients) toolContext(ctx context.Context, sess *wire.Session, route queryengine.RouteContext, profile string) (tools.ToolContext, error) {
	manager := r.manager
	worker := route.OwnerID != sess.ID
	if worker {
		ctx = workercontext.WithJob(ctx, route.OwnerID)
	}
	tc, err := manager.ToolContext.Build(ctx, sess, profile, inject.Machine{ProfileID: profile})
	if err != nil {
		return tools.ToolContext{}, watchAuthorityError("tool context", err)
	}
	if worker {
		tc.Identity.WorkerJobID = route.OwnerID
	}
	if tc, err = manager.Workers.Workspaces.Observe(ctx, sess, tc); err != nil {
		return tools.ToolContext{}, watchAuthorityError("worker workspace", err)
	}
	return tc, nil
}
