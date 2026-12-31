package extpacks

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPrepareMetaMemberMutationMissingMembersRejectsEnable(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	stageStockNamespace(t, map[string]map[string]string{
		"pw/a": stockUnits("pw/a"),
	}, MetaPackManifest{
		ID: StockMetaPackID, Name: "Stock", Version: "1.0.0",
		Members: []string{"pw/a", "pw/missing"},
	})
	_, err := PrepareMetaMemberMutation(t.Context(), StockMetaPackID, true)
	if !errors.Is(err, ErrMissingMembers) {
		t.Fatalf("want ErrMissingMembers, got %v", err)
	}
}

func TestPrepareMetaMemberMutationRefusesDisablingTheStockSuite(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	stageStockNamespace(t, map[string]map[string]string{
		"pw/a": stockUnits("pw/a"),
		"pw/b": stockUnits("pw/b"),
	}, MetaPackManifest{
		ID: StockMetaPackID, Name: "Stock", Version: "1.0.0",
		Members: []string{"pw/a", "pw/b"},
	})
	_, err := PrepareMetaMemberMutation(t.Context(), StockMetaPackID, false)
	if !errors.Is(err, ErrStockMetaPack) {
		t.Fatalf("want ErrStockMetaPack, got %v", err)
	}
}

func TestPrepareMetaMemberMutationDisableWarnsAndDisablesPresent(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	stageStockNamespace(t, map[string]map[string]string{
		"pw/a": stockUnits("pw/a"),
		"pw/b": stockUnits("pw/b"),
	}, MetaPackManifest{
		ID: "acme/kit", Name: "Kit", Version: "1.0.0",
		Members: []string{"pw/a", "pw/b", "pw/missing"},
	})

	mutation, err := PrepareMetaMemberMutation(t.Context(), "acme/kit", false)
	testutil.FailErr(t, "PrepareMetaMemberMutation", err)
	if len(mutation.Warnings) == 0 || !strings.Contains(mutation.Warnings[0], "pw/missing") {
		t.Fatalf("expected missing warning, got %v", mutation.Warnings)
	}

	on := true
	initial := EmptyDesired()
	initial = setPackRow(initial, DesiredPack{ID: "pw/a", Source: "github.com/pw/a", Enabled: &on})
	initial = setPackRow(initial, DesiredPack{ID: "pw/b", Enabled: &on})
	initial = setPackRow(initial, DesiredPack{ID: "other/unrelated", Source: "github.com/other/unrelated", Enabled: &on})

	desired := mutation.ApplyTo(initial)
	for _, id := range []string{"pw/a", "pw/b"} {
		row, ok := DesiredPackRow(desired, id)
		if !ok || row.Enabled == nil || *row.Enabled {
			t.Fatalf("present member %s must be explicitly disabled, got row=%+v ok=%t", id, row, ok)
		}
		if PackEnabled(desired, id) {
			t.Fatalf("present member %s still enabled: %+v", id, desired.Packs)
		}
	}
	rowA, _ := DesiredPackRow(desired, "pw/a")
	if rowA.Source != "github.com/pw/a" {
		t.Fatalf("pw/a source was not preserved: %+v", rowA)
	}
	unrelated, ok := DesiredPackRow(desired, "other/unrelated")
	if !ok || unrelated.Enabled == nil || !*unrelated.Enabled || unrelated.Source != "github.com/other/unrelated" {
		t.Fatalf("unrelated pack row was altered: row=%+v ok=%t", unrelated, ok)
	}
}

// Missing flag-only rows do not represent installed packs.
func TestPrepareMetaMemberMutationApplyToPrunesStaleFlagOnlyRowsForMissingMembers(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	stageStockNamespace(t, map[string]map[string]string{
		"pw/a": stockUnits("pw/a"),
	}, MetaPackManifest{
		ID: "acme/kit", Name: "Kit", Version: "1.0.0",
		Members: []string{"pw/a", "pw/missing-flag-only", "pw/missing-installed"},
	})

	mutation, err := PrepareMetaMemberMutation(t.Context(), "acme/kit", false)
	testutil.FailErr(t, "PrepareMetaMemberMutation", err)

	enabled := false
	desired := EmptyDesired()
	desired = setPackRow(desired, DesiredPack{ID: "pw/missing-flag-only", Enabled: &enabled})
	desired = setPackRow(desired, DesiredPack{ID: "pw/missing-installed", Source: "github.com/acme/missing", Enabled: &enabled})

	desired = mutation.ApplyTo(desired)

	if _, ok := DesiredPackRow(desired, "pw/missing-flag-only"); ok {
		t.Fatal("stale flag-only row for a missing member should be pruned")
	}
	row, ok := DesiredPackRow(desired, "pw/missing-installed")
	if !ok {
		t.Fatal("a row naming a real install source must never be pruned")
	}
	if row.Source != "github.com/acme/missing" {
		t.Fatalf("installed row was mutated: %+v", row)
	}
}

func TestRemoveMetaPackStock(t *testing.T) {
	err := RemoveMetaPack(t.Context(), StockMetaPackID)
	if !errors.Is(err, ErrStockMetaPack) {
		t.Fatalf("want ErrStockMetaPack, got %v", err)
	}
}
