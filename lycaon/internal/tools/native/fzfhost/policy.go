// Package fzfhost implements host-authorized --history file setup for fzf
// filter mode.
package fzfhost

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/policycode"
)

// RefusalError is a structured host refusal for a disallowed fzf effect.
type RefusalError struct {
	Code   policycode.Code
	Effect string
	Reason string
	Detail string
}

func (e *RefusalError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("fzf %s refused (%s/%s): %s", e.Effect, e.Code, e.Reason, e.Detail)
	}
	return fmt.Sprintf("fzf %s refused (%s/%s)", e.Effect, e.Code, e.Reason)
}
