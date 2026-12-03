package execution

import (
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/pkg/api"
	"os"
	"testing"
)

func TestProspectiveScratchDescribesCapabilityWithoutCreatingFolders(t *testing.T) {
	state := t.TempDir()
	var lifetime Lifetime
	sess := &api.Session{}
	if got := lifetime.PromptScratchDir(t.Context(), sess); got != "" {
		t.Fatalf("scratch disabled: %q", got)
	}
	lifetime.SetScratch(scratch.New(state))
	if got := lifetime.PromptScratchDir(t.Context(), sess); got != "@scratch" {
		t.Fatalf("prospective scratch: %q", got)
	}
	entries, err := os.ReadDir(state)
	if err != nil || len(entries) != 0 {
		t.Fatalf("prospective allocation: %v, %v", entries, err)
	}
}
