package recordrelations

import (
	"context"
	"errors"
	"fmt"
)

// FileText is the whole text of a file of which a read returns lines. Path is
// inside the folder that RootID names.
type FileText struct{ RootID, Path, Text string }

// FileTextShown records that the text of a file reaches the reader of a query.
type FileTextShown func(context.Context, FileText) error

// ShowsFileText names a file whose text is among the rows. A relation that
// declares file_text names each one.
func (r Request) ShowsFileText(file FileText) {
	if r.fileTexts != nil && file.Text != "" {
		*r.fileTexts = append(*r.fileTexts, file)
	}
}

// recordFileText runs before rows with text of files are returned. Without the
// record the read fails: a credential in the text would pass unseen later.
func (r *Readers) recordFileText(ctx context.Context, rel Relation, req Request, rows int) error {
	if rows == 0 || len(rel.FileText) == 0 || !req.Reads(rel.FileText...) {
		return nil
	}
	if r.FileTextShown == nil {
		return fmt.Errorf("%s: %w (FileTextShown is not set)", rel.Name, errFileTextUnrecorded)
	}
	if len(*req.fileTexts) == 0 {
		return fmt.Errorf("%s: %w", rel.Name, errFileTextUnrecorded)
	}
	for _, file := range *req.fileTexts {
		if err := r.FileTextShown(ctx, file); err != nil {
			return fmt.Errorf("%s: record the text of a file: %w", rel.Name, err)
		}
	}
	return nil
}

var errFileTextUnrecorded = errors.New("the text of a file was not recorded as shown")
