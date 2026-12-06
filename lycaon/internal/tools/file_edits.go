package tools

import "github.com/lycaon/lycaon/pkg/api"

// RecordFileEdit records a landed text change on o.
func (o *ToolInvocationOut) RecordFileEdit(edit api.FileEditSnapshot) {
	o.FileEdits, o.FileEditsOmitted = o.omittedFileEdits.Record(o.FileEdits, o.FileEditsOmitted, edit)
}
