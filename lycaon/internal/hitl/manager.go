package hitl

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// DecisionType is the kind of human decision requested.
type DecisionType string

const (
	DecisionTypeApprove DecisionType = "approve"
)

// DefaultCheckpointTimeout is the unanswered-checkpoint expiry. Elapsed
// checkpoints resolve denied so the turn unblocks.
const DefaultCheckpointTimeout = 24 * time.Hour

// ProposedAction describes what the agent wants to do, structured into cohesive host fact domains.
type ProposedAction struct {
	Invocation   ActionInvocation
	Scope        ActionScope
	Execution    ActionExecution
	Resources    ActionResources
	Mutations    ActionMutations
	Presentation ActionPresentation
	Sockets      ActionSockets
	Egress       ActionEgress
}

// ActionEntry is how a program reached an action.
type ActionEntry struct {
	EntryTool string // the program entry, such as command; tool rules match it too
	Check     bool   // a verify judges the action; rules saved for the verify tool match it
}

// ActionInvocation captures tool invocation facts.
type ActionInvocation struct {
	NativeInputs *NativeActionInputs `json:"-"`
	BoundStages  []toolcontract.ExecutionStage
	Tool         string
	// Row is set for a row change in the host's records.
	Row           *RowOperation
	NativeCommand string // The bound form of Tool, independent of display arguments.
	ActionEntry
	Args  map[string]any
	Files []string
	// EntryFiles and ResolvedFiles are the absolute places of Files, in the
	// same order: the entry a file names, and where a link there leads. A
	// place that is not known is empty.
	EntryFiles    []string
	ResolvedFiles []string
	// Places tells where each of Files lies among the attached folders, in the
	// same order. Content reviews go by it.
	Places []projectroot.FilePlaces `json:"-"`
	// NativePathTargets are the bound command owner's file operands. A present
	// empty slice means the native form has no file operand.
	NativePathTargets []NativePathTarget
	// OnlyReads is the operation's own declaration that it changes nothing and
	// sends nothing.
	OnlyReads bool `json:"-"`
	// CallFiles are the files the call itself names, when this action is a change
	// the call prepared.
	CallFiles []ActionFile `json:"-"`
	// RuledFiles are the files a path rule asks about, each with its access. An
	// exact approval answers for those its own card named.
	RuledFiles []string `json:"-"`
	// ApprovedFileAccess carries exact authority already approved for this invocation.
	ApprovedFileAccess []pathgrant.Path `json:"-"`
	// CurrentActionReview carries the exact reasons approved by a human checkpoint for this invocation.
	CurrentActionReview *CurrentActionReview `json:"-"`
	ToolCallID          string
	ActionID            string
}

// NativePathTarget is one file of an action and what happens to it. A prepared
// change states the change exactly; a launch knows only whether it writes.
type NativePathTarget struct {
	Path string
	// Write marks a file the action writes, replaces, removes or changes the
	// mode of.
	Write bool
	// NamesOnly marks a file whose name and attributes are shown, not its
	// content; for a folder that is what the folder holds.
	NamesOnly bool
	// Change is the prepared change's kind, and Result its exact outcome.
	Change FileChangeKind
	Result string
	// RecoveryLoss marks a prepared removal the host cannot undo.
	RecoveryLoss bool
	// Repositories counts the Git repositories that go with a removed folder.
	Repositories int
	// FoundName marks a file whose name neither the call nor a person chose, such
	// as one that a page suggests.
	FoundName bool
}

// FileTargets pairs every file the action names with whether it writes it. The
// bound operands and the prepared changes decide; for a tool that has neither,
// its contract says whether it writes the paths its arguments name.
func (a ProposedAction) FileTargets() []NativePathTarget {
	if a.Invocation.NativePathTargets != nil {
		return a.Invocation.NativePathTargets
	}
	write := len(a.Mutations.FileChanges) > 0 || toolcontract.WritesDeclaredPaths(a.Invocation.Tool)
	targets := make([]NativePathTarget, 0, len(a.Invocation.Files))
	for _, path := range a.Invocation.Files {
		targets = append(targets, NativePathTarget{Path: path, Write: write})
	}
	return targets
}

// And joins a second change of the same file in one prepared action. A change
// to the file includes staging it.
func (t NativePathTarget) And(next NativePathTarget) NativePathTarget {
	if next.Change != FileStaging {
		t.Change = next.Change
	}
	t.Result += "\n" + next.Result
	t.RecoveryLoss = t.RecoveryLoss || next.RecoveryLoss
	t.Repositories = max(t.Repositories, next.Repositories)
	t.FoundName = t.FoundName || next.FoundName
	return t
}

// addFiles takes over the files of another action with all that is known of them.
func (inv *ActionInvocation) addFiles(from ProposedAction) {
	known := func(paths []string, i int) string {
		if i < len(paths) {
			return paths[i]
		}
		return ""
	}
	for i, target := range from.FileTargets() {
		var places projectroot.FilePlaces
		if i < len(from.Invocation.Places) {
			places = from.Invocation.Places[i]
		}
		inv.NativePathTargets = append(inv.NativePathTargets, target)
		inv.Files = append(inv.Files, target.Path)
		inv.EntryFiles = append(inv.EntryFiles, known(from.Invocation.EntryFiles, i))
		inv.ResolvedFiles = append(inv.ResolvedFiles, known(from.Invocation.ResolvedFiles, i))
		inv.Places = append(inv.Places, places)
	}
}

// OnTargets returns the action on those of its file operands that keep accepts.
func (a ProposedAction) OnTargets(keep func(NativePathTarget) bool) ProposedAction {
	inv := a.Invocation
	targets, files, entries, resolved, places := []NativePathTarget{}, []string{}, []string{}, []string{}, []projectroot.FilePlaces{}
	for i, target := range inv.NativePathTargets {
		if !keep(target) {
			continue
		}
		targets, files = append(targets, target), append(files, target.Path)
		if i < len(inv.EntryFiles) {
			entries = append(entries, inv.EntryFiles[i])
		}
		if i < len(inv.ResolvedFiles) {
			resolved = append(resolved, inv.ResolvedFiles[i])
		}
		if i < len(inv.Places) {
			places = append(places, inv.Places[i])
		}
	}
	inv.NativePathTargets, inv.Files, inv.EntryFiles, inv.ResolvedFiles, inv.Places = targets, files, entries, resolved, places
	a.Invocation = inv
	return a
}

// ActionScope binds an action to its project and session context.
type ActionScope struct {
	ProjectID  string
	ProjectDir string
	// Folders are the project folders of the call. Empty means ProjectDir.
	Folders            []pathrule.Folder
	SessionID          string
	RootSessionID      string
	SessionScratchRoot string
	SessionOutputRoot  string
	GrantedWriteRoots  []string
}

// ChatSession returns the chat that chat-scoped authority belongs to:
// RootSessionID when set, else the action's own SessionID.
func (s ActionScope) ChatSession() string {
	if s.RootSessionID != "" {
		return s.RootSessionID
	}
	return s.SessionID
}

// HasProjectIdentity reports whether the scope carries a project id.
func (s ActionScope) HasProjectIdentity() bool {
	return strings.TrimSpace(s.ProjectID) != ""
}

// ActionExecution captures execution boundaries, process targets, and packages.
type ActionExecution struct {
	Contained                       Contained
	ProcessAccess                   gate.ProcessAccess
	ProcessTargets                  []ApprovalTarget
	ExecutionBoundaryDigest         string
	AuthorizedExecutionCapabilities []string `json:"-"`
	// LaunchChanges are what the call came to reach after it was allowed.
	LaunchChanges    []LaunchChange `json:"-"`
	PackageExecution *packageexec.Execution
}

// ActionResources carries host-resolved policy identity and resource targets.
type ActionResources struct {
	ApprovalCategory     string
	ApprovalSubject      string
	HostResources        []string
	HostResourceFamilies []string
}

// ActionMutations carries pending file and policy mutations.
type ActionMutations struct {
	// RecoveryLoss marks host-observed loss of undo for a prepared removal.
	RecoveryLoss bool `json:"recovery_loss,omitempty"`
	// Repositories counts the Git repositories that go with removed folders.
	Repositories int `json:"repositories,omitempty"`
	// ContentReview marks a prepared file change that a workflow or review rule
	// requires a person to approve.
	ContentReview  bool   `json:"content_review,omitempty"`
	WorkflowReview string `json:"workflow_review,omitempty"`
	FileChanges    []api.ApprovalFileChange
	AgentPolicy    []AgentPolicyTarget
}

// ActionPresentation captures card presentation facts.
type ActionPresentation struct {
	Command string
	// Jobs are the command lines of the session's jobs the action stops.
	Jobs []string
	// FurtherStages names the program whose further stages in this call the
	// answer covers too.
	FurtherStages    string
	PresentationTool string
	EstimatedImpact  string
}

// ActionSockets captures UNIX domain socket grants and authorization facts.
type ActionSockets struct {
	SocketGrants            []confine.SocketGrant
	SocketScopes            map[string]confine.SocketScope
	AuthorizedSocketDigests []string
}

// ActionEgress captures network egress facts.
type ActionEgress struct {
	AuthorizedDirectIP   bool
	DirectIPRequested    bool
	Visibility           string
	DeclaredDestinations []string
}

// ChatSession returns the chat that chat-scoped authority belongs to.
func (a ProposedAction) ChatSession() string {
	return a.Scope.ChatSession()
}

// HasProjectIdentity reports whether the action carries a project id.
func (a ProposedAction) HasProjectIdentity() bool {
	return a.Scope.HasProjectIdentity()
}

// DecisionResult is the human resolution payload.
type DecisionResult struct {
	Approved bool
	// OptionID is the exact plan option selected by the human.
	OptionID string
	Comments string
	// RedactSecrets selects the host-authored plan’s redacted outbound payload.
	RedactSecrets bool
	// TrackSecrets stores detected values and replaces them with capabilities.
	TrackSecrets bool
	// GrantIDs are every reusable authority installed by the selected option.
	// A composed option can install more than one and they revoke as one choice.
	GrantIDs   []string
	GrantScope ApprovalGrantScope
	GrantTitle string
	// PathRungs records the chosen path_rungs for a path_access plan so
	// replayed approvals only succeed when the folder scope also matches.
	PathRungs []int `json:",omitempty"`
}

// FoundFile is a file a call came to without naming it.
type FoundFile struct {
	// Path is canonical. Named is how a call would name the file: relative
	// inside the project, else the path itself.
	Path, Named string
	// Entry is the absolute place the file was found at, which can be a link to
	// Path. Empty means Path.
	Entry string
	// Folder says that a folder lies there.
	Folder bool
}

// HeldRead says why a call may not read a file without an answer. Both are
// empty when the host refuses the file without naming a place.
type HeldRead struct {
	// Location titles the sensitive place the file belongs to.
	Location string
	// Rule is the pattern of the person's path rule that holds it, and Denies
	// says that the rule refuses the file instead of asking.
	Rule   string
	Denies bool
	// Closed says that no question opens it.
	Closed bool
}

// ReadHolds answers for one call which files it may find but not read, because
// a call that named one would be asked about it or refused.
type ReadHolds struct {
	// Key names the rules and approvals the answers follow from.
	Key string
	// Ruled says that path rules can hold a file.
	Ruled bool
	// Of judges a read of one file.
	Of func(FoundFile) (HeldRead, bool)
	// Asks reports a file that a call is asked about by name before it reads or
	// changes it, as long as nobody has answered for that file.
	Asks func(path string, write bool) bool
}

// FileChangeKind says what an action does to a file.
type FileChangeKind string

const (
	FileRead     FileChangeKind = "read"
	FileContent  FileChangeKind = "content"
	FileRemoval  FileChangeKind = "removal"
	FileMove     FileChangeKind = "move"
	FileLink     FileChangeKind = "link"
	FileMetadata FileChangeKind = "metadata"
	FileStaging  FileChangeKind = "staging"
	// FileNamed is a word of the shown command. The command may read the file
	// it names or change its content.
	FileNamed FileChangeKind = "named"
)

// ChangesEntry reports a change of the name itself: what a link there points at
// is neither read nor changed.
func (k FileChangeKind) ChangesEntry() bool {
	return k == FileRemoval || k == FileMove || k == FileLink
}

// ActionFile is one file of an action and what happens to it. Rules, the card
// and its record all read this form.
type ActionFile struct {
	// Named is the path as the action spells it. Path is the physical entry the
	// effect reaches, behind any link on the way.
	Named string
	Path  string
	// Entry is the named entry itself where that is a link and Path is what it
	// leads to. A command that names a link can move or remove the link.
	Entry  string
	Change FileChangeKind
	// Result is the exact outcome of a prepared change. It is empty when the
	// shown command produces the content.
	Result       string
	RecoveryLoss bool
	Repositories int
	FoundName    bool
}

// ShownFile is an action's file as it was when its approval was asked, with the
// revision the person decided on.
type ShownFile struct {
	ActionFile
	Revision string
	// EntryRevision is the revision of the link at Entry.
	EntryRevision string
	// Folder identifies the folder at Path. It is empty for anything else, and
	// where the folder could not be identified.
	Folder string
}

// ShowFile records a file of an action as it is now.
func ShowFile(file ActionFile) ShownFile {
	shown := ShownFile{ActionFile: file, Revision: fspath.Revision(file.Path)}
	if shown.Revision == fspath.FolderRevision {
		shown.Folder, _ = fspath.LastingIdentity(file.Path)
	}
	if file.Entry != "" {
		shown.EntryRevision = fspath.Revision(file.Entry)
	}
	return shown
}

// stillThere reports whether the folder that was shown is the one there now.
func (s ShownFile) stillThere() bool {
	now, err := fspath.LastingIdentity(s.Path)
	return err == nil && s.Folder != "" && now == s.Folder
}

// holds reports whether file lies in the folder that was shown. Path is a real
// place, so what a link in the folder leads to is not in it.
func (s ShownFile) holds(file ShownFile) bool {
	return confine.PathAtOrUnder(file.Path, s.Path) && s.stillThere()
}

// ShownAction is what an approval showed beyond its reasons. It is taken before
// the card opens; what starts after the answer is compared with it.
type ShownAction struct {
	Files       []ShownFile
	AgentPolicy []AgentPolicyTarget
}

// ActionFiles lists the files an invocation names, in its order, each with both
// names and its effect.
func (inv ActionInvocation) ActionFiles() []ActionFile {
	return ProposedAction{Invocation: inv}.ActionFiles()
}

// ActionFiles lists the files an action names, in its order, each with both
// names and its effect.
func (a ProposedAction) ActionFiles() []ActionFile {
	targets, inv := a.FileTargets(), a.Invocation
	files := make([]ActionFile, 0, len(targets))
	for i, target := range targets {
		file := ActionFile{Named: target.Path, Path: inv.shownPath(i, target), Change: target.Change, Result: target.Result, RecoveryLoss: target.RecoveryLoss, Repositories: target.Repositories, FoundName: target.FoundName}
		if file.Change == "" {
			file.Change = FileRead
			if target.Write {
				file.Change = FileContent
			}
		}
		if entry := inv.entryFile(i, target.Path); entry != file.Path && !target.Change.ChangesEntry() {
			file.Entry = entry
		}
		files = append(files, file)
	}
	return files
}

// ShowAction records the files and policy targets of an action as they are now.
func ShowAction(action ProposedAction) ShownAction {
	shown := ShownAction{AgentPolicy: slices.Clone(action.Mutations.AgentPolicy)}
	for _, named := range action.ActionFiles() {
		file := ShowFile(named)
		if !slices.Contains(shown.Files, file) {
			shown.Files = append(shown.Files, file)
		}
	}
	return shown
}

// shownPath is the physical path a change reaches. Removing, moving or linking
// changes the entry itself, never what a link there points at.
func (inv ActionInvocation) shownPath(i int, target NativePathTarget) string {
	if target.Change.ChangesEntry() {
		return fspath.EntryPath(target.Path)
	}
	return inv.PhysicalFile(i, target.Path)
}

// entryFile is the absolute place of the i-th file's own name, or "" when it is
// not known.
func (inv ActionInvocation) entryFile(i int, spelled string) string {
	if len(inv.EntryFiles) == len(inv.Files) && i < len(inv.EntryFiles) && inv.EntryFiles[i] != "" {
		spelled = inv.EntryFiles[i]
	}
	if !filepath.IsAbs(spelled) {
		return ""
	}
	return fspath.EntryPath(spelled)
}

// OnlyFile returns the action with its i-th file alone.
func (a ProposedAction) OnlyFile(i int) ProposedAction {
	inv := a.Invocation
	if targets := inv.NativePathTargets; targets != nil {
		inv.NativePathTargets = targets[min(i, len(targets)):min(i+1, len(targets))]
	}
	if len(inv.EntryFiles) == len(inv.Files) {
		inv.EntryFiles = inv.EntryFiles[i : i+1]
	} else {
		inv.EntryFiles = nil
	}
	if len(inv.ResolvedFiles) == len(inv.Files) {
		inv.ResolvedFiles = inv.ResolvedFiles[i : i+1]
	} else {
		inv.ResolvedFiles = nil
	}
	if len(inv.Places) == len(inv.Files) {
		inv.Places = inv.Places[i : i+1]
	} else {
		inv.Places = nil
	}
	inv.Files = inv.Files[i : i+1]
	a.Invocation = inv
	return a
}

// PhysicalFile returns the physical path of the i-th file an invocation names.
// ResolvedFiles lists those paths in the same order, policy writes last.
func (inv ActionInvocation) PhysicalFile(i int, spelled string) string {
	if i < len(inv.ResolvedFiles) && inv.ResolvedFiles[i] != "" {
		return inv.ResolvedFiles[i]
	}
	if canonical := pathgrant.Canonical(spelled); canonical != "" {
		return canonical
	}
	return spelled
}

// WithOwnRevisions adds, for each file a shown command changes, the revision
// the command itself last wrote. A prepared change stands for one content only.
func WithOwnRevisions(files []ShownFile, written map[string]string) []ShownFile {
	out := slices.Clone(files)
	for _, file := range files {
		revision, ok := written[file.Path]
		if !ok || file.Result != "" || file.Change != FileContent && file.Change != FileNamed {
			continue
		}
		file.Revision, file.Folder = revision, ""
		if !slices.Contains(out, file) {
			out = append(out, file)
		}
	}
	return out
}

// isFolderOver reports whether the shown command names a folder that stands for
// file: one it reads there, or one it creates. Replacing or removing a file that
// exists is another question, because the card did not show that file.
func (s ShownFile) isFolderOver(file ShownFile) bool {
	return s.Result == "" && (s.Revision == fspath.FolderRevision && s.stillThere() || s.Revision == fspath.AbsentRevision) &&
		s.Path != file.Path && confine.PathAtOrUnder(file.Path, s.Path) &&
		(file.Change == FileRead || file.Revision == fspath.AbsentRevision)
}

// covers reports whether a file still is what was shown. For an action that only
// reads, that is the place, whatever it holds by now.
func (s ShownFile) covers(file ShownFile, onlyReads bool) bool {
	if s.Entry != "" && s.Entry == file.Path && file.Change.ChangesEntry() {
		s.Path, s.Revision, s.Folder = s.Entry, s.EntryRevision, ""
	}
	inFolder := s.isFolderOver(file)
	if inFolder {
		s.Path, s.Revision = file.Path, file.Revision
	}
	if onlyReads {
		return s.Path == file.Path && (s.Change == FileRead || s.Change == FileNamed)
	}
	if s.Path != file.Path || s.Revision != file.Revision || !inFolder && s.Revision == fspath.FolderRevision && !s.stillThere() || file.RecoveryLoss && !s.RecoveryLoss || file.Repositories > s.Repositories {
		return false
	}
	switch {
	case file.Change == FileRead:
		// A change is worked out from the content the file has now.
		return s.Change == FileRead || s.Change == FileNamed || !inFolder && s.Change == FileContent && s.Result == ""
	case s.Change == file.Change && s.Result == file.Result:
		return true
	case s.Result != "":
		return false
	case s.Change == FileRead:
		// Staging puts the content that was read into the index.
		return file.Change == FileStaging && !inFolder
	case s.Change == FileContent || s.Change == FileNamed:
		return file.Change == FileContent || file.Change == FileMetadata || file.Change == FileStaging ||
			!inFolder && (file.Change == FileRemoval || file.Change == FileMove)
	}
	return false
}

// CallFolderFor returns the folder the call itself names as a destination and
// that stands for a file its prepared change creates there.
func (inv ActionInvocation) CallFolderFor(named string) (string, bool) {
	for _, target := range inv.ActionFiles() {
		if strings.TrimSpace(target.Named) != named || target.Change == FileRead {
			continue
		}
		file := ShowFile(target)
		for _, own := range inv.CallFiles {
			folder := ShowFile(own)
			if folder.isFolderOver(file) && folder.covers(file, false) {
				return folder.Path, true
			}
		}
	}
	return "", false
}

// CurrentActionReview records the exact policy reasons and subjects reviewed
// and approved by a human checkpoint for the current invocation.
type CurrentActionReview struct {
	SessionID      string
	ToolCallID     string
	InvocationID   string
	ActionID       string
	ActionKey      string
	Cited          []gate.Fact
	ReasonSegments []string
	Detections     []DetectionMatch
	MatchedRules   []ApprovalRuleMatch
	// CommandRules are the rules about the command itself that an answer about
	// the whole command settled.
	CommandRules []ApprovalRuleMatch
	// Shown is what the approvals of this invocation showed, never what a later
	// step turned out to do.
	Shown ShownAction
}

// ActionKeyForCurrentReview returns the action identity for current-call review
// matching; ExecutionBoundaryDigest is verified separately against confine.Request.
func ActionKeyForCurrentReview(action ProposedAction) string {
	action.Execution.ExecutionBoundaryDigest = ""
	return GrantKey(action).String()
}

// CurrentActionReviewCovers reports whether the current invocation's human
// review already covers every reason, rule and file of the evaluated result.
func CurrentActionReviewCovers(action ProposedAction, result *ApprovalResult) bool {
	review := action.Invocation.CurrentActionReview
	if review == nil || result == nil || result.Decision == nil {
		return false
	}
	if review.SessionID == "" || review.SessionID != action.Scope.SessionID ||
		review.ActionID != action.Invocation.ActionID {
		return false
	}
	actionKey := ActionKeyForCurrentReview(action)
	if actionKey == "" || review.ActionKey != actionKey {
		return false
	}
	return review.coversReasons(result) && (review.coversCommand(result) || review.coversFiles(result, action.Invocation.OnlyReads))
}

func (review *CurrentActionReview) coversReasons(result *ApprovalResult) bool {
	decision := result.Decision
	gates := decision.Gates()
	if len(gates) == 0 || len(decision.Cited) == 0 || len(review.Cited) == 0 {
		return false
	}
	for _, fact := range decision.Cited {
		// A path rule asks once about a file of a command, whether the command
		// reads or changes it; coversFiles compares what happens to the file.
		if fact.Source == gate.SourceActionFiles ||
			fact.Source == gate.SourceApprovalRules && (fact.Key == gate.FactKeyFilePath || fact.Key == gate.FactKeyFileMode) {
			continue
		}
		if fact.IsExecutionBoundary() || !slices.Contains(review.Cited, fact) {
			return false
		}
	}
	segments := decision.ReasonSegments()
	if strings.TrimSpace(decision.ReasonKey) != "" && len(segments) == 0 {
		return false
	}
	for _, segment := range segments {
		// A filesystem reason names a folder; its facts name each file.
		if reason, ok := gate.ParseReasonSegment(segment); ok && gate.IsFilesystem(reason.Gate) {
			continue
		}
		if !slices.Contains(review.ReasonSegments, segment) {
			return false
		}
	}
	if len(result.Detections) == 0 && slices.Contains(gates, api.GateAuthorityMisuse) {
		return false
	}
	for _, detection := range result.Detections {
		if !slices.ContainsFunc(review.Detections, detection.sameRule) {
			return false
		}
	}
	for _, match := range result.MatchedRules {
		// A stage and the redirect beside it reach one rule by different tools.
		if !slices.ContainsFunc(review.MatchedRules, func(answered ApprovalRuleMatch) bool {
			return answered.Command == match.Command && answered.SameRule(match)
		}) {
			return false
		}
	}
	return true
}

// coversCommand reports whether only rules about the command itself ask, and it
// was answered. A rule of the person about the command concerns no file, so its
// answer holds for each one a stage changes. A rule about a program holds for the
// files its card showed, and a detection for those and for what lies in a folder
// among them.
func (review *CurrentActionReview) coversCommand(result *ApprovalResult) bool {
	if len(result.MatchedRules) == 0 && slices.Contains(result.Decision.Gates(), api.GateUserRule) {
		return false
	}
	if slices.Contains(result.Decision.Gates(), api.GateAuthorityMisuse) && slices.ContainsFunc(result.Shown.Files, func(file ShownFile) bool {
		return !slices.ContainsFunc(review.Shown.Files, func(shown ShownFile) bool { return shown.covers(file, false) || shown.holds(file) })
	}) {
		return false
	}
	return !slices.ContainsFunc(result.Decision.Gates(), func(asks api.ApprovalGate) bool {
		return asks != api.GateUserRule && asks != api.GateAuthorityMisuse
	}) && !slices.ContainsFunc(result.Decision.Cited, func(fact gate.Fact) bool {
		return fact.Key == gate.FactKeyFilePath && fact.Source != gate.SourceActionFiles && fact.Source != gate.SourceApprovalRules
	}) && !slices.ContainsFunc(result.MatchedRules, func(match ApprovalRuleMatch) bool {
		return !slices.Contains(review.CommandRules, match)
	})
}

// sameRule ignores the correlation id, which only groups related alerts.
func (m DetectionMatch) sameRule(other DetectionMatch) bool {
	m.CorrelationID, other.CorrelationID = "", ""
	return m == other
}

func (review *CurrentActionReview) coversFiles(result *ApprovalResult, onlyReads bool) bool {
	if slices.Contains(result.Decision.Gates(), api.GateAgentPolicyChange) {
		if len(result.Shown.AgentPolicy) == 0 {
			return false
		}
		for _, target := range result.Shown.AgentPolicy {
			if !slices.Contains(review.Shown.AgentPolicy, target) {
				return false
			}
		}
	}
	// What an action reads decides what it writes or sends. A reason that
	// concerns no file is answered whatever a reading command opens.
	onlyReads = onlyReads && !slices.ContainsFunc(result.Shown.Files, func(file ShownFile) bool { return file.Change != FileRead })
	everyFile := !onlyReads || slices.ContainsFunc(result.Decision.Cited, func(fact gate.Fact) bool {
		return fact.Key == gate.FactKeyFilePath && fact.Source != gate.SourceActionFiles
	})
	// Nobody saw a found name when they allowed its folder, so what concerns the
	// file itself is still to be asked.
	aboutFile := slices.ContainsFunc(result.Decision.Gates(), gate.IsFilesystem) || slices.ContainsFunc(result.MatchedRules, func(match ApprovalRuleMatch) bool {
		return match.Category == string(ApprovalGrantCategoryPath)
	})
	for _, file := range result.Shown.Files {
		if !slices.ContainsFunc(review.Shown.Files, func(shown ShownFile) bool {
			return shown.covers(file, onlyReads) && (shown.Path == file.Path || !file.FoundName || !aboutFile)
		}) &&
			(everyFile || asksAboutFile(result.Decision, file.Path)) {
			return false
		}
	}
	return true
}

// asksAboutFile reports whether a filesystem reason of decision names path.
func asksAboutFile(decision *gate.Decision, path string) bool {
	if decision.File == nil {
		return false
	}
	return slices.ContainsFunc(append([]gate.FileTarget{*decision.File}, decision.File.Others...), func(target gate.FileTarget) bool {
		return target.Path == path || target.ResolvedPath == path || pathgrant.Canonical(target.Path) == path
	})
}

const contentReviewSkipDay = 24 * time.Hour

// ContentReviewTarget identifies one reviewed file of a project.
type ContentReviewTarget struct {
	// RootID is the attached folder holding the file. Without one, Path is absolute.
	RootID string `json:"root_id,omitempty"`
	Path   string `json:"path"`
}

// Same reports whether both name one file on a volume that folds case or not.
func (t ContentReviewTarget) Same(other ContentReviewTarget, foldsCase bool) bool {
	if t.Path == "" || t.RootID != other.RootID {
		return false
	}
	return t.Path == other.Path || (foldsCase && fspath.FoldName(t.Path) == fspath.FoldName(other.Path))
}

// ContentReviewSkip leaves one file out of the review settings until its end.
type ContentReviewSkip struct {
	ID string
	ContentReviewTarget
	// EndsAt is nil when the skip has no end.
	EndsAt *time.Time
}

func newContentReviewSkip(target ContentReviewTarget, duration api.ContentReviewSkipDuration, now time.Time) (*ContentReviewSkip, error) {
	if target.Path == "" {
		return nil, ErrContentApplySelectionInvalid
	}
	skip := &ContentReviewSkip{ID: uuid.NewString(), ContentReviewTarget: target}
	switch duration {
	case api.ContentReviewSkipDay:
		end := now.Add(contentReviewSkipDay)
		skip.EndsAt = &end
	case api.ContentReviewSkipAlways:
	default:
		return nil, ErrContentApplySelectionInvalid
	}
	return skip, nil
}

func storeContentReviewSkipTx(ctx context.Context, q *db.Queries, projectID string, skip ContentReviewSkip, now time.Time) error {
	if err := q.ClearContentReviewSkip(ctx, db.ClearContentReviewSkipParams{
		ProjectID: projectID, RootID: skip.RootID, Path: skip.Path, Now: timelayout.Format(now),
	}); err != nil {
		return fmt.Errorf("replace content review skip: %w", err)
	}
	row := db.InsertContentReviewSkipParams{
		ID: skip.ID, ProjectID: projectID, RootID: db.NullString(skip.RootID), Path: skip.Path,
	}
	if skip.EndsAt != nil {
		row.EndsAt = db.NullString(timelayout.Format(*skip.EndsAt))
	}
	if err := q.InsertContentReviewSkip(ctx, row); err != nil {
		return fmt.Errorf("store content review skip: %w", err)
	}
	return nil
}

// ContentReviewSkips reads and removes the skips that approvals stored.
type ContentReviewSkips struct{ queries *db.Queries }

// NewContentReviewSkips uses database for the skips of every project.
func NewContentReviewSkips(database db.Handle) *ContentReviewSkips {
	return &ContentReviewSkips{queries: db.New(database)}
}

// List returns the project's skips that have not ended at now.
func (s *ContentReviewSkips) List(ctx context.Context, projectID string, now time.Time) ([]ContentReviewSkip, error) {
	rows, err := s.queries.ListContentReviewSkips(ctx, db.ListContentReviewSkipsParams{ProjectID: projectID, Now: timelayout.Format(now)})
	if err != nil {
		return nil, fmt.Errorf("list content review skips: %w", err)
	}
	out := make([]ContentReviewSkip, 0, len(rows))
	for _, row := range rows {
		skip := ContentReviewSkip{ID: row.ID, ContentReviewTarget: ContentReviewTarget{RootID: row.RootID, Path: row.Path}}
		if row.EndsAt.Valid {
			end, err := time.Parse(timelayout.Layout, row.EndsAt.String)
			if err != nil {
				return nil, fmt.Errorf("content review skip %s end: %w", row.ID, err)
			}
			skip.EndsAt = &end
		}
		out = append(out, skip)
	}
	return out, nil
}

// Remove makes the file ask for review again. Removing a skip twice is no error.
func (s *ContentReviewSkips) Remove(ctx context.Context, projectID, id string) error {
	if err := s.queries.DeleteContentReviewSkip(ctx, db.DeleteContentReviewSkipParams{ProjectID: projectID, ID: id}); err != nil {
		return fmt.Errorf("remove content review skip: %w", err)
	}
	return nil
}
