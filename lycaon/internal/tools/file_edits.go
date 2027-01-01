package tools

import (
	"github.com/lycaon/lycaon/internal/fileedit"
	"github.com/lycaon/lycaon/pkg/api"
)

// OmittedFileEdits is what a call changed past the bounds of its FileEdits.
type OmittedFileEdits struct {
	Count int
	// Files tells a further change of a counted file from one of a new file.
	Files fileedit.Omitted
}

// RecordFileEdit records a landed text change on o.
func (o *ToolInvocationOut) RecordFileEdit(edit api.FileEditSnapshot) {
	o.FileEdits, o.OmittedEdits.Count = o.OmittedEdits.Files.Record(o.FileEdits, o.OmittedEdits.Count, edit)
}
