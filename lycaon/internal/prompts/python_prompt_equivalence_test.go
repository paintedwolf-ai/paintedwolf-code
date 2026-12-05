package prompts

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func TestPythonClosedAssembledPrompt(t *testing.T) {
	profiles, err := declaredToolProfiles(nil)
	testutil.FailErr(t, "stock profiles", err)
	names := []string{"python"}
	reader, err := NewReader(HostFacts{Profiles: profiles, RootCount: 1}, TurnProjection{ProfileID: "implement", Offered: names, Plan: toolsurface.Compile(names, nil)})
	testutil.FailErr(t, "build a Python-only turn", err)
	engine := NewFileTemplateEngineLayers(PromptLayers{})
	body, err := RenderPersona(t.Context(), engine, "implementer", reader, nil)
	testutil.FailErr(t, "assemble implementer prompt", err)
	checksum := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	// Full stock implementer prompt for this offer with folder-variable guidance.
	const expectedDigest = "b968add83cba3af111b76b67d6776803206ddd897649d3c254ed45bd3d4d91c5"
	if checksum != expectedDigest || len(body) != 7780 {
		t.Fatalf("closed Python-only prompt changed: bytes=%d sha256=%s", len(body), checksum)
	}
	t.Logf("assembled worker prompt bytes=%d sha256=%s", len(body), checksum)
}
