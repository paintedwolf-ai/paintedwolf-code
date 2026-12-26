package contract

import (
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

const packFixtures = "lycaon/config/fixtures/"

// releasedPacks writes out every pack a release published as an example, keyed
// by the folder it was published in.
func releasedPacks(t *testing.T, root, tag string) map[string]string {
	t.Helper()
	dir := t.TempDir()
	out := map[string]string{}
	files := strings.Fields(string(gitOutput(t, root, "ls-tree", "-r", "--name-only", tag, "--", packFixtures+"example-packs", packFixtures+"tutorial-pack")))
	for _, file := range files {
		rel := strings.TrimPrefix(file, packFixtures)
		target := filepath.Join(dir, filepath.FromSlash(rel))
		contractcheck.FailErr(t, "create pack folder", os.MkdirAll(filepath.Dir(target), 0o700))
		contractcheck.FailErr(t, "write pack file", os.WriteFile(target, gitOutput(t, root, "show", tag+":"+file), 0o600))
		if path.Base(rel) == "extension.yaml" {
			out[path.Dir(rel)] = filepath.Dir(target)
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s published no example pack", tag)
	}
	return out
}

// A pack copied from an example a post-v1 release published still contributes,
// with every profile and rule it brought.
func TestReleasedExamplePacksStillContribute(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	stock, err := extpacks.DiscoverStockContent()
	contractcheck.FailErr(t, "discover stock packs", err)
	views := catalogview.NewCache(configlayout.FindModuleRoot(), slog.New(slog.DiscardHandler))
	for _, tag := range postV1Tags(t, root) {
		for name, dir := range releasedPacks(t, root, tag) {
			t.Run(tag+"/"+name, func(t *testing.T) {
				manifest, err := extpacks.LoadManifest(dir)
				contractcheck.FailErr(t, "load manifest", err)
				pack, err := extpacks.InventoryPack(extpacks.Pack{ID: manifest.ID, Root: extpacks.OnDisk(dir)}, manifest)
				contractcheck.FailErr(t, "inventory pack", err)
				desired := extpacks.EmptyDesired()
				desired.Packs = append(desired.Packs, extpacks.DesiredPack{ID: manifest.ID})
				desired.Own = map[string]string{}
				for _, unit := range pack.Units {
					desired.Own[unit.ID] = manifest.ID
				}
				eff := extpacks.Resolve(t.Context(), extpacks.ResolveInput{Packs: append(stock[:len(stock):len(stock)], pack), Desired: desired})
				view, committed, err := views.ForCommitted(t.Context(), eff)
				contractcheck.FailErr(t, "build catalog", err)
				for _, diag := range committed.Diagnostics {
					if diag.PackID == manifest.ID && diag.Code == extpacks.DiagPackInvalid {
						t.Fatalf("the whole pack was left out: %s", diag.Message)
					}
				}
				profiles := map[string]bool{}
				for _, profile := range view.ToolProfiles {
					profiles[profile.ID] = true
				}
				for _, unit := range pack.Units {
					stem := path.Base(unit.ID)
					switch {
					case strings.HasPrefix(unit.ID, "tools/profiles/") && !profiles[stem]:
						t.Errorf("profile %s is gone", stem)
					case strings.HasPrefix(unit.ID, "policy/") && !hasRule(view, stem):
						t.Errorf("rule %s is gone", stem)
					}
				}
			})
		}
	}
}

func hasRule(view *catalogview.View, id string) bool {
	_, ok := view.Rules.Get(id)
	return ok
}
