package hintregistry_test

import (
	"bytes"
	"maps"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRegistryFollowsLoadedStepsAcrossCatalogTransitions(t *testing.T) {
	stock, err := extpacks.ResolveStockCatalog(t.Context(), nil)
	testutil.FailErr(t, "stock", err)
	entries, err := hintregistry.ListEffectiveWithCatalog(stock)
	testutil.FailErr(t, "resolve stock", err)
	// Rotate all installed next-step resources while keeping the policy
	// contributions unchanged. Do not depend on any particular rule or words.
	var ids []string
	for _, entry := range entries {
		if len(entry.NextSteps) > 0 {
			ids = append(ids, extpacks.NextStepsUnitID(entry.Code))
		}
	}
	if len(ids) < 2 {
		t.Fatal("need multiple stock recovery resources")
	}
	changed := *stock
	changed.Loaded = maps.Clone(stock.Loaded)
	disabled := *stock
	disabled.Loaded = maps.Clone(stock.Loaded)
	for i, id := range ids {
		unit := stock.Loaded[id]
		unit.Content = stock.Loaded[ids[(i+1)%len(ids)]].Content
		changed.Loaded[id] = unit
		delete(disabled.Loaded, id)
	}
	for _, cat := range []*extpacks.EffectiveCatalog{stock, &changed, &disabled, &changed, stock} {
		got, err := hintregistry.ListEffectiveWithCatalog(cat)
		testutil.FailErr(t, "load policy", err)
		if len(got) != len(entries) {
			t.Fatal("next-step changes affected policy membership")
		}
		for i, item := range got {
			want, _, _ := cat.UnitContent(extpacks.NextStepsUnitID(item.Code))
			if item.Code != entries[i].Code || !bytes.Equal(item.Body, entries[i].Body) || !bytes.Equal(item.NextSteps, want) {
				t.Fatalf("stale policy or steps for %s", item.Code)
			}
		}
	}
}

func TestRegistryOwnsSnapshotsAcrossReadAndWrite(t *testing.T) {
	stock, err := extpacks.ResolveStockCatalog(t.Context(), nil)
	testutil.FailErr(t, "stock", err)
	for _, id := range stock.LoadedUnitIDs() {
		if extpacks.KindRootForUnitID(id) != extpacks.NextStepsKindRoot {
			continue
		}
		unit := stock.Loaded[id]
		if len(unit.Content) == 0 {
			continue
		}
		// Exercise cache hits here. TestRegistryColdReadPreservesCatalogBytes isolates the cold read.
		cat := *stock
		cat.Loaded = maps.Clone(stock.Loaded)
		unit.Content = append(bytes.Clone(unit.Content), '\n')
		cat.Loaded[id] = unit
		key := hintregistry.EffectivePolicyKey(&cat)
		var body, steps []byte
		for i := range 3 {
			got, err := hintregistry.ListEffectiveWithCatalog(&cat)
			testutil.FailErr(t, "read snapshot", err)
			matched := 0
			for _, entry := range got {
				if extpacks.NextStepsUnitID(entry.Code) != id {
					continue
				}
				matched++
				if i == 0 {
					body, steps = bytes.Clone(entry.Body), bytes.Clone(unit.Content)
				}
				if !bytes.Equal(entry.Body, body) || !bytes.Equal(entry.NextSteps, steps) {
					t.Fatalf("caller mutation visible on read %d", i)
				}
				entry.Body[0] ^= 1
				entry.NextSteps[0] ^= 1
				if key != hintregistry.EffectivePolicyKey(&cat) {
					t.Fatal("caller mutation escaped into catalog")
				}
			}
			if i == 0 && matched == 0 {
				break
			}
			if matched != 1 {
				t.Fatalf("read %d for %s: matched %d entries, want 1", i, id, matched)
			}
		}
		if body != nil {
			return
		}
	}
	t.Fatal("no paired stock policy")
}

func TestPolicyKeyScopesWinnerIdentity(t *testing.T) {
	stock, err := extpacks.ResolveStockCatalog(t.Context(), nil)
	testutil.FailErr(t, "stock", err)
	key := hintregistry.EffectivePolicyKey(stock)
	seen := map[string]bool{}
	for _, id := range stock.LoadedUnitIDs() {
		root := extpacks.KindRootForUnitID(id)
		if seen[root] || (root != "policy" && root != extpacks.NextStepsKindRoot && root != "skills") {
			continue
		}
		seen[root] = true
		for _, change := range []string{"disable", "winner", "path"} {
			cat := *stock
			cat.Loaded = maps.Clone(stock.Loaded)
			u := stock.Loaded[id]
			switch change {
			case "disable":
				delete(cat.Loaded, id)
			case "winner":
				u.WinnerPackID += ".alternate"
				cat.Loaded[id] = u
			case "path":
				at, ok := stock.UnitPath(id)
				if !ok {
					t.Fatalf("missing winning source for %s", id)
				}
				u.Contributions = []extpacks.UnitContribution{{PackID: u.WinnerPackID, Path: extpacks.OnDisk(at.String()), Content: u.Content}}
				cat.Loaded[id] = u
			}
			if (hintregistry.EffectivePolicyKey(&cat) == key) != (root == "skills") {
				t.Fatalf("%s %s: incorrect policy cache scope", change, id)
			}
		}
	}
	if len(seen) != 3 {
		t.Fatalf("incomplete fixture %v", seen)
	}
}
