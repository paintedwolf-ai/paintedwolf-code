package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/repochange"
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
	// Entries are a "stage" operation's exact index changes.
	Entries []IndexEntry
	Review  func(context.Context, []RestoreFile) error
	// BeforeWorktree prepares inputs after ref planning, outside the repository lease.
	BeforeWorktree func(context.Context) error
}

// RepositoryState is observed even when Git reports a failed or partial effect.
type RepositoryState struct {
	Branch    string   `json:"branch"`
	Head      string   `json:"head"`
	Index     string   `json:"index"`
	MergeHead string   `json:"merge_head,omitempty"`
	Conflicts []string `json:"conflicts"`
	Dirty     bool     `json:"dirty"`
	Stash     string   `json:"stash_oid,omitempty"`
	StashLog  string   `json:"stash_log,omitempty"`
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
	Diagnostics   string          `json:"diagnostics,omitempty"`
}

// OperationError is a structured precondition, not a classification of Git stderr.
type OperationError struct {
	Reason string
	Paths  []string
}

func (e *OperationError) Error() string         { return "Git operation precondition: " + e.Reason }
func (e *OperationError) Code() policycode.Code { return policycode.GitOperationPrecondition }

func operationRefusal(reason string, paths ...string) error {
	return &OperationError{Reason: reason, Paths: paths}
}

// Operate releases the lease for review, then revalidates before applying the effect.
func (m *Manager) Operate(ctx context.Context, root string, req OperationRequest) (OperationResult, error) {
	result := OperationResult{Paths: []string{}}
	repo, ok := gitrepo.Discover(root)
	if !ok {
		return result, ErrNotRepository
	}
	if repo.Root != gitrepo.CanonicalDir(root) {
		return result, operationRefusal("repository_root_required")
	}
	deferBeforeWorktree := (req.Kind == "checkout" && req.Action == "paths") || (req.Kind == "reset" && req.Mode == "hard")
	var deferredPrepare func(context.Context) error
	if deferBeforeWorktree && req.BeforeWorktree != nil {
		deferredPrepare = req.BeforeWorktree
		req.BeforeWorktree = nil
	}
	prepared, err := prepareLeasedOperation(ctx, repo, req)
	if err != nil {
		return result, err
	}
	defer func() {
		if prepared != nil {
			prepared.close()
		}
	}()
	result = prepared.result
	if result.Status == OperationFailed {
		return result, nil
	}
	if req.Review != nil {
		if err := req.Review(ctx, prepared.files); err != nil {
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
		if err != nil {
			return result, err
		}
		result = prepared.result
		if result.Status == OperationFailed {
			return result, nil
		}
	}
	return prepared.apply(ctx, repo)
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

func (p *preparedOperation) apply(ctx context.Context, repo gitrepo.Repo) (result OperationResult, err error) {
	result = p.result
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
	finish, err := gitstate.BeginMutation(ctx, repo.Root, result.Paths)
	if err != nil {
		return result, err
	}
	defer func() {
		if historyErr := finish(ctx); historyErr != nil {
			err = errors.Join(err, fmt.Errorf("record Git history: %w", historyErr))
		}
	}()
	result.Attempted = true
	out, code, runErr := p.run(ctx, repo.Root)
	result.ExitCode = code
	result.Diagnostics = string(out)
	if runErr != nil {
		result.Diagnostics = runErr.Error() + "\n" + result.Diagnostics
	}
	// Cancellation can stop Git after it changes state. Observe with a fresh,
	// bounded context so the receipt still tells the user where the repository is.
	observation, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	result.AfterObserved = false
	result.After, err = readRepositoryState(observation, repo.Root)
	notifyRepoChange(observation, repo.Root, repochange.HeadMoved)
	if err != nil {
		return result, fmt.Errorf("effect attempted; final Git state unavailable: %w", err)
	}
	result.AfterObserved = true
	result.Status = operationStatus(result.Before, result.After, code, runErr)
	if result.Status.Succeeded() || result.Status == OperationConflicts {
		if result.After.Head != p.expectedState.Head || result.After.Branch != p.expectedState.Branch || result.After.MergeHead != p.expectedState.MergeHead || result.After.Stash != p.expectedState.Stash {
			result.Status = OperationFailed
			result.Diagnostics += "\nGit state differs from the reviewed result."
		}
		if err := p.verifyFiles(observation, repo.Root); err != nil {
			result.Status = OperationFailed
			result.Diagnostics += "\n" + err.Error()
		}
	}
	return result, nil
}

func operationStatus(before, after RepositoryState, code int, err error) OperationStatus {
	if len(after.Conflicts) > 0 {
		return OperationConflicts
	}
	if err != nil || code != 0 {
		return OperationFailed
	}
	if reflect.DeepEqual(before, after) {
		return OperationNoOp
	}
	return OperationCompleted
}

func readRepositoryMetadata(ctx context.Context, dir string) (RepositoryState, error) {
	state := RepositoryState{Conflicts: []string{}}
	repo, _ := gitrepo.Discover(dir)
	headContent, err := readRestoreContent(filepath.Join(repo.GitDir, "HEAD"))
	if err != nil {
		return state, err
	}
	headLine := strings.TrimSpace(string(headContent.Bytes))
	if ref, ok := strings.CutPrefix(headLine, "ref:"); ok {
		ref = strings.TrimSpace(ref)
		state.Branch = strings.TrimPrefix(ref, "refs/heads/")
		loose, _ := readRestoreContent(filepath.Join(repo.CommonDir, filepath.FromSlash(ref)))
		if oid := strings.TrimSpace(string(loose.Bytes)); validObjectID(oid) {
			state.Head = oid
		} else if oid, packedErr := resolvePackedRef(repo.CommonDir, ref); packedErr == nil && validObjectID(oid) {
			state.Head = oid
		} else if packed, _ := readRestoreContent(filepath.Join(repo.CommonDir, "packed-refs")); loose.Exists || bytes.Contains(packed.Bytes, []byte(ref)) {
			state.Head, err = ResolveOptionalObject(ctx, dir, "HEAD^{commit}")
		}
	} else if validObjectID(headLine) {
		state.Head = headLine
	} else {
		state.Head, err = ResolveOptionalObject(ctx, dir, "HEAD^{commit}")
	}
	if err != nil {
		return state, err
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
	stashRef, _ := readRestoreContent(filepath.Join(repo.CommonDir, "refs", "stash"))
	if oid := strings.TrimSpace(string(stashRef.Bytes)); validObjectID(oid) {
		state.Stash = oid
	} else if oid, packedErr := resolvePackedRef(repo.CommonDir, "refs/stash"); packedErr == nil && validObjectID(oid) {
		state.Stash = oid
	} else if packed, _ := readRestoreContent(filepath.Join(repo.CommonDir, "packed-refs")); stashLog.Exists || stashRef.Exists || bytes.Contains(packed.Bytes, []byte("refs/stash")) {
		state.Stash, err = ResolveOptionalObject(ctx, dir, "refs/stash")
		if err != nil {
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
	raw, err := restoreGit(ctx, dir, hermeticOpts(0), "status", "--porcelain=v1", "-z", "--untracked-files=all")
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
			break
		}
	}
	return state, string(raw), err
}

// ResolveOptionalObject reads an object selector. An absent selector returns
// an empty identity; failures other than Git's exact absence status remain errors.
func ResolveOptionalObject(ctx context.Context, dir, ref string) (string, error) {
	if ctx.Err() == nil {
		oid, handled, err := resolveOptionalObjectFast(ctx, dir, ref)
		if err != nil {
			return "", err
		}
		if handled {
			return oid, nil
		}
	}
	out, code, err := gitexec.Run(ctx, dir, []string{"rev-parse", "--verify", "--quiet", "--end-of-options", ref}, hermeticOpts(0))
	if err != nil {
		return "", err
	}
	if code == 1 {
		return "", nil
	}
	if code != 0 {
		return "", fmt.Errorf("resolve Git selector failed: %s", out)
	}
	oid := strings.TrimSpace(string(out))
	if !validObjectID(oid) {
		return "", fmt.Errorf("malformed Git selector identity")
	}
	return oid, nil
}

func resolveOptionalObjectFast(ctx context.Context, dir, ref string) (string, bool, error) {
	base, commitOnly := strings.CutSuffix(ref, "^{commit}")
	if base == "HEAD" {
		if state, err := readRepositoryMetadata(ctx, dir); err == nil && validObjectID(state.Head) {
			kind, _, ok, lErr := readLooseGitObject(dir, state.Head)
			if lErr != nil {
				return "", false, lErr
			}
			if ok && kind == "commit" {
				return state.Head, true, nil
			}
		}
		return "", false, nil
	}
	if validObjectID(base) {
		kind, _, ok, lErr := readLooseGitObject(dir, base)
		if lErr != nil {
			return "", false, lErr
		}
		if ok && (!commitOnly || kind == "commit") {
			return base, true, nil
		}
		return "", false, nil
	}
	if strings.HasPrefix(base, "refs/") && !strings.Contains(base, "..") {
		repo, ok := gitrepo.Discover(dir)
		if !ok || repo.CommonDir == "" {
			return "", false, nil
		}
		looseGit, _ := readRestoreContent(filepath.Join(repo.GitDir, filepath.FromSlash(base)))
		looseCommon, _ := readRestoreContent(filepath.Join(repo.CommonDir, filepath.FromSlash(base)))
		oid := strings.TrimSpace(string(looseGit.Bytes))
		if !validObjectID(oid) {
			oid = strings.TrimSpace(string(looseCommon.Bytes))
		}
		if !validObjectID(oid) {
			oid, _ = resolvePackedRef(repo.CommonDir, base)
		}
		if validObjectID(oid) {
			kind, _, ok, lErr := readLooseGitObject(dir, oid)
			if lErr != nil {
				return "", false, lErr
			}
			if ok && (!commitOnly || kind == "commit") {
				return oid, true, nil
			}
			return "", false, nil
		}
		packed, _ := readRestoreContent(filepath.Join(repo.CommonDir, "packed-refs"))
		if !looseGit.Exists && !looseCommon.Exists && !bytes.Contains(packed.Bytes, []byte(base)) {
			return "", true, nil
		}
	}
	return "", false, nil
}

func gitPaths(ctx context.Context, dir string, args ...string) ([]string, error) {
	paths := []string{}
	err := gitexec.RunRecords(ctx, dir, args, hermeticOpts(0), func(raw []byte) error {
		p, err := parseRepoPath(raw)
		if err != nil {
			return err
		}
		if filepath.IsAbs(p) || p == ".." || strings.HasPrefix(filepath.Clean(p), ".."+string(filepath.Separator)) {
			return operationRefusal("invalid_repository_path", p)
		}
		paths = append(paths, p)
		return nil
	})
	return paths, err
}
