package gitcmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type fileMutation struct {
	ctx          context.Context
	p            Prepared
	tc           tools.ToolContext
	dir          string
	repo         gitrepo.Repo
	out          *meteredOutput
	stderr       io.Writer
	index        []trackedEntry
	stageScope   []git.ExpectedIndexEntry
	indexHash    string
	blobs        map[string][]byte
	headSnap     string
	headOID      string
	headEntries  map[string]trackedEntry
	status       int
	effects      bool
	indexUnknown bool
	indexChanged bool
	// followed holds the files whose change on disk was reviewed already, while
	// the index takes over that same change.
	followed map[string]bool
}

func readBoundedGitFile(root, rel string, maxBytes int64) ([]byte, error) {
	folder, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = folder.Close() }()
	return gitrepo.ReadFileIn(folder, rel, maxBytes)
}

func currentIndexHash(repo gitrepo.Repo) string {
	if shared, err := filepath.Glob(filepath.Join(repo.GitDir, "sharedindex.*")); err != nil || len(shared) > 0 {
		return ""
	}
	raw, err := readBoundedGitFile(repo.GitDir, "index", 1<<20)
	if err != nil {
		if os.IsNotExist(err) {
			return "absent"
		}
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func removeOperands(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) error {
	if len(bound.Operands()) == 0 {
		return operandInvalid(spec, spec.Name, "at least one PATH")
	}
	return nil
}
func moveOperands(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) error {
	if len(bound.Operands()) < 2 {
		return operandInvalid(spec, spec.Name, "SOURCE ... DESTINATION")
	}
	return nil
}

func runFileMutation(ctx context.Context, p Prepared, tc tools.ToolContext, dir string, repo gitrepo.Repo, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	if p.filesystem == nil {
		return settleMutationError(unsupportedFileForm(p, p.command.spec.Name, "shared filesystem operations"), toolcontract.EffectNone)
	}
	r := &fileMutation{ctx: ctx, p: p, tc: tc, dir: dir, repo: repo, out: out, stderr: stderr}
	var err error
	operands, err := fileOperands(ctx, p, dir, repo.Root)
	if err == nil {
		r.indexHash = currentIndexHash(repo)
		r.index, err = trackedEntries(ctx, p, repo.Root, operands, p.command.spec.Name == "git mv")
	}
	if err == nil {
		scopePaths := make([]string, 0, len(r.index)+len(operands))
		for _, entry := range r.index {
			scopePaths = append(scopePaths, entry.path)
		}
		if p.command.spec.Name == "git mv" {
			scopePaths = append(scopePaths, operands...)
		}
		r.stageScope, err = git.ReadStageScope(ctx, repo.Root, scopePaths...)
	}
	if err == nil {
		if p.command.spec.Name == "git rm" {
			err = r.remove()
		} else {
			err = r.move()
		}
	}
	if err == nil && r.status == 0 {
		err = p.prepareWorktree(ctx)
	}
	certainty := toolcontract.EffectNone
	if r.effects || r.indexChanged {
		certainty = toolcontract.EffectCompleted
	}
	if r.indexUnknown {
		certainty = toolcontract.EffectUnknown
	}
	if err == nil {
		err = out.err
	}
	if err != nil {
		return settleGitError(err, stderr, certainty)
	}
	return toolcontract.ProducerResult{Status: r.status, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: r.status == 0, EffectCertainty: certainty}, nil
}

// reviewRuled settles the path rules for all changes of the command before the
// first of them, and opens what was approved for its steps.
func (r *fileMutation) reviewRuled(changes []native.RuledChange) error {
	tc, err := native.ReviewRuledChanges(r.ctx, r.tc, r.p.filesystem.Revisions.Memory, changes)
	r.tc = tc
	return err
}

// entry is a path of the repository as a place of the change.
func (r *fileMutation) entry(rel string) projectpaths.Resolved {
	return projectpaths.Resolved{Abs: entryAbs(r.repo.Root, rel), ScopeRel: rel, Root: projectroot.RootRef{Path: r.repo.Root}}
}

func (r *fileMutation) fail(code int, format string, args ...any) {
	r.status = code
	writeLine(r.stderr, fmt.Sprintf(format, args...))
}

// The selected index records must remain the records used to compute the
// operation, including across the filesystem review and later index review.
func (r *fileMutation) reviewContext(expected map[string]trackedEntry, check func() error) tools.ToolContext {
	tc := r.tc
	tc.Files.FileChangeReview = func(ctx context.Context, changes []tools.FileChange) error {
		verify := func() error {
			if len(expected) > 0 && (r.indexHash == "" || r.indexChanged || currentIndexHash(r.repo) != r.indexHash) {
				paths := make([]string, 0, len(expected))
				for path := range expected {
					paths = append(paths, path)
				}
				current, err := trackedEntries(ctx, r.p, r.repo.Root, paths, true)
				if err != nil {
					return err
				}
				byPath := map[string]trackedEntry{}
				for _, entry := range current {
					byPath[entry.path] = entry
				}
				for path, entry := range expected {
					got := byPath[path]
					if got.mode != entry.mode || got.oid != entry.oid || got.unmerged != entry.unmerged {
						return &toolrejection.ToolReject{Code: policycode.GitOperationPrecondition, Data: map[string]any{"reason": "repository_changed_during_review", "path": path}}
					}
				}
			}
			if check != nil {
				return check()
			}
			return nil
		}
		if err := verify(); err != nil {
			return err
		}
		// The index follows a file the operation has just had reviewed, so only
		// the other changes raise a question here.
		changes = slices.DeleteFunc(slices.Clone(changes), func(change tools.FileChange) bool {
			rel, err := filepath.Rel(r.repo.Root, change.Path)
			return err == nil && r.followed[filepath.ToSlash(rel)]
		})
		if len(changes) > 0 {
			if err := r.tc.ReviewFileChanges(ctx, changes...); err != nil {
				return err
			}
		}
		return verify()
	}
	return tc
}

func (r *fileMutation) stage(entries []git.IndexEntry, expected map[string]trackedEntry, check func() error) error {
	if len(entries) == 0 {
		return nil
	}
	paths := make([]string, len(entries))
	for i, entry := range entries {
		paths[i] = entry.Path
	}
	result, err := r.p.mutations().Operate(r.ctx, r.reviewContext(expected, check), git.OperationRequest{
		Kind:            "stage",
		Entries:         entries,
		Paths:           paths,
		ExpectedEntries: r.stageScope,
	})
	if result.Attempted && !result.AfterObserved {
		r.indexUnknown = true
	}
	changed := result.Attempted && result.AfterObserved && result.Before.Index != result.After.Index
	r.indexChanged = r.indexChanged || changed
	if err != nil {
		if r.effects {
			writeLine(r.stderr, worktreeWrittenIndexRefusedMessage(paths))
		}
		return err
	}
	if !result.Status.Succeeded() {
		if r.effects {
			writeLine(r.stderr, worktreeWrittenIndexRefusedMessage(paths))
		}
		r.fail(max(result.ExitCode, 1), "%s", result.Diagnostics)
		return nil
	}
	recordStaged(r.p.owners, r.tc.ChatSessionID(), r.repo.Root, paths)
	return nil
}
