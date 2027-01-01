package prompts

import (
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
)

func TestLoadAgentToolSurfaceRequiresCatalogBoundProfiles(t *testing.T) {
	if _, err := LoadAgentToolSurface("implement", nil, nil, nil, nil); err == nil {
		t.Fatal("surface fell back to process-global profiles")
	}
}

func TestToolSchemaCacheRequiresCatalogRevision(t *testing.T) {
	if _, err := loadToolSchemaCached(&extpacks.EffectiveCatalog{}); err == nil {
		t.Fatal("schema cache accepted a catalog without an identity")
	}
}
