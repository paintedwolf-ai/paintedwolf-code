package git

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// OperationRequest describes a local repository effect, never arbitrary argv.
type OperationRequest struct {
	Kind   string
	Action string
	Branch string
	Create bool
	Ref    string
	// Refs are further commits a cherry-pick or revert applies in order.
	Refs             []string
	Mode             string
	Message          string
	Paths            []string
	IncludeUntracked bool
	ReinstateIndex   bool
	// NoCommit stops a started merge before its commit, leaving it active.
	NoCommit bool
	// Pull records a merge or rebase as the pull it completes.
	Pull bool
	// EndBisect ends the bisect session once the checkout it returns to is made.
	EndBisect bool
	// Entries are a "stage" operation's exact index changes.
	Entries []IndexEntry
	// ExpectedEntries are the index records from which a "stage" caller
	// computed its changes. A non-nil empty slice asserts no index entries
	// exist in the stage scope; nil is refused.
	ExpectedEntries []ExpectedIndexEntry
	Review          func(context.Context, []RestoreFile) error
	// Approved returns the context for a change that Review let pass, in which Git
	// may read and change these places.
	Approved func(ctx context.Context, reads, writes []string) (context.Context, error)
	// BeforeWorktree prepares inputs after ref planning, outside the repository lease.
	BeforeWorktree func(context.Context) error
	// ReviewSaved checks the files again that lose content once BeforeWorktree
	// has saved unsaved text over them after Review.
	ReviewSaved func(context.Context, []RestoreFile) error
}

func (r OperationRequest) appliesStash() bool {
	return r.Kind == "stash" && (r.Action == "apply" || r.Action == "pop")
}

// RepositoryState is observed even when Git reports a failed or partial effect.
type RepositoryState struct {
	Branch          string   `json:"branch"`
	Head            string   `json:"head"`
	Index           string   `json:"index"`
	MergeHead       string   `json:"merge_head,omitempty"`
	Conflicts       []string `json:"conflicts"`
	ConflictEntries []string `json:"-"`
	Dirty           bool     `json:"dirty"`
	Stash           string   `json:"stash_oid,omitempty"`
	StashLog        string   `json:"stash_log,omitempty"`
}

// OperationStatus is how one Git operation ended.
type OperationStatus string

const (
	OperationCompleted OperationStatus = "completed"
	OperationNoOp      OperationStatus = "no_op"
	OperationConflicts OperationStatus = "conflicts"
	OperationFailed    OperationStatus = "failed"
)

// Succeeded reports an operation that ended as intended, with or without a
// change. Any other value, including one outside the vocabulary, did not.
func (s OperationStatus) Succeeded() bool {
	return s == OperationCompleted || s == OperationNoOp
}

// ObservedEffect classifies what an operation's before and after snapshots
// prove about its repository effect.
type ObservedEffect string

const (
	// ObservedEffectNone means the operation was not attempted or left every
	// tracked repository field unchanged.
	ObservedEffectNone ObservedEffect = "none"
	// ObservedEffectAttempted means only the index digest or worktree dirty bit
	// changed, so something may have been left behind without proving a durable
	// commit, ref, stash, or conflict change.
	ObservedEffectAttempted ObservedEffect = "attempted"
	// ObservedEffectCompleted means durable repository state changed.
	ObservedEffectCompleted ObservedEffect = "completed"
	// ObservedEffectUnknown means the operation was attempted but the post-state
	// could not be observed.
	ObservedEffectUnknown ObservedEffect = "unknown"
)

// OperationResult separates rehearsal refusals from attempted workspace effects.
type OperationResult struct {
	Available     bool            `json:"available"`
	Status        OperationStatus `json:"status"`
	Attempted     bool            `json:"attempted"`
	ExitCode      int             `json:"exit_code"`
	Before        RepositoryState `json:"before"`
	After         RepositoryState `json:"after"`
	AfterObserved bool            `json:"after_observed"`
	Paths         []string        `json:"reviewed_paths"`
	// Changed are the reviewed work-tree files that differ from before, even when
	// the operation failed.
	Changed     []ChangedFile `json:"-"`
	Diagnostics string        `json:"diagnostics,omitempty"`
	// Stash is what a stash operation did once it was attempted.
	Stash           StashResult `json:"-"`
	RehearsalFailed bool        `json:"-"`
}

// Observation distinguishes an unsuccessful rehearsal from an attempt
// whose outcome could not be read in the working tree.
func (r OperationResult) Observation() string {
	switch {
	case r.RehearsalFailed:
		return "rehearsal"
	case r.Attempted && !r.AfterObserved:
		return "unobserved"
	default:
		return ""
	}
}

// ChangedFile is a work-tree file after an operation. Reviewed says that it holds
// exactly the content the operation was reviewed with, and Removed that there is
// no file.
type ChangedFile struct {
	Path              string
	Reviewed, Removed bool
}

// Effect reports what is known about whether this operation changed repository state.
func (r OperationResult) Effect() toolcontract.EffectCertainty {
	if !r.Attempted {
		return toolcontract.EffectNone
	}
	switch r.Status {
	case OperationCompleted, OperationConflicts:
		return toolcontract.EffectCompleted
	case OperationNoOp:
		return toolcontract.EffectNone
	case OperationFailed, "":
	default:
		if !r.AfterObserved {
			if effect, known := r.stashEffect(); known && effect == toolcontract.EffectCompleted {
				return toolcontract.EffectCompleted
			}
		}
		return toolcontract.EffectUnknown
	}
	if !r.AfterObserved {
		if effect, known := r.stashEffect(); known && effect == toolcontract.EffectCompleted {
			return toolcontract.EffectCompleted
		}
		return toolcontract.EffectUnknown
	}
	if durableRepositoryStateChanged(r.Before, r.After) {
		return toolcontract.EffectCompleted
	}
	if effect, known := r.stashEffect(); known {
		return effect
	}
	if r.Before.Index != r.After.Index || r.Before.Dirty != r.After.Dirty {
		return toolcontract.EffectAttempted
	}
	if len(r.Changed) > 0 {
		return toolcontract.EffectUnknown
	}
	if r.Status == "" {
		return toolcontract.EffectUnknown
	}
	return toolcontract.EffectNone
}

func durableRepositoryStateChanged(before, after RepositoryState) bool {
	return before.Head != after.Head ||
		before.Branch != after.Branch ||
		before.MergeHead != after.MergeHead ||
		before.Stash != after.Stash ||
		before.StashLog != after.StashLog ||
		!slices.Equal(before.Conflicts, after.Conflicts) ||
		!slices.Equal(before.ConflictEntries, after.ConflictEntries)
}

func (r OperationResult) stashEffect() (toolcontract.EffectCertainty, bool) {
	switch r.Stash.Step {
	case StashUntouched:
		if r.Stash.PutBack != "" || r.Stash.NotPutBack {
			// Git dropped the entry of another command instead.
			return toolcontract.EffectCompleted, true
		}
		return toolcontract.EffectNone, false
	case StashPartlyApplied, StashApplied, StashDropped:
		return toolcontract.EffectCompleted, true
	case StashStillListed, StashDropUnknown:
		return toolcontract.EffectUnknown, true
	}
	return toolcontract.EffectUnknown, true
}

// ObservedEffect classifies the repository effect observed across Before and
// After. Durable state changes report ObservedEffectCompleted; changes limited
// to Index or Dirty report ObservedEffectAttempted.
func (r OperationResult) ObservedEffect() ObservedEffect {
	if !r.Attempted {
		return ObservedEffectNone
	}
	if !r.AfterObserved {
		return ObservedEffectUnknown
	}
	if durableRepositoryStateChanged(r.Before, r.After) {
		return ObservedEffectCompleted
	}
	if r.Before.Index != r.After.Index || r.Before.Dirty != r.After.Dirty {
		return ObservedEffectAttempted
	}
	return ObservedEffectNone
}

// StateChanged reports whether the observed repository state changed during
// the attempted operation.
func (r OperationResult) StateChanged() bool {
	effect := r.ObservedEffect()
	return effect == ObservedEffectCompleted || effect == ObservedEffectAttempted
}

// NestedGitKind describes what kind of .git entry stands inside a folder that
// a restore would replace with a file.
type NestedGitKind string

const (
	NestedGitDirectory NestedGitKind = "directory"
	NestedGitLink      NestedGitKind = "link"
	NestedGitEntry     NestedGitKind = "entry"
)

// OperationError is a structured precondition, not a classification of Git stderr.
type OperationError struct {
	Reason RefusalReason
	Paths  []string
	// Files counts what a folder holds when that is the reason.
	Files int
	// NestedKind describes the .git entry when Reason is RefusedFolderHoldsRepository.
	NestedKind NestedGitKind
	// Ref is the branch or stash entry the request named, for a refusal about it.
	Ref string
	// Operation is the merge or sequence that is, or is not, under way.
	Operation string
}

func (e *OperationError) Error() string         { return "Git operation precondition: " + string(e.Reason) }
func (e *OperationError) Code() policycode.Code { return policycode.GitOperationPrecondition }

// Data are the facts a refusal is told from.
func (e *OperationError) Data() map[string]any {
	data := map[string]any{
		"reason": string(e.Reason), "paths": e.Paths, "path": strings.Join(e.Paths[:min(len(e.Paths), 80)], ", "),
		"git_ref": e.Ref, "git_operation": e.Operation,
	}
	switch e.Reason {
	case RefusedFolderHoldsRepository:
		if len(e.Paths) >= 2 {
			data["git_replaced_folder"], data["git_nested_repository"] = e.Paths[0], e.Paths[1]
		}
		data["git_nested_repository_is_link"] = e.NestedKind == NestedGitLink
		data["git_nested_repository_is_entry"] = e.NestedKind == NestedGitEntry
	case RefusedFolderHoldsManyFiles:
		if len(e.Paths) >= 1 {
			data["git_replaced_folder"], data["git_replaced_folder_files"], data["max_paths"] = e.Paths[0], e.Files, DefaultGitRestoreMaxPaths
		}
	}
	return data
}

// Refusal is a refusal about paths, or about the repository when it names none.
func Refusal(reason RefusalReason, paths ...string) *OperationError {
	return &OperationError{Reason: reason, Paths: paths}
}

func operationRefusal(reason RefusalReason, paths ...string) error {
	return Refusal(reason, paths...)
}

func refRefusal(reason RefusalReason, ref string) error {
	return &OperationError{Reason: reason, Ref: ref}
}

func stateRefusal(reason RefusalReason, operation string) error {
	return &OperationError{Reason: reason, Operation: operation}
}

// Operate releases the lease for review, then revalidates before applying the effect.
func (m *Manager) Operate(ctx context.Context, root string, req OperationRequest) (OperationResult, error) {
	result := OperationResult{Paths: []string{}}
	repo, err := gitrepo.Discover(root)
	if err != nil {
		return result, err
	}
	if repo.Root != gitrepo.CanonicalDir(root) {
		return result, operationRefusal(RefusedRepositoryRootRequired)
	}
	deferBeforeWorktree := req.overwrites()
	var deferredPrepare func(context.Context) error
	if deferBeforeWorktree && req.BeforeWorktree != nil {
		deferredPrepare = req.BeforeWorktree
		req.BeforeWorktree = nil
	}
	prepared, err := prepareLeasedOperation(ctx, repo, req)
	if prepared == nil {
		return result, err
	}
	defer func() {
		if prepared != nil {
			prepared.close()
		}
	}()
	if err != nil || prepared.result.Status == OperationFailed {
		prepared.result.RehearsalFailed = true
		return prepared.result, err
	}
	// The rehearsal describes the proposed change. Only a live observation
	// can report a completed operation or conflicts in this checkout.
	result = OperationResult{
		Available: prepared.result.Available, Before: prepared.result.Before, Paths: prepared.result.Paths,
		Status: OperationFailed, ExitCode: -1,
	}
	changing := ctx
	if req.Review != nil {
		if err := req.Review(ctx, prepared.files); err != nil {
			return result, err
		}
		if changing, err = openReviewed(ctx, req.Approved, repo.Root, prepared.files, req.Kind == "add"); err != nil {
			return result, err
		}
	}
	if deferredPrepare != nil {
		// Revalidate before saving drafts so a stale precondition detected after
		// review still refuses without saving unsaved editor drafts to disk.
		if err := prepared.validateOutsideApply(ctx, repo); err != nil {
			return result, err
		}
		if err := deferredPrepare(ctx); err != nil {
			return result, err
		}
		prepared.close()
		prepared = nil
		prepared, err = prepareLeasedOperation(ctx, repo, req)
		if prepared == nil {
			return result, err
		}
		if err != nil || prepared.result.Status == OperationFailed {
			prepared.result.RehearsalFailed = true
			return prepared.result, err
		}
		result = OperationResult{
			Available: prepared.result.Available, Before: prepared.result.Before, Paths: prepared.result.Paths,
			Status: OperationFailed, ExitCode: -1,
		}
		if req.ReviewSaved != nil {
			if err := req.ReviewSaved(ctx, prepared.files); err != nil {
				return result, err
			}
		}
	}
	return prepared.apply(ctx, changing, repo, result)
}

func (p *preparedOperation) validateOutsideApply(ctx context.Context, repo gitrepo.Repo) error {
	release, err := gitlease.Repository(ctx, repo.Root)
	if err != nil {
		return err
	}
	defer release()
	if err := p.validate(ctx, repo); err != nil {
		return err
	}
	return p.validateRefs(ctx, repo.Root)
}

func prepareLeasedOperation(ctx context.Context, repo gitrepo.Repo, req OperationRequest) (*preparedOperation, error) {
	release, err := gitlease.Repository(ctx, repo.Root)
	if err != nil {
		return nil, err
	}
	prepare := req.BeforeWorktree
	req.BeforeWorktree = nil
	plan, err := planOperation(ctx, repo.Root, req)
	if err != nil {
		release()
		return nil, err
	}
	if prepare != nil {
		release()
		if err := prepare(ctx); err != nil {
			return nil, err
		}
		release, err = gitlease.Repository(ctx, repo.Root)
		if err != nil {
			return nil, err
		}
		if err := plan.validateRefs(ctx, repo.Root); err != nil {
			release()
			return nil, err
		}
	}
	defer release()
	return prepareOperation(ctx, repo, plan)
}

// apply checks under ctx that the repository is as it was reviewed, and makes the
// change under changing.
func (p *preparedOperation) apply(ctx, changing context.Context, repo gitrepo.Repo, result OperationResult) (OperationResult, error) {
	release, err := gitlease.Repository(ctx, repo.Root)
	if err != nil {
		return result, err
	}
	defer release()
	if err := checkLockedVerify(ctx); err != nil {
		return result, err
	}
	if err := p.validate(ctx, repo); err != nil {
		return result, err
	}
	// Re-resolve branch and stash selectors after review, including a branch that
	// was absent when creating it. Metadata snapshots alone do not cover packed refs.
	if err := p.validateRefs(ctx, repo.Root); err != nil {
		return result, err
	}
	// An ignored file can appear during the review; status does not show it.
	if err := refuseReplacingIgnored(ctx, repo.Root, p.folderWrites()); err != nil {
		return result, err
	}
	effect, finish, err := gitstate.BeginMutation(changing, repo.Root, gitstate.MutationPaths{Known: result.Paths})
	if err != nil {
		return result, err
	}
	defer finish()
	result.Attempted = true
	out, code, runErr := p.run(effect, repo.Root)
	result.ExitCode, result.Stash = code, p.stashResult
	if p.request.appliesStash() && result.Stash.Step == StashUntouched && p.partlyApplied(repo.Root) {
		result.Stash.Step = StashPartlyApplied
	}
	result.Diagnostics = string(out)
	if runErr != nil {
		result.Diagnostics = runErr.Error() + "\n" + result.Diagnostics
	}
	var filesErr error
	result.Changed, filesErr = observeFiles(repo.Root, p.files)
	result.AfterObserved = false
	result.After, err = readRepositoryState(effect, repo.Root)
	notifyRepoChange(effect, repo.Root, repochange.HeadMoved)
	if err != nil {
		return result, fmt.Errorf("effect attempted; final Git state unavailable: %w", err)
	}
	result.AfterObserved = true
	result.Status = operationStatus(result.Before, result.After, code, runErr)
	if result.Status.Succeeded() || result.Status == OperationConflicts {
		if result.After.Head != p.expectedState.Head || result.After.Branch != p.expectedState.Branch || result.After.MergeHead != p.expectedState.MergeHead || p.stashListDiffers(result.After) {
			result.Status = OperationFailed
			result.Diagnostics += "\nGit state differs from the reviewed result."
		}
		if filesErr == nil {
			filesErr = p.verifyIndex(effect, repo.Root)
		}
		if filesErr != nil {
			result.Status = OperationFailed
			result.Diagnostics += "\n" + filesErr.Error()
		}
	}
	if p.request.EndBisect && result.Status.Succeeded() {
		_, err := clearBisect(effect, repo.Root)
		return result, err
	}
	return result, nil
}

// stashListDiffers compares the top of the stash list with the reviewed one. An
// operation on one entry says itself what became of it, and what another command
// stashed meanwhile is no fault of it.
func (p *preparedOperation) stashListDiffers(after RepositoryState) bool {
	if p.request.Kind == "stash" && p.request.Action != "save" {
		return false
	}
	return after.Stash != p.expectedState.Stash
}

func repositoryStateChanged(before, after RepositoryState) bool {
	return durableRepositoryStateChanged(before, after) ||
		before.Index != after.Index ||
		before.Dirty != after.Dirty
}

func operationStatus(before, after RepositoryState, code int, err error) OperationStatus {
	if len(after.Conflicts) > 0 && hasNewOrChangedConflict(before, after) {
		return OperationConflicts
	}
	if err != nil || code != 0 {
		return OperationFailed
	}
	if !repositoryStateChanged(before, after) {
		return OperationNoOp
	}
	return OperationCompleted
}

func hasNewOrChangedConflict(before, after RepositoryState) bool {
	if len(after.ConflictEntries) > 0 {
		for _, entry := range after.ConflictEntries {
			if !slices.Contains(before.ConflictEntries, entry) {
				return true
			}
		}
		return false
	}
	for _, path := range after.Conflicts {
		if !slices.Contains(before.Conflicts, path) {
			return true
		}
	}
	return false
}

func readRepositoryMetadata(ctx context.Context, dir string) (RepositoryState, error) {
	state := RepositoryState{Conflicts: []string{}}
	repo, err := gitrepo.Discover(dir)
	if err != nil {
		return state, err
	}
	branch, head, err := headFromFiles(repo)
	state.Branch = branch
	head, known := fromFiles(head, err)
	state.Head = head
	if !known {
		if state.Head, err = resolveOptionalObjectWithGit(ctx, dir, "HEAD^{commit}"); err != nil {
			return state, err
		}
	}
	index, err := readRestoreContent(filepath.Join(repo.GitDir, "index"))
	if err != nil {
		return state, err
	}
	state.Index = index.SHA256
	merge, err := readRestoreContent(filepath.Join(repo.GitDir, "MERGE_HEAD"))
	if err != nil {
		return state, err
	}
	state.MergeHead = strings.TrimSpace(string(merge.Bytes))
	stashLog, err := readRestoreContent(filepath.Join(repo.CommonDir, "logs", "refs", "stash"))
	if err != nil {
		return state, err
	}
	state.StashLog = stashLog.SHA256
	if state.Stash, known = referenceFromFiles(repo, "refs/stash"); !known {
		if state.Stash, err = resolveOptionalObjectWithGit(ctx, dir, "refs/stash"); err != nil {
			return state, err
		}
	}
	return state, nil
}

func readRepositoryState(ctx context.Context, dir string) (RepositoryState, error) {
	state, _, err := readRepositoryStateAndStatus(ctx, dir)
	return state, err
}

func readRepositoryStateAndStatus(ctx context.Context, dir string) (RepositoryState, string, error) {
	state, err := readRepositoryMetadata(ctx, dir)
	if err != nil {
		return state, "", err
	}
	raw, err := restoreGit(ctx, dir, hermeticOpts(0), gitstate.StatusArgs()...)
	if err != nil {
		return state, "", err
	}
	var parser porcelainParser
	for _, record := range bytes.Split(raw, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		if err := parser.record(record); err != nil {
			return state, "", err
		}
	}
	_, entries, err := parser.finish()
	if err != nil {
		return state, "", err
	}
	state.Dirty = len(entries) > 0
	for _, entry := range entries {
		if entry.status[0] == 'U' || entry.status[1] == 'U' || entry.status == "AA" || entry.status == "DD" {
			state.Conflicts, err = gitPaths(ctx, dir, "diff", "--name-only", "--diff-filter=U", "-z", "--")
			if err == nil {
				state.ConflictEntries, err = gitPaths(ctx, dir, "ls-files", "-u", "-z", "--")
			}
			break
		}
	}
	return state, string(raw), err
}

// untrackedFiles lists files that Git neither tracks nor ignores.
func untrackedFiles() []string { return []string{"ls-files", "--others", "--exclude-standard", "-z"} }

// cachedFiles lists files recorded in the Git index.
func cachedFiles() []string { return []string{"ls-files", "--cached", "-z"} }

// UncommittedPaths returns the files below dir whose content on disk is in no
// commit that HEAD holds, relative to dir. Ignored files are left out.
func UncommittedPaths(ctx context.Context, dir string) (map[string]bool, error) {
	head, err := resolveOptionalObjectWithGit(ctx, dir, "HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	changed := cachedFiles()
	if head != "" {
		changed = []string{"--no-optional-locks", "diff", "--name-only", "--no-renames", "--relative", "-z", head, "--"}
	}
	out := map[string]bool{}
	for _, args := range [][]string{changed, untrackedFiles()} {
		paths, err := gitPaths(ctx, dir, args...)
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			out[path] = true
		}
	}
	return out, nil
}

// UntrackedEntries returns what Git does not track below paths, or anywhere, and
// with ignored only what it ignores. A folder with nothing tracked in it is one
// entry and ends with a slash.
func UntrackedEntries(ctx context.Context, dir string, ignored bool, paths ...string) ([]string, error) {
	args := []string{"--literal-pathspecs", "ls-files", "--others", "--directory", "-z"}
	if ignored {
		args = append(args, "--ignored", "--exclude-standard")
	}
	return gitPaths(ctx, dir, append(append(args, "--"), paths...)...)
}

func gitPaths(ctx context.Context, dir string, args ...string) ([]string, error) {
	paths := []string{}
	err := gitexec.RunRecords(ctx, dir, args, hermeticOpts(0), func(raw []byte) error {
		p, err := parseRepoPath(raw)
		if err != nil {
			return err
		}
		if filepath.IsAbs(p) || p == ".." || strings.HasPrefix(filepath.Clean(p), ".."+string(filepath.Separator)) {
			return operationRefusal(RefusedPathOutsideRepository, p)
		}
		paths = append(paths, p)
		return nil
	})
	return paths, err
}
