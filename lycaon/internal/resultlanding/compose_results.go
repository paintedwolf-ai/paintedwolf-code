package resultlanding

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Compose lands open results on the project in turn, as their landings would,
// and writes nothing.
func (s *MergeService) Compose(ctx context.Context, open promotionstate.Open, jobIDs []string) (promotionstate.Composed, error) {
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	r, trial := s.looking(open), composing{chat: openChat(open), identity: sha256.New()}
	var out promotionstate.Composed
	for _, id := range jobIDs {
		result, err := r.composeNext(ctx, &trial, id)
		if err = cmp.Or(ctx.Err(), err); err != nil {
			return promotionstate.Composed{}, err
		}
		out.Results = append(out.Results, result)
	}
	out.ID = "preview-" + hex.EncodeToString(trial.identity.Sum(nil)[:12])
	return out, nil
}

// composing is the project with the results composed so far landed on it.
type composing struct {
	chat     ChatResults
	on       *landings
	project  landedOn
	identity hash.Hash
}

func (r resultReader) composeNext(ctx context.Context, trial *composing, id string) (promotionstate.ComposedResult, error) {
	none := promotionstate.ComposedResult{}
	at := slices.IndexFunc(trial.chat.open.tasks, func(task api.WorkerTask) bool { return task.ID == id })
	if at < 0 {
		return none, &promotionstate.ComposeRefusedError{Reason: promotionstate.ComposeIneligible, JobID: id}
	}
	task := &trial.chat.open.tasks[at]
	_, done, err := r.openWork(ctx, trial.chat, task, func(files []string) ([]string, error) { return files, nil })
	if err != nil {
		return none, refusedCompose(id, err)
	}
	defer done()
	if trial.on == nil {
		if trial.on, err = r.landings(ctx, trial.chat, task); err != nil {
			return none, refusedCompose(id, err)
		}
		trial.project = trial.on.project
	}
	changes, err := trial.on.changes(ctx, task, "", trial.project.landed)
	if err != nil {
		return none, refusedCompose(id, err)
	}
	if held := changes.obstacle; held != nil {
		return none, &promotionstate.ComposeRefusedError{Reason: promotionstate.ComposeBaseBlocked, JobID: held.JobID}
	}
	next, tried, err := trial.on.add(ctx, trial.project, task, changes)
	if err != nil {
		return none, refusedCompose(id, err)
	}
	trial.project = next
	identify(trial.identity, id, changes.manifest, tried.preview)
	return promotionstate.ComposedResult{JobID: id, Lands: tried.verdict.needs == "", Files: composedFiles(changes.manifest, tried, r.taskRootRefs(ctx, task))}, nil
}

func refusedCompose(jobID string, err error) error {
	refused := &promotionstate.ComposeRefusedError{Reason: promotionstate.ComposeUnreadable, JobID: jobID, Err: err}
	if tooLarge := (*checkpoint.CompositionTooLargeError)(nil); errors.As(err, &tooLarge) {
		refused.Reason = promotionstate.ComposeTooLarge
		refused.Count, refused.Limit, refused.Bytes, refused.MaxBytes = tooLarge.Files, tooLarge.Limit.Files, tooLarge.Bytes, tooLarge.Limit.Bytes
	}
	return refused
}

// identify adds one landing to an identity: what the result changes, and what
// it found where it lands.
func identify(identity io.Writer, jobID string, manifest checkpoint.Manifest, preview *checkpoint.PromotionPreview) {
	_, _ = fmt.Fprintf(identity, "result %q\n", jobID)
	for _, e := range manifest.Entries {
		_, _ = fmt.Fprintf(identity, "change %q %q %q %v %q %q %v\n", e.Path.RootID, e.Path.Rel, e.Kind, e.Deleted, e.Final.SHA256, e.Final.LinkTarget, e.Final.Mode)
	}
	for _, key := range slices.Sorted(maps.Keys(preview.TargetObservations)) {
		seen := preview.TargetObservations[key]
		_, _ = fmt.Fprintf(identity, "found %q %q %q %q %q %v\n", key, seen.Kind, seen.SHA256, seen.LinkTarget, seen.DirectorySHA256, seen.Mode)
	}
}

// composedFiles lists the files a result changes. Folders are listed where they
// conflict, and for a result that changes nothing else.
func composedFiles(manifest checkpoint.Manifest, tried triedLanding, roots []projectroot.RootRef) []promotionstate.ComposedFile {
	needs := map[layeredfs.QualifiedPath]overlayplan.Reason{}
	for _, change := range tried.preview.PlannedChanges {
		syntax, path := tried.verdict.syntax, session.QualifyCheckpointPath(change.Path, roots)
		switch {
		case syntax == nil:
		case slices.Contains(syntax.broken, path):
			needs[slashed(change.Path)] = overlayplan.NeedsValidSyntax
		case slices.Contains(syntax.unchecked, path):
			needs[slashed(change.Path)] = overlayplan.NeedsSyntaxCheck
		}
	}
	for _, conflict := range tried.preview.Conflicts {
		needs[slashed(conflict.Path)] = overlayplan.NeedsResolution
	}
	files := session.ManifestChanges(manifest)
	var out []promotionstate.ComposedFile
	for _, c := range files {
		at := layeredfs.QualifiedPath{RootID: c.RootID, Rel: c.Rel}
		out = append(out, promotionstate.ComposedFile{RootID: c.RootID, Rel: c.Rel, Change: string(c.Kind), Needs: needs[at]})
		delete(needs, at)
	}
	for _, entry := range manifest.Entries {
		at := slashed(entry.Path)
		if needs[at] == "" && len(files) > 0 {
			continue
		}
		change := session.ChangeModified
		if entry.Deleted {
			change = session.ChangeDeleted
		} else if entry.Base.Kind == layeredfs.EntryAbsent {
			change = session.ChangeAdded
		}
		out = append(out, promotionstate.ComposedFile{RootID: at.RootID, Rel: at.Rel, Change: string(change), Needs: needs[at]})
	}
	return out
}

func slashed(path layeredfs.QualifiedPath) layeredfs.QualifiedPath {
	path.Rel = filepath.ToSlash(filepath.Clean(path.Rel))
	return path
}
