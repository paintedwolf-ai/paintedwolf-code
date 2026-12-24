package app

import "context"

func (a editorDocumentsAdapter) ReviewedEditStatus(ctx context.Context, project, root, id string) (bool, bool) {
	return a.service.ReviewedEditStatus(ctx, project, root, id)
}
