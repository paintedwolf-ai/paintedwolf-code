package scan_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// partialRegistry can read only some of the selected scanners.
type partialRegistry struct {
	scantest.MockRegistry
	readable []scan.ScannerMeta
	unread   error
}

func (r *partialRegistry) List(...api.ScanCategory) ([]scan.ScannerMeta, error) {
	return slices.Clone(r.readable), r.unread
}

type fullScanRecorder struct{ scannerIDs []string }

func (r *fullScanRecorder) RequestFull(_ context.Context, _ string, scannerIDs []string, _ api.ScanTrigger, _ scan.FullScanContext) (scan.FullPass, error) {
	r.scannerIDs = scannerIDs
	return scan.FullPass{}, nil
}

// Whoever needs a scanner uses those that can be read, and is told of the
// unreadable selection when there is none.
func TestUnreadableSelectionIsNotTakenForNoScanner(t *testing.T) {
	unread := errors.New("scanner settings can't be read")
	complete, err := (&scantest.MockRegistry{Scanner: &scantest.MockScanner{IDVal: "readable", CategoryList: []api.ScanCategory{api.ScanCategorySAST}}}).List()
	testutil.FailErr(t, "list scanners", err)
	for name, readable := range map[string][]scan.ScannerMeta{"none readable": nil, "one readable": complete} {
		t.Run(name, func(t *testing.T) {
			registry := &partialRegistry{readable: readable, unread: unread}
			triggers := &scan.TriggerService{Registry: registry, Gates: scancfg.DefaultGatesConfig()}
			want := unread
			if len(readable) > 0 {
				want = nil
			}

			full := &fullScanRecorder{}
			err := (&scan.WorkflowObligation{Triggers: triggers, Full: full}).OnPhaseEnter(t.Context(), nil, t.TempDir(), map[string]any{
				"categories": []any{string(api.ScanCategorySAST)}, "full": true,
			})
			if !errors.Is(err, want) || len(full.scannerIDs) != len(readable) {
				t.Errorf("phase entry = %v for %v, want %v", err, full.scannerIDs, want)
			}

			plan, err := triggers.PrepareOverlayPromotion(t.Context(), api.WorkerTask{ID: "job", WorkspacePath: t.TempDir()}, []string{"main.go"}, nil)
			testutil.FailErr(t, "PrepareOverlayPromotion", err)
			if want != nil && plan.InitialFailure != want.Error() || want == nil && plan.ScannerID != "readable" {
				t.Errorf("landed change plan = %+v", plan)
			}

			if _, err := scan.SelectedScannerContract(t.Context(), registry, "", "readable"); !errors.Is(err, want) {
				t.Errorf("contract of the readable scanner = %v, want %v", err, want)
			}
			if _, err := scan.SelectedScannerContract(t.Context(), registry, "", "another"); !errors.Is(err, unread) {
				t.Errorf("contract of a scanner that may be selected = %v, want %v", err, unread)
			}
		})
	}
}
