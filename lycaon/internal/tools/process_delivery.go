package tools

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// ProcessStageDelivery selects only the reference-bearing fields wired to each child.
func (c ToolContext) ProcessStageDelivery(args map[string]any, stages []exec.Stage, tool string) func(context.Context, int) (confine.ProcessDelivery, error) {
	r := c.Effects.Secrets
	if !r.HasBoundValues() {
		return nil
	}
	if c.Effects.CanonicalArgs != nil {
		args = c.Effects.CanonicalArgs
	}
	env, _ := args["env"].(map[string]any)
	stdin, _ := args["stdin"].(string)
	fields := make([][]string, len(stages))
	for i, stage := range stages {
		fields[i] = append(fields[i], stage.CanonicalInputs...)
		for key, raw := range env {
			if _, shadowed := stage.Env[strings.TrimSpace(key)]; !shadowed {
				if value, ok := raw.(string); ok {
					fields[i] = append(fields[i], value)
				}
			}
		}
		if i == 0 && !stage.Streams.Stdin.Null && stage.Streams.Stdin.Path == "" {
			fields[i] = append(fields[i], stdin)
		}
	}
	return func(ctx context.Context, i int) (confine.ProcessDelivery, error) {
		d, err := r.PrepareProcessFields(ctx, fields[i])
		if err != nil {
			return nil, toolrejection.HeldHandOffReject(tool, err)
		}
		return d, nil
	}
}
