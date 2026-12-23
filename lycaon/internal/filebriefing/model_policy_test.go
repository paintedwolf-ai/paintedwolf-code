package filebriefing

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestNewModelGeneratorHonorsHostScopedUtilityCallsPolicy(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	t.Setenv("LYCAON_DEV", "1")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_LLM_MANUAL", "")

	svcEnabled, err := llm.NewService(t.Context(), nil, nil, nil, llm.UtilityCallsEnabled)
	testutil.FailErr(t, "NewService(enabled)", err)
	t.Cleanup(func() { _ = svcEnabled.Close(context.Background()) })

	svcDisabled, err := llm.NewService(t.Context(), nil, nil, nil, llm.UtilityCallsDisabled)
	testutil.FailErr(t, "NewService(disabled)", err)
	t.Cleanup(func() { _ = svcDisabled.Close(context.Background()) })

	if gen := NewModelGenerator(svcEnabled, nil); gen == nil {
		t.Fatal("UtilityCallsEnabled host must register filebriefing model generator even under LYCAON_LLM_MOCK=1")
	}
	if gen := NewModelGenerator(svcDisabled, nil); gen != nil {
		t.Fatal("UtilityCallsDisabled host must not register filebriefing model generator")
	}
}
