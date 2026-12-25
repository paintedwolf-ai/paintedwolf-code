package app

import "context"

func (a editorDocumentsAdapter) ReviewedEditStatus(ctx context.Context, project, root, document, operation string) (bool, bool) {
	return a.service.ReviewedEditStatus(ctx, project, root, document, operation)
}
