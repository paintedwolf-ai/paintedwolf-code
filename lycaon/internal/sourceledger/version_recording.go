package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/pkg/api"
)

type versionSpec struct {
	FileID, ProjectID, ParentVersionID, DerivedFromVersionID string
	OperationID, RootID, Path, EntryKind, SHA256             string
	State                                                    api.SourceVersionState
	BranchID                                                 sourcebranch.ID
	Object                                                   *db.UpsertSourceBlobObjectParams
	Size                                                     int64
	CaptureQuality                                           string
	// Landing defaults to the working file.
	Landing string
	TS      time.Time
}

func entryState(kind, sha string) api.SourceVersionState {
	if kind == EntryKindDirectory {
		return api.SourceVersionStateDirectory
	}
	if sha == "" {
		return api.SourceVersionStateUnresolved
	}
	if kind == EntryKindLink {
		return api.SourceVersionStateLink
	}
	return api.SourceVersionStateContent
}

func (s *Store) insertVersion(ctx context.Context, q *db.Queries, spec versionSpec, cache *TxBatchCache) (string, error) {
	state := spec.State
	if state == "" {
		state = entryState(spec.EntryKind, spec.SHA256)
	}
	// Retained content and link text require a content identity.
	if (state == api.SourceVersionStateContent || state == api.SourceVersionStateLink) && spec.SHA256 == "" {
		state = api.SourceVersionStateUnresolved
	}
	captureState, captureReason := api.SourceCaptureStateNotApplicable, ""
	switch state {
	case api.SourceVersionStateAbsent, api.SourceVersionStateDirectory:
		// These versions have no content to capture.
	case api.SourceVersionStateContent, api.SourceVersionStateLink:
		captureState = api.SourceCaptureStateMetadataOnly
		captureReason = "content_not_captured"
		if spec.Size > sourceblob.MaxRevisionContentBytes {
			captureReason = "content_too_large"
		}
		if s.contentWithheld(ctx, spec.ProjectID, spec.RootID, spec.Path) {
			break
		}
		if spec.Object != nil {
			if cache == nil || !cache.upsertedBlobs[spec.Object.Sha256] {
				if err := q.UpsertSourceBlobObject(ctx, *spec.Object); err != nil {
					return "", err
				}
				if cache != nil {
					cache.upsertedBlobs[spec.Object.Sha256] = true
				}
			}
			captureState, captureReason, spec.Size = api.SourceCaptureStateStored, "", spec.Object.Size
		} else if object, err := q.GetSourceBlobObject(ctx, spec.SHA256); err == nil {
			captureState, captureReason, spec.Size = api.SourceCaptureStateStored, "", object.Size
		} else if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	case api.SourceVersionStateUnresolved:
		captureState, captureReason = api.SourceCaptureStateMetadataOnly, "state_unresolved"
	case api.SourceVersionStateDirectory, api.SourceVersionStateAbsent:
		// Directory and absent revisions carry no blob.
	}
	// Every retained state advances the source-history clock.
	seq, err := cache.advanceOrdinal(ctx, q, spec.ProjectID)
	if err != nil {
		return "", err
	}
	landing := spec.Landing
	if landing == "" {
		landing = LandingWorkingFile
	}
	id := newID()
	if err := q.InsertSourceVersion(ctx, db.InsertSourceVersionParams{
		Seq: seq,
		ID:  id, FileID: spec.FileID, ProjectID: spec.ProjectID,
		BranchID:             spec.BranchID.String(),
		ParentVersionID:      nullableString(spec.ParentVersionID),
		DerivedFromVersionID: nullableString(spec.DerivedFromVersionID),
		OperationID:          nullableString(spec.OperationID), RootID: spec.RootID, Path: spec.Path,
		State: string(state), ContentSha256: spec.SHA256, ByteSize: spec.Size,
		CaptureState: string(captureState), CaptureReason: captureReason,
		CaptureQuality: spec.CaptureQuality, CreatedTs: spec.TS.Format(time.RFC3339Nano),
		Landing: landing,
	}); err != nil {
		return "", err
	}
	return id, nil
}

func (s *Store) preserveObservedPreimageWithCache(ctx context.Context, q *db.Queries, in preparedRecord, tracked TrackedFile, head *db.SourceBranchHeads, cache *TxBatchCache) (string, error) {
	// Preserve the observed pre-image when it differs from the tracked head.
	preSHA, preSize, preRoot, prePath := in.BeforeSHA256, in.BeforeSize, in.RootID, in.Path
	if in.Op == api.SourceChangeOpRename && in.FromPath != "" {
		preRoot, prePath = in.FromRootID, in.FromPath
		if preSHA == "" {
			preSHA, preSize = in.AfterSHA256, in.AfterSize
		}
	}
	needsPreimage := in.Op != api.SourceChangeOpCreate && tracked.VersionID == ""
	if head != nil && preSHA != "" && head.ContentSha256 != preSHA {
		needsPreimage = true
	}
	if head != nil && in.Op != api.SourceChangeOpCreate {
		previous, err := q.GetSourceVersion(ctx, tracked.VersionID)
		if err != nil {
			return "", err
		}
		if previous.RootID != head.RootID || previous.Path != head.Path || previous.State != head.State {
			needsPreimage = true
			if preSHA == "" && api.SourceVersionState(head.State) != api.SourceVersionStateAbsent {
				preSHA, preSize = head.ContentSha256, previous.ByteSize
			}
		}
	}
	if needsPreimage {
		return s.insertVersion(ctx, q, versionSpec{
			FileID: tracked.FileID, ProjectID: in.ProjectID, BranchID: in.BranchID,
			ParentVersionID:      tracked.VersionID,
			DerivedFromVersionID: in.DerivedFromVersionID,
			RootID:               preRoot, Path: prePath, EntryKind: in.EntryKind,
			SHA256: preSHA, Object: in.objects[preSHA], Size: preSize,
			CaptureQuality: in.CaptureQuality, TS: in.TS,
		}, cache)
	}

	return tracked.VersionID, nil
}
