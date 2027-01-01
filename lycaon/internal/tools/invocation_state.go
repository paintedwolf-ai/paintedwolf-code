package tools

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// BeginInvocation clears inherited reviews and opens one-call capability state.
func (tc *ToolContext) BeginInvocation() {
	tc.Execution.ProcessControl, tc.Execution.CredentialStore, tc.Execution.HostExecution = false, false, false
	tc.Execution.executionPermit = nil
	tc.Execution.observesHost = false
	tc.Execution.HostListing = newHostListing()
	tc.Execution.currentActionReview = nil
	tc.Effects.Secrets = nil
	tc.Files.ApprovedFileAccess = nil
	tc.Files.ProgramReads = newProgramReads()
	tc.Files.PreparedFileAccess = nil
	tc.Files.AnsweredPaths = nil
	tc.Files.ExplicitWriteTargets = nil
	tc.Files.StandingWriteRoots = nil
	tc.Files.PolicyWriteGrants = nil
	tc.Execution.ProcessReview = nil
	tc.Files.FileChangeReview, tc.Files.FileChangeAsks = nil, nil
	tc.Files.FolderQuestion = nil
	tc.Files.FileReadReview, tc.Files.FileAsks = nil, nil
	tc.Files.contentReviews = &contentReviews{}
}

// questionTurn admits one question at a time, so steps of a call that run
// together wait for the first answer instead of asking the same again.
type questionTurn chan struct{}

func newQuestionTurn() questionTurn { return make(questionTurn, 1) }

func (q questionTurn) take(ctx context.Context) (release func(), err error) {
	select {
	case q <- struct{}{}:
		return func() { <-q }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// HostListing holds a person's yes to listing the host's processes for the
// rest of one call. The call and its steps share it; it allows no signals.
type HostListing struct {
	turn     questionTurn
	approved bool
}

func newHostListing() *HostListing { return &HostListing{turn: newQuestionTurn()} }

// Review runs ask, which learns whether the call may already list the host's
// processes and reports whether a person has now allowed it.
func (l *HostListing) Review(ctx context.Context, ask func(approved bool) (bool, error)) error {
	if l == nil {
		_, err := ask(false)
		return err
	}
	release, err := l.turn.take(ctx)
	if err != nil {
		return err
	}
	defer release()
	allowed, err := ask(l.approved)
	l.approved = l.approved || allowed && err == nil
	return err
}

// InheritExecutionApproval issues a child step of the same reviewed program
// call its own one-use permit for the call's approved execution authority,
// bound to the child's execution and to what the person has answered for the call.
func (tc *ToolContext) InheritExecutionApproval(parent ToolContext, executionID string) {
	if !parent.HasExecutionApproval() {
		return
	}
	reviewed := parent.Execution.executionPermit
	reviewed.mu.Lock()
	defer reviewed.mu.Unlock()
	tc.Execution.ProcessControl = parent.Execution.ProcessControl
	tc.Execution.CredentialStore = parent.Execution.CredentialStore
	tc.Execution.HostExecution = parent.Execution.HostExecution
	tc.Execution.executionPermit = &executionPermit{
		session: reviewed.session, call: reviewed.call, action: executionID, launch: reviewed.launch,
		processControl: reviewed.processControl, credentialStore: reviewed.credentialStore, hostExecution: reviewed.hostExecution,
		stage: true,
	}
}

// InheritHostObservation lets a step of a reviewed call see what the call's
// approved process control covers, and share what the call may list. It carries
// no authority to signal.
func (tc *ToolContext) InheritHostObservation(parent ToolContext) {
	tc.Execution.observesHost = parent.ObservesHostProcesses()
	tc.Execution.HostListing = parent.Execution.HostListing
}

// ObservesHostProcesses reports whether this call's approval covers processes
// the session did not start.
func (tc ToolContext) ObservesHostProcesses() bool {
	permit := tc.Execution.executionPermit
	return tc.Execution.observesHost || permit != nil && permit.processControl
}

// HTTPRequestEgressAttribution builds the confine.EgressCommand shared by
// pre-run egress review and in-run hop admission of an http_request call.
func HTTPRequestEgressAttribution(tctx ToolContext) confine.EgressCommand {
	return confine.EgressCommand{
		SessionID:     tctx.Identity.SessionID,
		RootSessionID: tctx.ChatSessionID(),
		ProjectID:     tctx.Identity.ProjectID,
		ProjectDir:    tctx.ActiveRootPath(),
		ToolCallID:    tctx.Identity.ToolCallID,
		Image:         "http_request",
		ToolName:      "http_request",
		ActionID:      tctx.EffectActionID(),
	}
}

// CommandEgressIdentity builds the confine.EgressCommand shared by pre-run
// egress review and in-run command launches so both evaluate identical
// attribution and detection facts.
func CommandEgressIdentity(tctx ToolContext, toolName, commandLine string) confine.EgressCommand {
	identity := confine.EgressCommand{
		OwnedLoopbackPorts: append([]uint16(nil), tctx.Local.OwnedLoopbackPorts...),
		SessionID:          tctx.Identity.SessionID,
		RootSessionID:      tctx.ChatSessionID(),
		ProjectID:          tctx.Identity.ProjectID,
		ProjectDir:         tctx.ActiveRootPath(),
		ToolCallID:         tctx.Identity.ToolCallID,
		ActionID:           tctx.EffectActionID(),
		ToolName:           toolName,
		CommandLine:        commandLine,
	}
	if tctx.Files.PackageExecution != nil {
		identity.DeclaredHosts = append([]string(nil), tctx.Files.PackageExecution.AllowedHosts...)
		identity.ReducedPackageExecution = true
	}
	return identity
}

// RedirectRead is an input redirect or sourced script that no command's own
// review answers for. At places it in the program, and Closed says that the
// call may not open the file yet.
type RedirectRead struct {
	Operator, Path, At string
	Closed             bool
	// ForProgram opens the place for the later commands of the program too.
	ForProgram bool
	Use        toolcontract.ReadUse
}

// ReadUse is what the current operation does with a file it reads.
func (tc ToolContext) ReadUse() toolcontract.ReadUse {
	if tc.Invocation.NativeOperation == nil {
		return toolcontract.ReadUse{}
	}
	return tc.Invocation.NativeOperation.ReadUse()
}

type reviewedInputsKey struct{}

type reviewedInputs struct {
	statement commandsurface.NodeID
	paths     []string
	tc        ToolContext
}

// WithReviewedInputs carries what a command was admitted with to the opening of
// the files its own redirects name.
func WithReviewedInputs(ctx context.Context, statement commandsurface.NodeID, paths []string, tc ToolContext) context.Context {
	if len(paths) == 0 {
		return ctx
	}
	return context.WithValue(ctx, reviewedInputsKey{}, reviewedInputs{statement: statement, paths: paths, tc: tc})
}

// ReviewedInput returns the files the command at statement may use, when its
// review covered path.
func ReviewedInput(ctx context.Context, statement commandsurface.NodeID, path string) (InvocationFiles, bool) {
	inputs, ok := ctx.Value(reviewedInputsKey{}).(reviewedInputs)
	if !ok || inputs.statement != statement || !slices.Contains(inputs.paths, path) {
		return InvocationFiles{}, false
	}
	return inputs.tc.Files, true
}

// ProgramReads holds the places a person allowed one program to read. Its
// commands share it, and it ends with the call that ran the program.
type ProgramReads struct {
	asking chan struct{}

	mu     sync.Mutex
	opened []openedRead
}

// openedRead is one place and, when only the redirect of one group or loop may
// use the answer again, where that stands.
type openedRead struct {
	hitl.ProgramRead
	at string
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
func (r *ProgramReads) Open(places []hitl.ProgramRead) { r.OpenAt(places, "") }

// OpenAt opens the places for the redirect that stands at one group or loop.
func (r *ProgramReads) OpenAt(places []hitl.ProgramRead, at string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, place := range places {
		r.opened = append(r.opened, openedRead{ProgramRead: place, at: at})
	}
}

// Rewritten keeps the answers about a file whose content the host replaced for
// this program. Another file put in its place is not that file.
func (r *ProgramReads) Rewritten(path string) {
	if r == nil {
		return
	}
	path = pathgrant.Canonical(path)
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.opened {
		if r.opened[i].Place.Path == path {
			r.opened[i].ProgramRead = r.opened[i].Again()
		}
	}
}

// AdoptProgramReads adds what the program may read by now to this command and
// reports whether that is more than it had. The answers were about reading: a
// command that sends takes none, and a sensitive file goes only to one that
// declares it reads. at places the redirect of a group or loop, which has no
// such command.
func (f *InvocationFiles) AdoptProgramReads(at string, use toolcontract.ReadUse) bool {
	r := f.ProgramReads
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	access := slices.Clone(f.ApprovedFileAccess)
	for _, place := range r.opened {
		if place.at != "" && place.at != at || slices.ContainsFunc(access, place.Place.Equal) {
			continue
		}
		if use.MaySend && (place.at == "" || place.at != at) {
			continue
		}
		if place.Sensitive && place.at == "" && !use.OnlyReads || !place.Unchanged() {
			continue
		}
		access = append(access, place.Place)
	}
	if len(access) == len(f.ApprovedFileAccess) {
		return false
	}
	f.ApprovedFileAccess = access
	return true
}

// LeftOutRecord collects what the walks of one call left out.
type LeftOutRecord struct {
	mu      sync.Mutex
	paths   map[string]hitl.HeldRead
	commits int
	// copies is set when a copy or an archive lacks what was left out.
	copies bool
}

// Add records one file that a walk left out.
func (r *LeftOutRecord) Add(path string, held hitl.HeldRead) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.paths == nil {
		r.paths = map[string]hitl.HeldRead{}
	}
	r.paths[path] = held
}

// AddCommits records commits left out of a Git history walk.
func (r *LeftOutRecord) AddCommits(count int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commits += count
}

// State puts what was left out on the call's result: files under a path rule by
// name, the others by count and kind. Git's stored objects are named only when
// they are all that a rule kept out. It says nothing when nothing was.
func (r *LeftOutRecord) State(out *ToolInvocationOut) {
	if r == nil || out == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	count, locations := 0, []string{}
	var named, stored []guidance.LeftOutPath
	for _, path := range slices.Sorted(maps.Keys(r.paths)) {
		held := r.paths[path]
		if held.Rule != "" {
			file := guidance.LeftOutPath{Path: path, Rule: held.Rule, Asks: !held.Denies}
			if gitrepo.IsStoredObject(path) {
				stored = append(stored, file)
			} else {
				named = append(named, file)
			}
			continue
		}
		count++
		if held.Location != "" && !slices.Contains(locations, held.Location) {
			locations = append(locations, held.Location)
		}
	}
	if len(named) == 0 {
		named, stored = stored, nil
	}
	out.Facts = out.Facts.WithLeftOut(named...)
	out.Facts.LeftOutMore = out.Facts.LeftOutMore || len(stored) > 0
	slices.Sort(locations)
	if count == 0 && r.commits == 0 && !r.copies {
		return
	}
	out.Facts = out.Facts.WithFeedback(policycode.FilesLeftOut, map[string]any{"left_out_count": count, "left_out_locations": locations, "left_out_commits": r.commits, "copy_lacks_files": r.copies}, nil)
}

// CopyLacks says that a copy or an archive lacks what was left out.
func (r *LeftOutRecord) CopyLacks() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.copies = true
}
