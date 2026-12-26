package toolapproval

import "github.com/lycaon/lycaon/internal/hitl"

type ApprovalExplanation struct {
	What      string
	Who       string
	IfWrong   string
	AllowLine string
	// ProgramRead words an answer that a program's later commands share.
	ProgramRead *hitl.OptionCopy
}
