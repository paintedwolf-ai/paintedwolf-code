package hitl

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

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
	Named  string
	Path   string
	Change FileChangeKind
	// Result is the exact outcome of a prepared change. It is empty when the
	// shown command produces the content.
	Result       string
	RecoveryLoss bool
}

// ShownFile is an action's file as it was when its approval was asked, with the
// revision the person decided on.
type ShownFile struct {
	ActionFile
	Revision string
}

// ShownAction is what an approval showed beyond its reasons. It is taken before
// the card opens; what starts after the answer is compared with it.
type ShownAction struct {
	Files       []ShownFile
	AgentPolicy []AgentPolicyTarget
}

// ActionFiles lists the files an action names, in its order, each with both
// names and its effect.
func (a ProposedAction) ActionFiles() []ActionFile {
	targets, inv := a.FileTargets(), a.Invocation
	files := make([]ActionFile, 0, len(targets))
	for i, target := range targets {
		file := ActionFile{Named: target.Path, Path: inv.shownPath(i, target), Change: target.Change, Result: target.Result, RecoveryLoss: target.RecoveryLoss}
		if file.Change == "" {
			file.Change = FileRead
			if target.Write {
				file.Change = FileContent
			}
		}
		files = append(files, file)
	}
	return files
}

// ShowAction records the files and policy targets of an action as they are now.
func ShowAction(action ProposedAction) ShownAction {
	shown := ShownAction{AgentPolicy: slices.Clone(action.Mutations.AgentPolicy)}
	for _, named := range action.ActionFiles() {
		file := ShownFile{ActionFile: named, Revision: fspath.Revision(named.Path)}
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
	case FileRead, FileContent, FileMetadata, FileStaging, FileNamed:
		return inv.PhysicalFile(i, target.Path)
	}
	return inv.PhysicalFile(i, target.Path)
}

// OnlyFile returns the action with its i-th file alone.
func (a ProposedAction) OnlyFile(i int) ProposedAction {
	inv := a.Invocation
	if targets := inv.NativePathTargets; targets != nil {
		inv.NativePathTargets = targets[min(i, len(targets)):min(i+1, len(targets))]
	}
	if len(inv.ResolvedFiles) == len(inv.Files) {
		inv.ResolvedFiles = inv.ResolvedFiles[i : i+1]
	} else {
		inv.ResolvedFiles = nil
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
		file.Revision = revision
		if !slices.Contains(out, file) {
			out = append(out, file)
		}
	}
	return out
}

// covers reports whether a file still is what was shown. For an action that only
// reads, that is the place, whatever it holds by now.
func (s ShownFile) covers(file ShownFile, onlyReads bool) bool {
	if onlyReads {
		return s.Path == file.Path && (s.Change == FileRead || s.Change == FileNamed)
	}
	if s.Path != file.Path || s.Revision != file.Revision || file.RecoveryLoss && !s.RecoveryLoss {
		return false
	}
	switch {
	case file.Change == FileRead:
		return s.Change == FileRead || s.Change == FileNamed
	case s.Change == file.Change && s.Result == file.Result:
		return true
	case s.Result != "":
		return false
	case s.Change == FileContent || s.Change == FileNamed:
		return file.Change == FileContent || file.Change == FileStaging
	}
	return false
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
	return review.coversReasons(result) && review.coversFiles(result, action.Invocation.OnlyReads)
}

func (review *CurrentActionReview) coversReasons(result *ApprovalResult) bool {
	decision := result.Decision
	gates := decision.Gates()
	if len(gates) == 0 || len(decision.Cited) == 0 || len(review.Cited) == 0 {
		return false
	}
	for _, fact := range decision.Cited {
		if fact.Source == gate.SourceActionFiles {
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
		if !slices.Contains(review.MatchedRules, match) {
			return false
		}
	}
	return true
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
	for _, file := range result.Shown.Files {
		if !slices.ContainsFunc(review.Shown.Files, func(shown ShownFile) bool { return shown.covers(file, onlyReads) }) &&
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

// ProgramReads names the places a yes to this decision opens for the rest of
// the program: those of a card that asks only about ordinary reading outside
// the project. A card with any other reason answers its own action alone.
func ProgramReads(action ProposedAction, decision *gate.Decision) []pathgrant.Path {
	if decision == nil || decision.File == nil {
		return nil
	}
	if action.Invocation.EntryTool == "" && !toolcontract.IsClass(action.Invocation.Tool, toolcontract.ClassProgramExecution) {
		return nil
	}
	for _, reason := range decision.Gates() {
		if reason != api.GateOutsideRootsRead {
			return nil
		}
	}
	for _, target := range append([]gate.FileTarget{*decision.File}, decision.File.Others...) {
		if target.Mode != gate.ModeRead || target.Sensitive || target.ProtectedSubject {
			return nil
		}
	}
	subjects, err := SelectedFileSubjects(action, *decision.File)
	if err != nil {
		return nil
	}
	reads := make([]pathgrant.Path, 0, len(subjects))
	for _, subject := range subjects {
		reads = append(reads, pathgrant.Path{Path: subject.Path, Access: pathgrant.AccessRead, Tree: subject.Folder})
	}
	return reads
}

// HeldRead says why a found file stays out of a result.
type HeldRead struct {
	// Location titles the sensitive place it belongs to; empty when the host
	// refuses the file without naming a place.
	Location string
}

// ReadHolds answers for one call which files it may find but not read, because
// a call that named one would be asked about it or refused.
type ReadHolds struct {
	// Key names the approvals the answers follow from.
	Key string
	// Of judges a read of the file at the canonical path. Named is how a call
	// would name it: relative inside the project, else the path itself.
	Of func(path, named string) (HeldRead, bool)
}
