package promptcache

import "fmt"

// host48FirstPrompts are the scripted opening prompts of each workload. The
// frozen base captures were recorded with these exact strings.
var host48FirstPrompts = map[string]string{
	"review_short":        "Inspect pkg/mod001.go through pkg/mod037.go and recover H48Anchor001 via recall.",
	"implementation_long": "Inspect pkg/mod001.go through pkg/mod297.go and recover H48Anchor001 via recall.",
	"restart_mid_session": "Inspect pkg/mod001.go through pkg/mod149.go and checkpoint at call 150.",
	"worker_fanout":       "Fan out 3 parallel researcher workers to inspect worker_a.go, worker_b.go, and worker_c.go.",
}

func host48FirstPrompt(workload string) string {
	prompt, ok := host48FirstPrompts[workload]
	if !ok {
		panic(fmt.Sprintf("host48FirstPrompt: unknown workload %q", workload))
	}
	return prompt
}

// host48RestartBoot2CheckpointAndPrompt returns the restart workload's boot-1
// checkpoint reply and its boot-2 prompt.
func host48RestartBoot2CheckpointAndPrompt() (checkpointReply, boot2Prompt string) {
	return "H48 boot1 checkpoint at call 150 persisted.",
		"Continue after restart at call 150, inspect pkg/mod151.go through pkg/mod297.go, and recover H48RestartAnchor001."
}
