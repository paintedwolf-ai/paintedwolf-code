package definition

import (
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/pkg/api"
)

type ExtendsErrorKind string

const (
	ExtendsErrorDepth   ExtendsErrorKind = "depth"
	ExtendsErrorUnknown ExtendsErrorKind = "unknown_parent"
	ExtendsErrorCycle   ExtendsErrorKind = "cycle"
)

// ExtendsError identifies a manifest-chain failure.
type ExtendsError struct {
	Kind            ExtendsErrorKind
	Ref             string
	ManifestID      string
	ManifestVersion string
	MaxDepth        int
}

func (e *ExtendsError) Error() string {
	if e == nil {
		return "workflow extends error"
	}
	prefix := ""
	if e.ManifestID != "" {
		prefix = fmt.Sprintf("workflow manifest %s@%s: ", e.ManifestID, e.ManifestVersion)
	}
	switch e.Kind {
	case ExtendsErrorDepth:
		return fmt.Sprintf("%sextends depth exceeds %d", prefix, e.MaxDepth)
	case ExtendsErrorUnknown:
		return fmt.Sprintf("%sunknown extends parent %s", prefix, e.Ref)
	case ExtendsErrorCycle:
		return fmt.Sprintf("%sextends cycle at %s", prefix, e.Ref)
	default:
		return "workflow extends error"
	}
}

var ErrUnknownWorkflow = errors.New("unknown workflow")

var ErrWorkflowParameterInvalid = errors.New("workflow parameter invalid")

// PhaseMissingError reports a run in a phase its workflow does not have.
type PhaseMissingError struct{ WorkflowID, Version, Phase string }

func (e *PhaseMissingError) Error() string {
	return fmt.Sprintf("workflow %s@%s has no phase %q", e.WorkflowID, e.Version, e.Phase)
}

func (e *PhaseMissingError) NoticeCode() api.NoticeCode { return api.NoticeCodeWorkflowPhaseMissing }
