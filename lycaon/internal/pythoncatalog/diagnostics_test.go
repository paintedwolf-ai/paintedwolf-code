package pythoncatalog

import (
	"slices"
	"strings"
	"testing"
)

// Advice for a missing package offers what the image ships and nothing else.
func TestAdviceForAMissingPackageFollowsTheImage(t *testing.T) {
	t.Parallel()
	shipped := DefaultLaunchManifest()
	advice := func(manifest ImageManifest, name string) string {
		t.Helper()
		res, err := ExecuteReadOnlyPip(manifest, []string{"show", name}, true)
		if err != nil || res.Diagnostic == nil {
			t.Fatalf("pip show %s: %+v, %v", name, res, err)
		}
		return res.Stderr
	}
	offered := map[string]bool{}
	for _, entry := range mustHelpText().guidance.Substitutes {
		for _, requested := range entry.Requested {
			full := advice(shipped, requested)
			for _, withheld := range shipped.Distributions {
				if mentionOf(withheld, full) != "" {
					offered[withheld.NormalizedName] = true
				}
				manifest := shipped
				manifest.Distributions = slices.DeleteFunc(slices.Clone(shipped.Distributions), func(d DistributionRecord) bool {
					return d.NormalizedName == withheld.NormalizedName
				})
				text := advice(manifest, requested)
				if found := mentionOf(withheld, text); found != "" {
					t.Errorf("%s is withheld and advised for %s as %q: %s", withheld.Name, requested, found, text)
				}
			}
			bare := shipped
			bare.StdlibCapabilities = nil
			text := advice(bare, requested)
			for _, module := range shipped.StdlibCapabilities {
				if strings.Contains(text, " "+module+" — ") || strings.Contains(text, "stdlib `"+module+"`") {
					t.Errorf("%s is withheld and advised for %s: %s", module, requested, text)
				}
			}
		}
	}
	if len(offered) == 0 {
		t.Error("no advice names a shipped package")
	}
}
