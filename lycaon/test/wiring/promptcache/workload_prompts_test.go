package promptcache

import "fmt"

// Keep the full workload prompts identical to the frozen base captures.
func host48FirstPrompt(script WorkloadScript) string {
	switch script.ID {
	case "review_short", "implementation_long":
		return fmt.Sprintf("Inspect pkg/mod001.go through pkg/mod%03d.go and recover H48Anchor001 via recall.", script.TotalModelCalls-3)
	case "restart_mid_session":
		return fmt.Sprintf("Inspect pkg/mod001.go through pkg/mod%03d.go and checkpoint at call %d.", script.RestartAtCall-1, script.RestartAtCall)
	case "worker_fanout":
		return "Fan out 3 parallel researcher workers to inspect worker_a.go, worker_b.go, and worker_c.go."
	default:
		panic(fmt.Sprintf("unknown host workload %q", script.ID))
	}
}

func host48RestartBoot2CheckpointAndPrompt(script WorkloadScript) (checkpointReply, boot2Prompt string) {
	return fmt.Sprintf("H48 boot1 checkpoint at call %d persisted.", script.RestartAtCall),
		fmt.Sprintf("Continue after restart at call %d, inspect pkg/mod%03d.go through pkg/mod%03d.go, and recover H48RestartAnchor001.", script.RestartAtCall, script.RestartAtCall+1, script.TotalModelCalls-3)
}
