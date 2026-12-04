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
	// Full stock implementer prompt at 3e69996c89 for this exact offer.
	const mainDigest = "eec1f66096dafc7211936e4870323df631811860d9e5748eaaf5b521c6d3c6d9"
	if checksum != mainDigest || len(body) != 7881 {
		t.Fatalf("closed Python-only prompt changed: bytes=%d sha256=%s", len(body), checksum)
	}
	t.Logf("assembled worker prompt bytes=%d sha256=%s", len(body), checksum)
}
