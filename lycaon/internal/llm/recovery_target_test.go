package llm

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/llm/providers/ollama"
)

func TestRecoveryTargetRequiresOriginalAdapterBeforeFitAndDispatch(t *testing.T) {
	native := nativegen.New("same", nativegen.Options{})
	remote := ollama.New("same", "http://example.invalid", "", nil)
	target := &modelcall.RecoveryTarget{Provider: "same", Model: "same-model", Artifact: "signed"}
	s := &providerRegistrySnapshot{providers: map[string]modelcall.Provider{"same": native}}
	if err := s.checkRecoveryTarget(target, "same", "same-model"); err != nil {
		t.Fatalf("local binding rejected: %v", err)
	}
	for _, model := range []string{"other", "same-model"} {
		if model == "same-model" {
			s.providers["same"] = remote
		}
		if err := s.checkRecoveryTarget(target, "same", model); err == nil {
			t.Fatalf("accepted superseded binding: %s", model)
		}
	}
}
