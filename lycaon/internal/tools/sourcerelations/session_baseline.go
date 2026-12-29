package sourcerelations

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
)

// recordedFile is the file at a path now, or the one last deleted from it.
// A deleted file has no version.
type recordedFile struct {
	fileID    string
	versionID string
}

func resolveRecordedFile(ctx context.Context, files tools.SourceFileHistory, projectID string, branch sourcebranch.ID, rootID, relPath string) (recordedFile, error) {
	head, err := files.ResolveHead(ctx, projectID, branch, rootID, relPath)
	if err == nil {
		return recordedFile{fileID: head.FileID, versionID: head.VersionID}, nil
	}
	if !errors.Is(err, sourceledger.ErrHistoryNotFound) {
		return recordedFile{}, err
	}
	deleted, err := files.ResolveDeletedPath(ctx, projectID, branch, rootID, relPath)
	if err != nil {
		return recordedFile{}, err
	}
	return recordedFile{fileID: deleted.FileID}, nil
}

// sessionBaselineVersion is the version the path held when the session's window
// began after floor. It is empty when the path held no file then.
func sessionBaselineVersion(ctx context.Context, files tools.SourceFileHistory, projectID string, branch sourcebranch.ID, rootID, relPath string, floor int64) (string, error) {
	current, err := resolveRecordedFile(ctx, files, projectID, branch, rootID, relPath)
	if err != nil {
		return "", err
	}
	earliest, found, err := files.OldestFileEffectAfterOnBranch(ctx, projectID, branch, current.fileID, floor)
	if err != nil {
		return "", err
	}
	if !found {
		return current.versionID, nil
	}
	return pathBaselineVersion(ctx, files, projectID, branch, rootID, relPath, floor, earliest.BeforeVersionID)
}

// pathBaselineVersion completes the baseline of the file now at relPath, whose
// first change after floor replaced the version before.
func pathBaselineVersion(ctx context.Context, files tools.SourceFileHistory, projectID string, branch sourcebranch.ID, rootID, relPath string, floor int64, before string) (string, error) {
	if before != "" {
		return before, nil
	}
	// A file deleted or moved away leaves its record under its old identity, so
	// a new file here does not prove the path was empty.
	atPath, found, err := files.OldestPathEffectAfterOnBranch(ctx, projectID, branch, rootID, relPath, floor)
	if err != nil || !found {
		return "", err
	}
	return atPath.BeforeVersionID, nil
}
