package tools

import "github.com/lycaon/lycaon/pkg/api"

// RecordFileEdit records a landed text change on o.
func (o *ToolInvocationOut) RecordFileEdit(edit api.FileEditSnapshot) {
	o.FileEdits, o.FileEditsOmitted = o.omittedFileEdits.Record(o.FileEdits, o.FileEditsOmitted, edit)
}

// OmittedFileEdits returns the tracked omitted-file identities currently on o.
func (o *ToolInvocationOut) OmittedFileEdits() api.OmittedFileEdits {
	if o == nil {
		return api.OmittedFileEdits{}
	}
	return o.omittedFileEdits
}
