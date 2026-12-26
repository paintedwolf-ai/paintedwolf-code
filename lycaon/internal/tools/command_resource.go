package tools

import (
	"errors"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// commandResourceUnit returns the catalog unit for a resource limit id.
func commandResourceUnit(id string) string {
	if catalog, err := toolcontract.LanguageV1(); err == nil {
		for _, limit := range catalog.Language.Limits {
			if limit.ID == id {
				return limit.Unit
			}
		}
	}
	return ""
}

func commandLimitExceededReject(id string, maximum, observed int64) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{
		Code: policycode.CommandLimitExceeded,
		Data: map[string]any{
			"limit_id":      id,
			"resource_unit": commandResourceUnit(id),
			"maximum":       maximum,
			"observed":      observed,
		},
	}
}

// CommandLimitExceeded reports the reached catalog limit and actual counters.
func CommandLimitExceeded(id string, maximum, observed int64) error {
	return commandLimitExceededReject(id, maximum, observed)
}

// CommandResourceRejection projects actual evaluator and aggregate limits without
// resolving a second ceiling or replacing an owner's existing typed rejection.
func CommandResourceRejection(err error) error {
	if toolrejection.AsToolReject(err) != nil {
		return err
	}
	var program *commandprogram.ProgramLimitError
	if errors.As(err, &program) {
		return errors.Join(err, CommandLimitExceeded(program.Limit, program.Maximum, program.Observed))
	}
	var memory *toolcontract.ProgramMemoryLimitError
	if !errors.As(err, &memory) {
		return err
	}
	if memory.LimitID == "" {
		return err
	}
	reject := commandLimitExceededReject(memory.LimitID, memory.Maximum, memory.Observed)
	if memory.Requested > 0 {
		reject.Data["held_bytes"], reject.Data["requested_bytes"] = memory.Held, memory.Requested
	}
	if memory.Phase != "" {
		reject.Data["resource_phase"] = string(memory.Phase)
	}
	return errors.Join(err, reject)
}
