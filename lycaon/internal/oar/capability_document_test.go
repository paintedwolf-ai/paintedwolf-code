package oar

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/oarcore"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func hostCapabilityDocumentPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(configlayout.FindModuleRoot(), "config", "packs", "painted-wolf", "platform", "host", "anchors", "oar-profile.yaml")
}

// Each core anchor has exactly one disposition: mapped or unsupported.
func TestHostCapabilityDocumentCoversEveryCoreAnchor(t *testing.T) {
	ensureCatalog(t)
	p, err := loadEngineDeclaration(hostCapabilityDocumentPath(t))
	testutil.FailErr(t, "load host profile", err)

	if p.ProfileMap.Version != "1.0" {
		t.Fatalf("oar_profile_version = %q, want 1.0", p.ProfileMap.Version)
	}
	for core := range hostCoreAdapters {
		if !oarcore.IsCoreAnchor(core) {
			t.Errorf("host adapter has no declared anchor: %s", core)
		}
	}
	for _, core := range oarcore.CoreAnchors() {
		_, mapped := p.ProfileMap.Core[core]
		unsupported := false
		for _, u := range p.ProfileMap.Unsupported {
			if u == core {
				unsupported = true
			}
		}
		if mapped == unsupported {
			t.Errorf("core anchor %q: mapped=%v unsupported=%v — want exactly one", core, mapped, unsupported)
		}
	}
	for core, local := range p.ProfileMap.Core {
		if got := hostCoreAdapters[core]; got != local {
			t.Errorf("anchor %s: host dispatch %q differs from declared mapping %q", core, got, local)
		}
		if err := anchorcatalog.Require(local); err != nil {
			t.Errorf("core anchor %q maps to %q, which is not in catalog.yaml", core, local)
		}
	}
}

// TestCapabilityDocumentRejectsMalformedMaps checks clause and field tokens in load failures.
func TestCapabilityDocumentRejectsMalformedMaps(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "both",
			yaml: "profiles: []\nprofile_map:\n  oar_profile_version: \"1.0\"\n  core:\n    tool.pre_invoke: tool.pre_invoke\n    tool.handler: tool.handler\n    tool.post_invoke: tool.post_invoke\n    agent.post_turn: coordinator.post_turn\n    agent.finalize: worker.finalize\n    model.input: content.input\n  unsupported: [model.input, model.output, model.tool_result]\n",
			want: `[OAR-PROF-2]`,
		},
		{
			name: "missing",
			yaml: "profiles: []\nprofile_map:\n  oar_profile_version: \"1.0\"\n  core:\n    tool.pre_invoke: tool.pre_invoke\n  unsupported: [model.input, model.output, model.tool_result]\n",
			want: `tool.handler`,
		},
		{
			name: "unknown_local",
			yaml: "profiles: []\nprofile_map:\n  oar_profile_version: \"1.0\"\n  core:\n    tool.pre_invoke: tool.pre_invoke\n    tool.handler: tool.handler\n    tool.post_invoke: tool.post_invoke\n    agent.post_turn: coordinator.post_turn\n    agent.finalize: nope.nope\n  unsupported: [model.input, model.output, model.tool_result]\n",
			want: `core anchor "agent.finalize" maps to "nope.nope", which is not an installed catalog anchor`,
		},
		{
			name: "not_a_core_anchor",
			yaml: "profiles: []\nprofile_map:\n  oar_profile_version: \"1.0\"\n  core:\n    tool.sideways: tool.pre_invoke\n  unsupported: []\n",
			want: `tool.sideways`,
		},
	}
	ensureCatalog(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseEngineDeclaration([]byte("host: paintedwolf\nactivity_window: 0\ndetectors: []\nexpression_nodes_max: 256\n" + tc.yaml))
			if err == nil {
				t.Fatal("expected a load error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

// TestResolveAnchorThroughProfile proves core anchors resolve to local ids
// through the host capability document, including the model-IO family.
func TestResolveAnchorThroughProfile(t *testing.T) {
	ensureCatalog(t)
	p, err := loadEngineDeclaration(hostCapabilityDocumentPath(t))
	testutil.FailErr(t, "load host profile", err)
	installTestDeclaration(t, p)

	got, err := p.ResolveAnchor(CoreAnchorAgentPostTurn)
	testutil.FailErr(t, "resolve agent.post_turn", err)
	if got != "coordinator.post_turn" {
		t.Fatalf("agent.post_turn resolved to %q", got)
	}
	got, err = p.ResolveAnchor("coordinator.pre_invoke")
	testutil.FailErr(t, "resolve host-native anchor", err)
	if got != "coordinator.pre_invoke" {
		t.Fatalf("host-native anchor rewritten to %q", got)
	}
	got, err = p.ResolveAnchor(CoreAnchorModelInput)
	testutil.FailErr(t, "resolve model.input", err)
	if got != "content.input" {
		t.Fatalf("model.input resolved to %q, want content.input", got)
	}
}

func TestCoreAnchorResolutionRequiresCapabilityDocument(t *testing.T) {
	var profile *EngineDeclaration
	if _, err := profile.ResolveAnchor(CoreAnchorModelInput); err == nil {
		t.Fatal("expected core anchor resolution without a capability document to fail")
	}
	if _, err := profile.ResolveAnchor("coordinator.pre_invoke"); err == nil {
		t.Fatal("[OAR-PROF-4] native anchors require a capability declaration")
	}
}

// Core anchors map through the capability document; host-native anchors keep their names.
func TestShippedRuleAnchorsResolveThroughTheCapabilityDocument(t *testing.T) {
	ensureCatalog(t)
	l, err := NewLoader("")
	testutil.FailErr(t, "new loader", err)

	p, err := loadEngineDeclaration(hostCapabilityDocumentPath(t))
	testutil.FailErr(t, "load capability document", err)
	installTestDeclaration(t, p)

	rs, err := l.LoadEffectivePolicy()
	testutil.FailErr(t, "load stock", err)
	if rs.Len() == 0 {
		t.Fatal("no shipped rules loaded")
	}

	local := map[string]bool{}
	for _, name := range p.ProfileMap.Core {
		local[name] = true
	}
	for _, r := range rs.All() {
		// Every resolved anchor is a local catalog id.
		if oarcore.IsCoreAnchor(r.Anchor) && !local[r.Anchor] {
			t.Errorf("rule %s resolved to core anchor %q, which no local anchor implements", r.ID, r.Anchor)
		}
		if err := anchorcatalog.Require(r.Anchor); err != nil {
			t.Errorf("rule %s: %v", r.ID, err)
		}
	}

	// Every core anchor is mapped; none remain unsupported on this host.
	if len(p.UnsupportedCoreAnchors()) != 0 {
		t.Fatalf("unsupported core anchors = %v, want none", p.UnsupportedCoreAnchors())
	}
	got, err := p.ResolveAnchor(CoreAnchorModelInput)
	testutil.FailErr(t, "resolve model.input", err)
	if got != "content.input" {
		t.Fatalf("model.input → %q", got)
	}
}

func TestDefaultFixtureProvidesEveryDeclaredStandardProfile(t *testing.T) {
	ensureCatalog(t)
	host, err := LoadEngineDeclaration(hostCapabilityDocumentPath(t))
	testutil.FailErr(t, "load host profile", err)
	fixture, err := fixtureDeclaration(nil, FixtureInput{})
	testutil.FailErr(t, "build standard fixture", err)
	want := slices.Sorted(maps.Keys(oarcore.StandardProfiles()))
	if len(want) == 0 {
		t.Fatal("standard profile catalog empty")
	}
	for _, decl := range []*EngineDeclaration{host, fixture} {
		got := slices.Sorted(slices.Values(decl.Profiles))
		if !slices.Equal(got, want) {
			t.Errorf("host %q provides %q, want %q", decl.Host, got, want)
		}
	}
}
