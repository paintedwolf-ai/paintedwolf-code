package hostresources

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSavedAuthorityUsesDeclaredPlatformConnections(t *testing.T) {
	service := &Service{env: discoveryEnvironment{platform: "macos"}, defs: []Definition{
		{ID: "daemon", Realizations: []Realization{
			{Platforms: []string{"linux"}, Connections: []ConnectionTemplate{{Mode: ConnectionDirectIP}}},
			{Platforms: []string{"macos"}, Connections: []ConnectionTemplate{{Mode: ConnectionLocalService}}},
		}},
		{ID: "ordinary", Realizations: []Realization{{Connections: []ConnectionTemplate{{Mode: ConnectionProxy}}}}},
	}}
	if got := service.ConnectionModes([]string{"daemon", "missing"}); !slices.Equal(got, []ConnectionMode{ConnectionLocalService}) {
		t.Fatalf("declared authority = %v", got)
	}
	if got := service.ConnectionModes([]string{"ordinary"}); !slices.Equal(got, []ConnectionMode{ConnectionProxy}) {
		t.Fatalf("ordinary authority = %v", got)
	}
}

func TestAllConnectionModesClassifyElevatedAccess(t *testing.T) {
	modes, err := enumvalues.Of[ConnectionMode]()
	if err != nil {
		t.Fatalf("enumvalues.Of[ConnectionMode]: %v", err)
	}
	if len(modes) == 0 {
		t.Fatal("enumvalues.Of[ConnectionMode] returned empty slice")
	}
	for _, mode := range modes {
		effect, ok := mode.ElevatedAccessEffect()
		switch mode {
		case ConnectionLocalService:
			if !ok || effect != api.ElevatedAccessEffectLocalService {
				t.Errorf("%s: got (%q, %v), want (%q, true)", mode, effect, ok, api.ElevatedAccessEffectLocalService)
			}
		case ConnectionDirectIP:
			if !ok || effect != api.ElevatedAccessEffectDirectNetwork {
				t.Errorf("%s: got (%q, %v), want (%q, true)", mode, effect, ok, api.ElevatedAccessEffectDirectNetwork)
			}
		default:
			if ok || effect != "" {
				t.Errorf("%s: got (%q, %v), want (\"\", false)", mode, effect, ok)
			}
		}
	}
	if effect, ok := ConnectionMode("unknown_mode").ElevatedAccessEffect(); ok || effect != "" {
		t.Errorf("unknown mode: got (%q, %v), want (\"\", false)", effect, ok)
	}
}
