package sourcecatalog

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/pagedview"
)

type structuralGenerationCopy struct {
	writer         structuralRecordWriter
	directoryPages *structuralDirectoryPages
	workspace      *structuralCheckpointWorkspace
}

func (copy *structuralGenerationCopy) page(ctx context.Context, from *structuralGeneration, id uint64, depth int) (uint64, error) {
	if id == 0 {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	result, found, err := copy.workspace.beginCopy(ctx, id)
	if err != nil || found {
		return result, err
	}
	if depth > 64 {
		return 0, pagedview.ErrRange
	}
	page, err := from.Read(ctx, id)
	if err != nil {
		return 0, err
	}
	for i := range page.Children {
		page.Children[i].Page, err = copy.page(ctx, from, page.Children[i].Page, depth+1)
		if err != nil {
			return 0, err
		}
	}
	body, err := encodeRangePage(page)
	if err != nil {
		return 0, err
	}
	result, err = copy.writer.writeRecord(ctx, body)
	if err != nil {
		return 0, err
	}
	if err := copy.workspace.finishCopy(ctx, id, result); err != nil {
		return 0, err
	}
	return result, nil
}

// Copy the existing directory tree topology directly. This preserves page
// order and bounds the live directory metadata during both sizing and copy.
func (copy *structuralGenerationCopy) directory(ctx context.Context, from *structuralGeneration, id uint64, depth int) (uint64, error) {
	if id == 0 {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if depth > 64 {
		return 0, pagedview.ErrRange
	}
	result, found, err := copy.workspace.beginCopy(ctx, id)
	if err != nil || found {
		return result, err
	}
	page, err := from.directories.store.Read(ctx, id)
	if err != nil {
		return 0, err
	}
	page.Items = slices.Clone(page.Items)
	page.Children = slices.Clone(page.Children)
	for i := range page.Items {
		d := &page.Items[i].Value
		d.page, err = copy.page(ctx, from, d.page, 0)
		if err != nil {
			return 0, err
		}
	}
	for i := range page.Children {
		c := &page.Children[i]
		c.Page, err = copy.directory(ctx, from, c.Page, depth+1)
		if err != nil {
			return 0, err
		}
	}
	result, err = copy.directoryPages.Write(ctx, 0, page)
	if err != nil {
		return 0, err
	}
	if err := copy.workspace.finishCopy(ctx, id, result); err != nil {
		return 0, err
	}
	return result, nil
}
