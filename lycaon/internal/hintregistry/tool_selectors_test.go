package hintregistry_test

import (
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
	"gopkg.in/yaml.v3"
)

func TestSelectorMembershipDrivesDispatch(t *testing.T) {
	profile, err := config.ReadEmbedded(config.OARProfile)
	testutil.FailErr(t, "read engine profile", err)
	decl, err := oar.ParseEngineDeclarationShape(profile)
	testutil.FailErr(t, "decode engine profile", err)
	env, err := decl.Environment()
	testutil.FailErr(t, "bind rules", err)
	rule := map[string]any{
		"spec_version": "1.0", "id": "HANDLE_REQUIRED", "kind": "schema",
		"on": "tool.rejected", "effect": "block", "message": "Missing handle",
	}
	catalog := hintregistry.SelectorCatalog{
		Manifest: nativemanifest.Config{
			ToolClasses: map[string][]string{"readers": {"first", "second", "other"}},
			Families:    map[string][]string{"controls": {"first", "second"}},
		},
		Schemas: map[string]toolschema.Entry{},
	}
	for _, name := range catalog.Manifest.ToolClasses["readers"] {
		catalog.Schemas[name] = toolschema.Entry{Schema: map[string]any{
			"properties": map[string]any{"handle": map[string]any{"type": "string"}},
			"required":   []any{"handle"},
		}}
	}
	terms := []any{map[string]any{"class": "readers", "family": "controls", "argument": "handle", "required": true}}
	check := func(want ...string) {
		t.Helper()
		doc := maps.Clone(rule)
		doc["selector"] = map[string]any{"x-paintedwolf-tools": terms}
		if _, _, err := oarcore.LoadDocument(doc, env); err == nil {
			t.Fatal("raw host selector passed the portable compiler")
		}
		testutil.FailErr(t, "resolve selectors", catalog.Lower(doc))
		compiled, _, err := oarcore.LoadDocument(doc, env)
		testutil.FailErr(t, "compile selection", err)
		for _, name := range append(slices.Sorted(maps.Keys(catalog.Schemas)), "") {
			got, err := compiled.MatchSelector(map[string]any{"tool": name})
			testutil.FailErr(t, "match selector", err)
			if got != slices.Contains(want, name) {
				t.Errorf("tool %q matched %t, expected members %v", name, got, want)
			}
		}
	}
	check("first", "second")
	delete(catalog.Schemas["first"].Schema, "required")
	check("second")
	catalog.Manifest.Families["controls"] = append(catalog.Manifest.Families["controls"], "other")
	check("second", "other")
	terms = append(terms, map[string]any{"class": "readers", "argument": "handle"})
	check("first", "second", "other")
	for name, entry := range catalog.Schemas {
		child := map[string]any{"properties": map[string]any{"identifier": map[string]any{"type": "string"}}}
		if name != "other" {
			child["required"] = []any{"identifier"}
		}
		props := entry.Schema["properties"].(map[string]any)
		props["payload"] = child
		props["records"] = map[string]any{"items": child}
		if name != "first" {
			entry.Schema["required"] = []any{"payload"}
		}
	}
	terms = []any{map[string]any{"argument": "payload.identifier", "required": true}}
	check("second")
	terms = []any{map[string]any{"argument": "payload.identifier"}}
	check("first", "second", "other")
	mixed := maps.Clone(rule)
	mixed["selector"] = map[string]any{"tools": []string{"other"}, "x-paintedwolf-tools": terms}
	if err := catalog.Lower(mixed); err == nil {
		t.Fatal("literal and stock selectors combined")
	}
	for _, bad := range []any{
		nil, []any{}, []any{nil},
		[]any{map[string]any{"argument": "absent"}},
		[]any{map[string]any{"argument": "records.[].identifier"}},
		[]any{map[string]any{"required": true}},
		[]any{map[string]any{"class": "unknown"}},
		[]any{map[string]any{"class": "readers", "unknown": false}},
	} {
		doc := maps.Clone(rule)
		doc["selector"] = map[string]any{"x-paintedwolf-tools": bad}
		if err := catalog.Lower(doc); err == nil {
			t.Errorf("invalid selector %v accepted", bad)
		}
	}
}

func TestSelectorAuthorityFollowsWinningSource(t *testing.T) {
	cat := cloneCatalogForTest(t)
	body := []byte("spec_version: '1.0'\nid: TEST_HANDLE\nkind: schema\non: tool.rejected\nselector: {x-paintedwolf-tools: [{argument: handle}]}\neffect: block\nx-paintedwolf-emit: guard:test\nmessage: m\n")
	id := extpacks.PolicyUnitID("TEST_HANDLE")
	path := extpacks.Bundled(config.PlatformPolicy.Join("TEST_HANDLE.yaml"))
	for _, source := range []extpacks.UnitContribution{
		{PackID: extpacks.PlatformPackID, Path: path, Content: body},
		{PackID: "third-party", Path: path, Content: body},
		{PackID: extpacks.PlatformPackID, Path: extpacks.OnDisk(path.String()), Content: body},
	} {
		unit := extpacks.UnitEffective{ID: id, Kind: "policy", Status: extpacks.UnitStatusLoaded, WinnerPackID: source.PackID, Content: body, Contributions: []extpacks.UnitContribution{source}}
		cat.Units[id], cat.Loaded[id] = unit, unit
		entries, err := hintregistry.ListEffectiveWithCatalog(cat)
		if source.PackID != extpacks.PlatformPackID || !source.Path.IsBundled() {
			if !errors.Is(err, hintregistry.ErrNonStockHostProperty) {
				t.Errorf("untrusted selector %s at %s returned %v", source.PackID, source.Path, err)
			}
			continue
		}
		testutil.FailErr(t, "load stock selector", err)
		entry, ok := entryByCode(entries, "TEST_HANDLE")
		if !ok {
			t.Fatal("stock selector missing")
		}
		var decoded struct{ Selector struct{ Tools []string } }
		testutil.FailErr(t, "decode lowered rule", yaml.Unmarshal(entry.Body, &decoded))
		if len(decoded.Selector.Tools) == 0 {
			t.Fatal("stock selector has no tools")
		}
	}
}
