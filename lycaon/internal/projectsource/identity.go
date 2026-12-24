// Package projectsource observes and changes files under attached project roots.
package projectsource

import (
	"context"
	"io"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
)

type SourceMutationRecorder interface {
	Record(context.Context, sourceledger.RecordInput) error
	RecordBatch(context.Context, []sourceledger.RecordInput) error
	Prepare(context.Context, []sourceledger.RecordInput) (sourceledger.PreparedRecording, error)
}

// SourceHistoryReader resolves the retained states of logical files.
type SourceHistoryReader interface {
	ResolveHead(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (sourceledger.BranchHead, error)
	ResolveHeadByFile(ctx context.Context, projectID string, branch sourcebranch.ID, fileID string) (sourceledger.BranchHead, error)
	ResolveDeletedPath(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (sourceledger.DeletedPath, error)
	ReadRestorableVersion(ctx context.Context, projectID, versionID string) (sourceledger.RestorableVersion, error)
}

type RecoveryStorage interface {
	SweepBlobs(context.Context) error
	HoldRecoveryReferences() func()
	BeginRecovery(context.Context, string, string) (*sourceledger.RecoveryWriter, error)
	CopyRecoveryFile(context.Context, string, io.Writer) error
	WalkRecovery(context.Context, string, string, int64, bool, func(sourceledger.RecoveryEntry) error) error
}

// ProjectSource supplies physical source identity without registry state.
type ProjectSource interface {
	SourceID() string
	SourceRoots() []projectroot.RootRef
	WorkspaceID() string
}

func rootByID(roots []projectroot.RootRef, id string) (projectroot.RootRef, bool) {
	for _, root := range roots {
		if root.ID == id {
			return root, true
		}
	}
	return projectroot.RootRef{}, false
}
