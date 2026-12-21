package hintregistry_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRegistryColdReadPreservesCatalogBytes(t *testing.T) {
	// A fresh policy source path is part of the key even across repeated
	// runs in the same process. Never reset the production cache.
	dir := t.TempDir()
	const code = "ACME_COLD_POLICY"
	const pack = "acme/cold"
	writePolicyPack(t, dir, pack, code, "tool.post_invoke")
	source := filepath.Join(dir, "policy", code+".yaml")
	policy, err := os.ReadFile(source)
	testutil.FailErr(t, "read policy", err)
	steps := []byte("steps: []\n")
	units := map[string]extpacks.UnitEffective{}
	add := func(id, loc string, content []byte) {
		units[id] = extpacks.UnitEffective{
			ID: id, Kind: extpacks.KindRootForUnitID(id), Status: extpacks.UnitStatusLoaded, WinnerPackID: pack,
			Content: content, Contributions: []extpacks.UnitContribution{{PackID: pack, Path: extpacks.OnDisk(loc), Content: content}},
		}
	}
	add(extpacks.PolicyUnitID(code), source, bytes.Clone(policy))
	add(extpacks.NextStepsUnitID(code), filepath.Join(dir, "host", "next-steps", code+".yaml"), bytes.Clone(steps))
	cat := &extpacks.EffectiveCatalog{Loaded: units, Units: units}
	before := hintregistry.EffectivePolicyKey(cat)
	for i := range 3 {
		entries, err := hintregistry.ListEffectiveWithCatalog(cat)
		testutil.FailErr(t, "load fresh policy", err)
		if len(entries) != 1 || entries[0].Code != code || !bytes.Equal(entries[0].Body, policy) || !bytes.Equal(entries[0].NextSteps, steps) {
			t.Fatalf("wrong policy or recovery payload on read %d", i)
		}
		entries[0].Body[0] ^= 1
		entries[0].NextSteps[0] ^= 1
		for id, expected := range map[string][]byte{extpacks.PolicyUnitID(code): policy, extpacks.NextStepsUnitID(code): steps} {
			got, _, ok := cat.UnitContent(id)
			if !ok || !bytes.Equal(got, expected) {
				t.Errorf("caller mutation changed %s", id)
			}
		}
		if before != hintregistry.EffectivePolicyKey(cat) {
			t.Fatalf("read %d altered catalog identity", i)
		}
	}
}
