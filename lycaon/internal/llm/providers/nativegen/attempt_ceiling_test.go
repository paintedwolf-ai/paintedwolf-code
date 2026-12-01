package nativegen

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
)

func TestArtifactAgentAttemptCeiling(t *testing.T) {
	for _, tc := range []struct {
		name, artifact  string
		agentTools      bool
		requested, want int
	}{
		{"stock Agent", stock12BManifest, true, 16384, 4096},
		{"smaller caller cap", stock12BManifest, true, 48, 48},
		{"stock ordinary reply", stock12BManifest, false, 16384, 16384},
		{"unqualified revision", "trained-revision", true, 16384, 16384},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := modelcall.CapOutputTokens(tc.requested, attemptCeiling(tc.artifact, tc.agentTools), 0); got != tc.want {
				t.Errorf("output allowance = %d, want %d", got, tc.want)
			}
		})
	}
}
