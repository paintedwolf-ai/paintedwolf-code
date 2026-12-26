package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// ToolContext copies share one permit, consumed at the launch boundary.
type executionPermit struct {
	mu                                             sync.Mutex
	session, call, action                          string
	boundary                                       string
	arguments                                      string
	processControl, credentialStore, hostExecution bool
	consumed                                       bool
	// stage marks a program stage's permit: the call's card reviewed the
	// program that reaches the stage, so the permit binds the stage's own
	// invocation and the reviewed boundary rather than the call's arguments.
	stage bool
}

type currentActionReview struct {
	mu           sync.Mutex
	session      string
	call         string
	action       string
	effectAction string
	boundary     string
	arguments    string
	review       hitl.CurrentActionReview
}

func invocationMatchesReview(
	tc ToolContext, args map[string]any, req confine.Request,
	session, call, action, boundary, arguments string,
) bool {
	if arguments != executionArgumentsDigest(args) {
		return false
	}
	if tc.Effects.CanonicalArgs != nil && arguments != executionArgumentsDigest(tc.Effects.CanonicalArgs) {
		return false
	}
	return boundary == ExecutionBoundaryDigest(req) &&
		session == tc.Identity.SessionID &&
		call == tc.Identity.ToolCallID &&
		action == tc.Invocation.ID
}

func (p *executionPermit) matchesLocked(tc ToolContext, args map[string]any, req confine.Request) bool {
	if p == nil || p.consumed {
		return false
	}
	if p.stage {
		if p.session != tc.Identity.SessionID || p.call != tc.Identity.ToolCallID ||
			p.action != tc.Invocation.ID || p.boundary != ExecutionBoundaryDigest(req) {
			return false
		}
	} else if !invocationMatchesReview(tc, args, req, p.session, p.call, p.action, p.boundary, p.arguments) {
		return false
	}
	return p.hostExecution == req.HostExecution &&
		p.processControl == req.ProcessControl &&
		p.credentialStore == req.CredentialStore
}

func finalizeExecutionCapability(tc ToolContext, req confine.Request) *toolrejection.ToolReject {
	if !req.HostExecution && !req.ProcessControl && !req.CredentialStore {
		return nil
	}
	permit := tc.Execution.executionPermit
	if permit == nil {
		return &toolrejection.ToolReject{Code: policycode.SandboxExecutionAuthorizationChanged}
	}
	permit.mu.Lock()
	defer permit.mu.Unlock()
	if !permit.matchesLocked(tc, tc.Effects.CanonicalArgs, req) {
		return &toolrejection.ToolReject{Code: policycode.SandboxExecutionAuthorizationChanged}
	}
	permit.consumed = true
	return nil
}

// AuthorizedExecutionCapabilities returns the execution capabilities covered by
// an unconsumed current-call permit matching this invocation and boundary.
func (tc ToolContext) AuthorizedExecutionCapabilities(args map[string]any, req confine.Request) []string {
	if !req.HostExecution && !req.ProcessControl && !req.CredentialStore {
		return nil
	}
	permit := tc.Execution.executionPermit
	if permit == nil {
		return nil
	}
	permit.mu.Lock()
	defer permit.mu.Unlock()
	if !permit.matchesLocked(tc, args, req) {
		return nil
	}
	var out []string
	if permit.hostExecution {
		out = append(out, "host_execution")
	}
	if permit.processControl {
		out = append(out, "process_control")
	}
	if permit.credentialStore {
		out = append(out, "credential_store")
	}
	return out
}

// RecordCurrentActionReview binds what a human checkpoint approved, as it was
// shown, to this invocation's identity, arguments, and confine boundary.
func (tc *ToolContext) RecordCurrentActionReview(
	args map[string]any, req confine.Request, action hitl.ProposedAction, result *hitl.ApprovalResult,
) {
	if tc == nil || result == nil || result.Decision == nil {
		return
	}
	actionKey := hitl.ActionKeyForCurrentReview(action)
	if actionKey == "" {
		return
	}
	var cited []gate.Fact
	var hasExecutionBoundaryFact bool
	for _, fact := range result.Decision.Cited {
		if fact.Key == gate.ExecutionBoundaryFact {
			hasExecutionBoundaryFact = true
			continue
		}
		if !slices.Contains(cited, fact) {
			cited = append(cited, fact)
		}
	}
	var rawSegments []string
	for _, segment := range result.Decision.ReasonSegments() {
		if hasExecutionBoundaryFact && len(segment) > len(api.GateUnobservedChannel) &&
			segment[:len(api.GateUnobservedChannel)+1] == string(api.GateUnobservedChannel)+":" {
			continue
		}
		rawSegments = append(rawSegments, segment)
	}
	segments := uniqueCompactSlice(nil, rawSegments)
	var detections []hitl.DetectionMatch
	for _, detection := range result.Detections {
		detection.CorrelationID = ""
		detections = append(detections, detection)
	}
	matchedRules := uniqueCompactSlice(nil, result.MatchedRules)
	shown := result.Shown
	if !slices.Contains(result.Decision.Gates(), api.GateAgentPolicyChange) {
		shown.AgentPolicy = nil
	}
	boundary, arguments, effectAction := ExecutionBoundaryDigest(req), executionArgumentsDigest(args), tc.EffectActionID()
	if existing := tc.Execution.currentActionReview; existing != nil {
		existing.mu.Lock()
		if existing.session == tc.Identity.SessionID && existing.call == tc.Identity.ToolCallID &&
			existing.action == tc.Invocation.ID && existing.effectAction == effectAction && existing.arguments == arguments {
			existing.boundary, existing.review.ActionKey = boundary, actionKey
			existing.review.Cited = uniqueCompactSlice(existing.review.Cited, cited)
			existing.review.ReasonSegments = uniqueCompactSlice(existing.review.ReasonSegments, segments)
			existing.review.Detections = uniqueCompactSlice(existing.review.Detections, detections)
			existing.review.MatchedRules = uniqueCompactSlice(existing.review.MatchedRules, matchedRules)
			existing.review.Shown.AgentPolicy = uniqueCompactSlice(existing.review.Shown.AgentPolicy, shown.AgentPolicy)
			existing.review.Shown.Files = uniqueCompactSlice(existing.review.Shown.Files, shown.Files)
			existing.mu.Unlock()
			return
		}
		existing.mu.Unlock()
	}
	tc.Execution.currentActionReview = &currentActionReview{
		session: tc.Identity.SessionID, call: tc.Identity.ToolCallID, action: tc.Invocation.ID,
		effectAction: effectAction, boundary: boundary, arguments: arguments,
		review: hitl.CurrentActionReview{
			SessionID: tc.Identity.SessionID, ToolCallID: tc.Identity.ToolCallID,
			InvocationID: tc.Invocation.ID, ActionID: effectAction, ActionKey: actionKey,
			Cited: cited, ReasonSegments: segments, Detections: detections,
			MatchedRules: matchedRules, Shown: hitl.ShownAction{Files: slices.Clone(shown.Files), AgentPolicy: slices.Clone(shown.AgentPolicy)},
		},
	}
}

func uniqueCompactSlice[T comparable](dst, src []T) []T {
	for _, item := range src {
		if !slices.Contains(dst, item) {
			dst = append(dst, item)
		}
	}
	return dst
}

// CurrentActionReview returns the current-call human review receipt when it
// matches this invocation's identity, arguments, and confine boundary.
func (tc ToolContext) CurrentActionReview(args map[string]any, req confine.Request) *hitl.CurrentActionReview {
	r := tc.Execution.currentActionReview
	if r == nil {
		return nil
	}
	if permit := tc.Execution.executionPermit; permit != nil {
		permit.mu.Lock()
		validPermit := permit.matchesLocked(tc, args, req)
		permit.mu.Unlock()
		if !validPermit {
			return nil
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !invocationMatchesReview(tc, args, req, r.session, r.call, r.action, r.boundary, r.arguments) ||
		r.effectAction != tc.EffectActionID() {
		return nil
	}
	out := r.review
	out.Cited = append([]gate.Fact(nil), r.review.Cited...)
	out.ReasonSegments = append([]string(nil), r.review.ReasonSegments...)
	out.Detections = append([]hitl.DetectionMatch(nil), r.review.Detections...)
	out.MatchedRules = append([]hitl.ApprovalRuleMatch(nil), r.review.MatchedRules...)
	out.Shown = hitl.ShownAction{Files: slices.Clone(r.review.Shown.Files), AgentPolicy: slices.Clone(r.review.Shown.AgentPolicy)}
	return &out
}

type ownRevisionsKey struct{}

// ownRevisions holds what one approved call last wrote to each file.
type ownRevisions struct {
	mu     sync.Mutex
	byPath map[string]string
}

// WithOwnRevisions starts recording the content an approved call writes.
func WithOwnRevisions(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownRevisionsKey{}, &ownRevisions{byPath: map[string]string{}})
}

// RecordOwnRevision records content the host wrote for the call.
func RecordOwnRevision(ctx context.Context, path, sha string) {
	own, ok := ctx.Value(ownRevisionsKey{}).(*ownRevisions)
	if !ok || sha == "" {
		return
	}
	own.mu.Lock()
	defer own.mu.Unlock()
	own.byPath[fspath.CanonicalPath(path)] = fspath.ContentRevision(sha)
}

// AcceptOwnRevisions lets the approved command go on from content it wrote
// itself: a file it was shown to change keeps its approval at that revision.
func (tc ToolContext) AcceptOwnRevisions(ctx context.Context) {
	r := tc.Execution.currentActionReview
	own, ok := ctx.Value(ownRevisionsKey{}).(*ownRevisions)
	if r == nil || !ok {
		return
	}
	own.mu.Lock()
	written := maps.Clone(own.byPath)
	own.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.review.Shown.Files = hitl.WithOwnRevisions(r.review.Shown.Files, written)
}

func ExecutionBoundaryDigest(req confine.Request) string {
	// Set order and duplicates do not change the reviewed boundary.
	req.Roots = executionBoundarySet(req.Roots)
	req.GrantedWriteRoots = executionBoundarySet(req.GrantedWriteRoots)
	req.ReadRoots = executionBoundarySet(req.ReadRoots)
	req.ReadDenyPaths = executionBoundarySet(req.ReadDenyPaths)
	req.SocketGrants = executionBoundarySet(req.SocketGrants)
	req.ProtectedWriteGrants = executionBoundarySet(req.ProtectedWriteGrants)
	req.PolicyWriteGrants = executionBoundarySet(req.PolicyWriteGrants)
	req.ProtectedReadGrants = executionBoundarySet(req.ProtectedReadGrants)
	req.DirectIPDeclared = executionBoundarySet(req.DirectIPDeclared)
	req.LocalListenPorts = executionBoundarySet(req.LocalListenPorts)
	req.LoopbackConnectPorts = executionBoundarySet(req.LoopbackConnectPorts)
	raw, err := json.Marshal(req)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func executionArgumentsDigest(args map[string]any) string {
	raw, err := json.Marshal(args)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Request set elements are strings, ports, or concrete path-grant records.
func executionBoundarySet[T comparable](values []T) []T {
	if len(values) == 0 {
		return nil
	}
	out := slices.Clone(values)
	slices.SortFunc(out, func(a, b T) int {
		left, _ := json.Marshal(a)
		right, _ := json.Marshal(b)
		return bytes.Compare(left, right)
	})
	return slices.Compact(out)
}

// StampExecutionApproval binds reviewed authority to this call and launch boundary.
func (tc *ToolContext) StampExecutionApproval(args map[string]any, reviewed hitl.ProposedAction) {
	tc.Execution.executionPermit = &executionPermit{session: tc.Identity.SessionID, call: tc.Identity.ToolCallID, action: tc.Invocation.ID, processControl: tc.Execution.ProcessControl, credentialStore: tc.Execution.CredentialStore, hostExecution: tc.Execution.HostExecution, boundary: reviewed.Execution.ExecutionBoundaryDigest, arguments: executionArgumentsDigest(args)}
}

// HasExecutionApproval reports whether this invocation reached capability review.
func (tc ToolContext) HasExecutionApproval() bool { return tc.Execution.executionPermit != nil }

// ProgramReads holds the places a person allowed one program to read. Its
// commands share it, and it ends with the call that ran the program.
type ProgramReads struct {
	asking chan struct{}

	mu     sync.Mutex
	opened []pathgrant.Path
}

func newProgramReads() *ProgramReads {
	return &ProgramReads{asking: make(chan struct{}, 1)}
}

// Ask waits until no other command of the program has such a question open.
// The caller looks at what was opened meanwhile before it asks its own.
func (r *ProgramReads) Ask(ctx context.Context) (done func(), err error) {
	if r == nil {
		return func() {}, nil
	}
	select {
	case r.asking <- struct{}{}:
		return func() { <-r.asking }, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// Open lets the program's later commands read the places the card named.
func (r *ProgramReads) Open(places []pathgrant.Path) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.opened = append(r.opened, places...)
}

// AdoptProgramReads adds what the program may read by now to this command and
// reports whether that is more than it had.
func (tc *ToolContext) AdoptProgramReads() bool {
	r := tc.Files.ProgramReads
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	access := slices.Clone(tc.Files.ApprovedFileAccess)
	for _, place := range r.opened {
		if !slices.Contains(access, place) {
			access = append(access, place)
		}
	}
	if len(access) == len(tc.Files.ApprovedFileAccess) {
		return false
	}
	tc.Files.ApprovedFileAccess = access
	return true
}
