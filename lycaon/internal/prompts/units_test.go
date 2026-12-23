package prompts_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/promptunit"
	"github.com/lycaon/lycaon/internal/testutil"
)

type recordingUnitRenderer struct {
	rendered []string
}

func (r *recordingUnitRenderer) RenderUnit(_ context.Context, ref string, _ map[string]any) (string, error) {
	r.rendered = append(r.rendered, ref)
	return "  " + ref + "  \n", nil
}

func TestRenderUnitSlotScopesToSingleSlotAndHonorsCancellation(t *testing.T) {
	catalog, err := prompts.UnitCatalogFor(nil)
	testutil.FailErr(t, "UnitCatalogFor", err)
	sel := promptunit.Selection{
		Host: promptunit.HostCoordinator,
		Held: map[string]bool{"command_external_exec": true, "update_progress": true},
	}

	allBlocks, err := prompts.RenderUnitSlots(t.Context(), &recordingUnitRenderer{}, catalog, sel, nil)
	testutil.FailErr(t, "RenderUnitSlots", err)

	rec := &recordingUnitRenderer{}
	got, err := prompts.RenderUnitSlot(t.Context(), rec, catalog, sel, promptunit.SlotProcedures, nil)
	testutil.FailErr(t, "RenderUnitSlot", err)
	if got != allBlocks[string(promptunit.SlotProcedures)] {
		t.Fatalf("RenderUnitSlot(procedures) = %q, want %q", got, allBlocks[string(promptunit.SlotProcedures)])
	}

	wantRefs := make([]string, 0, len(catalog.Rendered(sel)[promptunit.SlotProcedures]))
	for _, u := range catalog.Rendered(sel)[promptunit.SlotProcedures] {
		wantRefs = append(wantRefs, u.Ref)
	}
	if len(wantRefs) == 0 {
		t.Fatal("expected at least one procedures unit for coordinator selection")
	}
	if !slices.Equal(rec.rendered, wantRefs) {
		t.Fatalf("RenderUnitSlot rendered refs = %v, want only procedures slot refs %v", rec.rendered, wantRefs)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	canceledRec := &recordingUnitRenderer{}
	if _, err := prompts.RenderUnitSlot(canceled, canceledRec, catalog, sel, promptunit.SlotProcedures, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("RenderUnitSlot with canceled context err = %v, want context.Canceled", err)
	}
	if len(canceledRec.rendered) != 0 {
		t.Fatalf("RenderUnitSlot rendered %v after context cancellation", canceledRec.rendered)
	}
}
