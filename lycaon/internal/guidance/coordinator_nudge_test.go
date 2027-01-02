package guidance

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFormatCoordinatorNudgeIsNoRejection(t *testing.T) {
	SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	cfg, err := LoadHintConfig(extpacks.Bundled(config.PlatformPolicy))
	testutil.FailErr(t, "LoadHintConfig failed", err)
	f := NewStaticRejectFormatter(cfg)
	raw, err := FormatCoordinatorNudge(context.Background(), f, "COORDINATOR_BATCH_ALREADY_CLOSED", nil)
	testutil.FailErr(t, "FormatCoordinatorNudge failed", err)
	if strings.Contains(raw, "Rejected:") {
		t.Fatalf("advisory misclassified as rejection: %s", raw)
	}
	for _, want := range []string{"Fix:", "Code: COORDINATOR_BATCH_ALREADY_CLOSED"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("missing %q in %q", want, raw)
		}
	}
}
