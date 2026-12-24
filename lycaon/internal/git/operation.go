package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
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
	// AbortConflicts puts the checkout back when a merge conflicts and fails
	// with a MergeConflictError.
	AbortConflicts bool
	// Entries are a "stage" operation's exact index changes.
	Entries []IndexEntry
	// Review decides on every file effect, which a rehearsal finds before the
	// repository changes. An operation nobody reviews is not rehearsed.
	Review func(context.Context, []RestoreFile) error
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

// Failure is the error of an operation Git could not carry out. Conflicts are
// a state of the checkout to work on, which Status names.
func (r OperationResult) Failure() error {
	if r.Status.Succeeded() || r.Status == OperationConflicts {
		return nil
	}
	return fmt.Errorf("git operation ended %s: %s", r.Status, strings.TrimSpace(r.Diagnostics))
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

// Operate plans one local change, reviews it when the request asks for that, and
// applies it under the repository lease with its history. The lease is released
// for the review; the reviewed state is checked again before the effect.
func (m *Manager) Operate(ctx context.Context, root string, req OperationRequest) (OperationResult, error) {
	result := OperationResult{Paths: []string{}}
	repo, ok := gitrepo.Discover(root)
	if !ok {
		return result, ErrNotRepository
	}
	if repo.Root != gitrepo.CanonicalDir(root) {
		return result, operationRefusal("repository_root_required")
	}
	if req.Review == nil {
		return operateDirectly(ctx, repo, req)
	}
	prepared, err := prepareLeasedOperation(ctx, repo, req)
	if err != nil {
		return result, err
	}
	defer prepared.close()
	result = prepared.result
	if result.Status == OperationFailed {
		return result, nil
	}
	if err := req.Review(ctx, prepared.files); err != nil {
		return result, err
	}
	return prepared.apply(ctx, repo)
}

// operateDirectly holds one lease from the caller's check to the effect. The
// files it can change come from Git's own records instead of a rehearsal.
func operateDirectly(ctx context.Context, repo gitrepo.Repo, req OperationRequest) (OperationResult, error) {
	result := OperationResult{Paths: []string{}}
	if req.BeforeWorktree != nil {
		if err := req.BeforeWorktree(ctx); err != nil {
			return result, err
		}
	}
	release, err := gitlease.Repository(ctx, repo.Root)
	if err != nil {
		return result, err
	}
	defer release()
	if err := checkLockedVerify(ctx); err != nil {
		return result, err
	}
	plan, err := planOperation(ctx, repo.Root, req)
	if err != nil {
		return result, err
	}
	p := &preparedOperation{operationPlan: plan, result: result}
	p.result.Available = true
	if p.result.Before, p.status, err = readRepositoryStateAndStatus(ctx, repo.Root); err != nil {
		return p.result, err
	}
	if err := p.checkState(repo); err != nil {
		return p.result, err
	}
	if p.usesPrivateIndex() {
		if err := refuseSparseCheckout(ctx, repo); err != nil {
			return p.result, err
		}
	}
	if p.result.Paths, err = p.affectedPaths(ctx, repo.Root); err != nil {
		return p.result, err
	}
	return p.execute(ctx, repo)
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

func (p *preparedOperation) apply(ctx context.Context, repo gitrepo.Repo) (OperationResult, error) {
	result := p.result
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
	return p.execute(ctx, repo)
}

// execute runs the planned effect inside its history. The caller holds the lease.
func (p *preparedOperation) execute(ctx context.Context, repo gitrepo.Repo) (result OperationResult, err error) {
	result = p.result
	unsaved, err := p.unsavedPaths(ctx, repo.Root)
	if err != nil {
		return result, err
	}
	finish, err := gitstate.BeginMutation(ctx, gitstate.Mutation{Dir: repo.Root, Paths: result.Paths, Unsaved: unsaved})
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
	change := repochange.WorktreeChanged
	if err != nil || result.After.Head != result.Before.Head || result.After.Branch != result.Before.Branch {
		change = repochange.HeadMoved
	}
	notifyRepoChange(observation, repo.Root, change)
	if err != nil {
		return result, fmt.Errorf("effect attempted; final Git state unavailable: %w", err)
	}
	result.AfterObserved = true
	result.Status = operationStatus(result.Before, result.After, code, runErr)
	var conflict *MergeConflictError
	if errors.As(runErr, &conflict) {
		return result, conflict
	}
	if p.rehearsed() && (result.Status.Succeeded() || result.Status == OperationConflicts) {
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
	read, err := parser.finish()
	if err != nil {
		return state, "", err
	}
	codes := slices.Clone(read.unnamed)
	for _, entry := range read.entries {
		codes = append(codes, entry.status)
	}
	state.Dirty = len(codes) > 0
	for _, code := range codes {
		if code[0] == 'U' || code[1] == 'U' || code == "AA" || code == "DD" {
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
