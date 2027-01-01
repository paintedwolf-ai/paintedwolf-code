package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
)

const MaxOperationCopyBytes int64 = 1 << 30

type operationPlan struct {
	request  OperationRequest
	args     []string
	stage    []string
	refs     map[string]string
	opts     gitexec.Opts
	stashOID string
	// stashEntry is the reflog selector of the entry to drop.
	stashEntry          string
	stashReviewed       []StashEntry
	stashResult         StashResult
	expectedStageBefore operationIndex
}

func planOperation(ctx context.Context, dir string, req OperationRequest) (operationPlan, error) {
	p := operationPlan{request: req, refs: map[string]string{}, opts: hermeticOpts(2 * time.Minute)}
	identity := commitIdentity(ctx, dir)
	identity.Timestamp = time.Now().UTC().Truncate(time.Second)
	p.opts.Identity = &identity
	// Disable implicit effects that the structured request did not name.
	p.opts.ExtraConfig = []string{"submodule.recurse=false", "merge.autoStash=false", "merge.log=false", "merge.branchdesc=false", "commit.cleanup=strip", "rerere.enabled=false", "core.splitIndex=false", "filter.lfs.smudge=", "filter.lfs.process=", "filter.lfs.required=false"}
	if req.Pull {
		p.opts.ReflogAction = pullReflogAction(req)
	}
	if req.Action == "start" {
		req.Action, p.request.Action = "", ""
	}
	actions, known := operationActions[req.Kind]
	if !known {
		return p, operationRefusal(RefusedOperationUnsupported)
	}
	if !slices.Contains(actions, req.Action) {
		return p, operationRefusal(RefusedOperationUnsupported)
	}
	var err error
	switch req.Kind {
	case "checkout":
		switch req.Action {
		case "paths":
			err = p.checkoutPaths(ctx, dir)
		case "detach":
			err = p.detach(ctx, dir)
		case actionStay:
			p.args = []string{"checkout", "--no-recurse-submodules", "HEAD", "--"}
		default:
			err = p.checkout(ctx, dir)
		}
	case "merge":
		err = p.merge(ctx, dir)
	case "stash":
		err = p.stash(ctx, dir)
	case "add":
		err = p.add()
	case "stage":
		err = p.stageEntries()
	case "reset":
		err = p.reset(ctx, dir)
	case "clean":
		err = p.clean()
	case "cherry-pick", "revert", "rebase":
		err = p.sequence(ctx, dir)
	}
	return p, err
}

func (p *operationPlan) pin(ctx context.Context, dir, ref string) (string, error) {
	oid, err := resolveCommit(ctx, dir, ref)
	if err == nil {
		p.refs[ref] = oid
	}
	return oid, err
}

func (p *operationPlan) checkout(ctx context.Context, dir string) error {
	r := p.request
	if r.Branch == "" {
		return operationRefusal(RefusedRevisionRequired)
	}
	if err := validateGitRef(r.Branch, "branch"); err != nil {
		return err
	}
	valid := branchNameShape(r.Branch)
	if !valid && r.Create {
		return fmt.Errorf("'%s' is not a valid branch name", r.Branch)
	}
	if !valid {
		return refRefusal(RefusedBranchMissing, r.Branch)
	}
	ref := "refs/heads/" + r.Branch
	oid, err := ResolveOptionalObject(ctx, dir, ref)
	if err != nil {
		return err
	}
	p.refs[ref] = oid
	if r.Create {
		if oid != "" {
			return refRefusal(RefusedBranchExists, r.Branch)
		}
		start := r.Ref
		if start == "" {
			start = "HEAD"
		}
		oid, err = p.pin(ctx, dir, start)
		if err != nil {
			return err
		}
		p.args = []string{"checkout", "--no-recurse-submodules", "--no-track", "-b", r.Branch, oid, "--"}
	} else {
		if oid == "" {
			return refRefusal(RefusedBranchMissing, r.Branch)
		}
		p.args = []string{"checkout", "--no-recurse-submodules", r.Branch, "--"}
	}
	return nil
}

func (p *operationPlan) merge(ctx context.Context, dir string) error {
	r := p.request
	switch r.Action {
	case "":
		source, err := p.pin(ctx, dir, r.Ref)
		if err != nil {
			return err
		}
		mode := r.Mode
		if mode == "" {
			mode = "ff"
		}
		flags := map[string]string{"ff": "--ff", "ff_only": "--ff-only", "no_ff": "--no-ff"}
		flag, ok := flags[mode]
		if !ok {
			return operationRefusal(RefusedOperationUnsupported)
		}
		message := r.Message
		if message == "" {
			message = "Merge " + r.Ref
		}
		p.args = []string{"merge", flag, "--no-edit", "--no-autostash"}
		if r.NoCommit {
			p.args = append(p.args, "--no-commit")
		}
		p.args = append(p.args, "-m", message, "--end-of-options", source)
	case actionContinue:
		p.stage = r.Paths
		p.args = []string{"commit", "--no-edit"}
		if r.Message != "" {
			p.args = append(p.args, "-m", r.Message)
		}
	case actionAbort:
		p.args = []string{"merge", "--abort"}
	}
	return nil
}

func (p *operationPlan) stash(ctx context.Context, dir string) error {
	r := p.request
	switch r.Action {
	case "save":
		if len(r.Paths) == 0 {
			return operationRefusal(RefusedPathsRequired)
		}
		if len(r.Paths) > DefaultGitCommitMaxPaths {
			return operationRefusal(RefusedPathLimit)
		}
		for _, path := range r.Paths {
			if path == "" || filepath.Clean(path) == "." || filepath.IsAbs(path) || filepath.Clean(path) == ".." || strings.HasPrefix(filepath.Clean(path), ".."+string(filepath.Separator)) {
				return operationRefusal(RefusedPathOutsideRepository, path)
			}
		}
	case "apply", "drop", "pop":
		if r.Ref == "" {
			return operationRefusal(RefusedRevisionRequired)
		}
		oid, err := p.pin(ctx, dir, r.Ref)
		if err != nil {
			return err
		}
		p.stashOID = oid
		// Stashes have an index parent. Ordinary commits are not stash entries.
		if _, err = resolveCommit(ctx, dir, oid+"^2"); err != nil {
			return refRefusal(RefusedStashInvalid, r.Ref)
		}
		if r.Action != "drop" {
			// Status reflects the live index, including unrelated staging.
			p.args = []string{"stash", "apply", "--quiet"}
			if r.ReinstateIndex {
				p.args = append(p.args, "--index")
			}
			p.args = append(p.args, oid)
		}
		if r.Action != "apply" {
			if p.stashEntry, p.stashReviewed, err = stashSelector(ctx, dir, oid, r.Ref); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *operationPlan) run(effect gitstate.Effect, dir string) ([]byte, int, error) {
	if p.request.Kind == "stash" {
		p.stashResult = StashResult{}
		switch p.request.Action {
		case "save":
			return p.runStash(effect, dir)
		case "apply":
			return p.applyStash(effect, dir)
		case "pop":
			return p.popStash(effect, dir)
		case "drop":
			return p.dropStash(effect, dir)
		}
	}
	if len(p.stage) > 0 {
		out, code, err := gitexec.Change(effect, dir, gitAddArgs(p.stage...), p.opts)
		if err != nil || code != 0 {
			return out, code, err
		}
	}
	switch p.request.Kind {
	case "add":
		return gitexec.ChangeTo(effect, dir, p.args, p.opts, io.Discard)
	case "stage":
		return p.runStage(effect, dir)
	}
	return gitexec.Change(effect, dir, p.args, p.opts)
}

func (p *operationPlan) validateRefs(ctx context.Context, dir string) error {
	for ref, expected := range p.refs {
		var current string
		var err error
		if strings.HasPrefix(ref, "refs/heads/") {
			current, err = ResolveOptionalObject(ctx, dir, ref)
			if err != nil {
				return err
			}
		} else {
			current, err = resolveCommit(ctx, dir, ref)
		}
		if err != nil || current != expected {
			return operationRefusal(RefusedRepositoryChanged)
		}
	}
	if p.stashEntry != "" {
		entries, err := readStashes(ctx, dir)
		if err != nil {
			return err
		}
		selector, err := selectStash(entries, p.stashReviewed, p.stashOID, p.request.Ref)
		if err != nil || selector != p.stashEntry {
			return operationRefusal(RefusedRepositoryChanged)
		}
	}
	return nil
}

func stashSelector(ctx context.Context, dir, oid, requested string) (string, []StashEntry, error) {
	entries, err := readStashes(ctx, dir)
	if err != nil {
		return "", nil, err
	}
	selector, err := selectStash(entries, entries, oid, requested)
	return selector, entries, err
}

func selectStash(entries, reviewed []StashEntry, oid, requested string) (string, error) {
	if reviewed == nil || slices.Equal(entries, reviewed) {
		for _, entry := range entries {
			if entry.OID == oid && entry.Ref == requested {
				return entry.Ref, nil
			}
		}
	}
	selector := ""
	for _, entry := range entries {
		if entry.OID != oid {
			continue
		}
		if selector != "" {
			return "", refRefusal(RefusedStashAmbiguous, requested)
		}
		selector = entry.Ref
	}
	if selector == "" {
		return "", refRefusal(RefusedStashMissing, requested)
	}
	return selector, nil
}

// StashEntry keeps an immutable object identity beside the transient reflog selector.
type StashEntry struct {
	Ref     string `json:"ref"`
	OID     string `json:"oid"`
	Subject string `json:"subject"`
}

func (m *Manager) ListStashes(ctx context.Context, dir string, offset, limit int) ([]StashEntry, error) {
	dir, err := repositoryProjectDir(dir)
	if err != nil {
		return nil, err
	}
	if offset < 0 || limit < 1 {
		return nil, operationRefusal(RefusedOperationUnsupported)
	}
	return readStashes(ctx, dir, fmt.Sprintf("--skip=%d", offset), fmt.Sprintf("--max-count=%d", limit))
}

// readStashes with no window reads the whole stash reflog, so selector checks see every entry.
func readStashes(ctx context.Context, dir string, window ...string) ([]StashEntry, error) {
	entries := []StashEntry{}
	oid, err := ResolveOptionalObject(ctx, dir, "refs/stash")
	if err != nil || oid == "" {
		return entries, err
	}
	args := append([]string{"reflog", "show", "--format=%H%x00%gd%x00%gs", "-z"}, window...)
	args = append(args, "refs/stash")
	var fields []string
	err = gitexec.RunRecords(ctx, dir, args, hermeticOpts(0), func(raw []byte) error {
		fields = append(fields, string(raw))
		if len(fields) < 3 {
			return nil
		}
		if !validObjectID(fields[0]) {
			return fmt.Errorf("invalid stash identity")
		}
		entries = append(entries, StashEntry{OID: fields[0], Ref: fields[1], Subject: fields[2]})
		fields = fields[:0]
		return nil
	})
	if err != nil {
		// Another command can empty the list meanwhile.
		if current, resolveErr := ResolveOptionalObject(ctx, dir, "refs/stash"); resolveErr == nil && current == "" {
			return []StashEntry{}, nil
		}
		return nil, err
	}
	if len(fields) != 0 {
		return nil, fmt.Errorf("malformed stash records")
	}
	switch {
	case len(entries) > 0:
		return entries, nil
	case len(window) > 0:
		// The page can lie behind the last entry.
		_, err := readStashes(ctx, dir)
		return entries, err
	default:
		return entries, requireEmptyStashLog(dir)
	}
}

// requireEmptyStashLog confirms that the list has no entry. Git prints nothing
// for a log that it cannot read.
func requireEmptyStashLog(dir string) error {
	repo, err := gitrepo.Discover(dir)
	if err != nil {
		return err
	}
	log, err := readRestoreContent(filepath.Join(repo.CommonDir, "logs", "refs", "stash"))
	if err != nil {
		return fmt.Errorf("read the list of stashes: %w", err)
	}
	if log.Size > 0 {
		return errors.New("the list of stashes is damaged")
	}
	return nil
}
