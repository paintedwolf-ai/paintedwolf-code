package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Compose lands open results on the project in turn, as their landings would,
// and writes nothing.
func (s *MergeService) Compose(ctx context.Context, of promotionstate.OpenResults, jobIDs []string) (promotionstate.Composed, error) {
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	chat := judgedResults(of)
	var out promotionstate.Composed
	var on *landings
	var project landedOn
	identity := sha256.New()
	for _, id := range jobIDs {
		at := slices.IndexFunc(chat.open.tasks, func(task api.WorkerTask) bool { return task.ID == id })
		if at < 0 {
			return out, &promotionstate.ComposeRefusedError{Reason: promotionstate.ComposeIneligible, JobID: id}
		}
		task := &chat.open.tasks[at]
		_, done, err := s.openWork(ctx, chat, task, func(files []string) ([]string, error) { return files, nil })
		if err != nil {
			return out, refusedCompose(id, err)
		}
		defer done()
		if on == nil {
			if on, err = s.landings(ctx, chat, task); err != nil {
				return out, refusedCompose(id, err)
			}
			project = on.project
		}
		changes, err := on.changes(ctx, task, "", project.landed)
		if err != nil {
			return out, refusedCompose(id, err)
		}
		if held := changes.obstacle; held != nil {
			return out, &promotionstate.ComposeRefusedError{Reason: promotionstate.ComposeBaseBlocked, JobID: held.JobID}
		}
		next, preview, err := on.add(ctx, project, task, changes)
		if err != nil {
			return out, refusedCompose(id, err)
		}
		project = next
		identify(identity, id, changes.manifest, preview)
		out.Results = append(out.Results, promotionstate.ComposedResult{
			JobID: id, Lands: len(preview.Conflicts) == 0, Files: composedFiles(changes.manifest, preview),
		})
	}
	out.ID = "preview-" + hex.EncodeToString(identity.Sum(nil)[:12])
	return out, nil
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

// composedFiles lists the files a result changes. A folder is listed only where
// it conflicts.
func composedFiles(manifest checkpoint.Manifest, preview *checkpoint.PromotionPreview) []promotionstate.ComposedFile {
	conflicts := map[layeredfs.QualifiedPath]bool{}
	for _, conflict := range preview.Conflicts {
		path := conflict.Path
		path.Rel = filepath.ToSlash(filepath.Clean(path.Rel))
		conflicts[path] = true
	}
	var out []promotionstate.ComposedFile
	for _, c := range session.ManifestChanges(manifest) {
		at := layeredfs.QualifiedPath{RootID: c.RootID, Rel: c.Rel}
		out = append(out, promotionstate.ComposedFile{RootID: c.RootID, Rel: c.Rel, Change: string(c.Kind), Conflict: conflicts[at]})
		delete(conflicts, at)
	}
	for path := range conflicts {
		out = append(out, promotionstate.ComposedFile{RootID: path.RootID, Rel: path.Rel, Change: string(session.ChangeUnknown), Conflict: true})
	}
	return out
}
