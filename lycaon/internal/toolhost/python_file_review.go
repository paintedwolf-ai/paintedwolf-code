package toolhost

import (
	"context"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

func pythonSettlement(tc tools.ToolContext, door *native.PythonMutationDoor, editor *editorDocumentsBridge, protected *pythonProtectedPaths) portablepython.SettlementOptions {
	return portablepython.SettlementOptions{
		ProjectID: tc.Identity.ProjectID,
		Call: portablepython.SettlementCall{
			ToolCallID: tc.Identity.ToolCallID, MessageID: tc.Identity.MessageID, Profile: tc.ProfileID(), Turn: tc.Identity.UserTurn,
		},
		ReviewFiles: reviewPythonFiles(tc, door, editor, protected),
	}
}

func editsDocument(change pythondocuments.StagedFileMutation) bool {
	return change.Operation == pythonruntime.WorkspaceWrite || change.Operation == pythonruntime.WorkspaceCreate
}

// reviewPythonFiles reviews all file changes of a program in one request. It
// marks a change whose loss can only be accepted by a person: when the review
// passes, that person has.
func reviewPythonFiles(tc tools.ToolContext, door *native.PythonMutationDoor, editor *editorDocumentsBridge, protected *pythonProtectedPaths) func(context.Context, []pythondocuments.StagedFileMutation) (portablepython.FileReview, error) {
	return func(ctx context.Context, changes []pythondocuments.StagedFileMutation) (portablepython.FileReview, error) {
		all, inside, err := door.RepositoryRemovals(ctx, changes)
		if err != nil {
			return portablepython.FileReview{}, err
		}
		var metadata []string
		for i := range changes {
			change := &changes[i]
			if document, ok := change.BaseRevision.Document(); ok && editsDocument(*change) {
				edit, err := editor.preview(ctx, change.Target, document, change.Data)
				if err != nil {
					return portablepython.FileReview{}, err
				}
				all = append(all, edit)
				continue
			}
			described, err := door.Preview(ctx, *change)
			if err != nil {
				return portablepython.FileReview{}, err
			}
			for _, d := range described {
				change.Unrecoverable = change.Unrecoverable || d.RecoveryLoss
				if inside[d.Path] {
					metadata = append(metadata, d.Path)
					if tc.Files.FileAsks == nil || !tc.Files.FileAsks(d.Path, true) {
						continue
					}
				}
				all = append(all, d)
			}
		}
		return portablepython.FileReview{Admit: func(ctx context.Context) error {
			if err := tc.ReviewFileChanges(ctx, all...); err != nil {
				return err
			}
			for _, change := range all {
				protected.review(change.Path, change.FromPath)
			}
			protected.review(metadata...)
			protected.reviewRepositories(metadata...)
			return nil
		}}, nil
	}
}
