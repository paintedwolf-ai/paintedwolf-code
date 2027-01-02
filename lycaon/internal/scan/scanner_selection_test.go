package scan_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// unreadRegistry can't read the selection and knows the last one.
type unreadRegistry struct {
	scantest.MockRegistry
	last   []scan.ScannerMeta
	unread error
}

func (r *unreadRegistry) SelectForProject(context.Context, string, ...api.ScanCategory) scan.Selection {
	return scan.UnreadSelection(slices.Clone(r.last), r.unread)
}

type fullScanRecorder struct{ scannerIDs []string }

func (r *fullScanRecorder) RequestFull(_ context.Context, _ string, scannerIDs []string, _ api.ScanTrigger, _ scan.FullScanContext) (scan.FullPass, error) {
	r.scannerIDs = scannerIDs
	return scan.FullPass{}, nil
}

// Whoever needs a scanner uses the last selection, and is told of the unreadable
// one when there is none.
func TestUnreadableSelectionIsNotTakenForNoScanner(t *testing.T) {
	unread := errors.New("scanner settings can't be read")
	complete, err := (&scantest.MockRegistry{Scanner: &scantest.MockScanner{IDVal: "known", CategoryList: []api.ScanCategory{api.ScanCategorySAST}}}).List()
	testutil.FailErr(t, "list scanners", err)
	for name, last := range map[string][]scan.ScannerMeta{"none known": nil, "one known": complete} {
		t.Run(name, func(t *testing.T) {
			registry := &unreadRegistry{last: last, unread: unread}
			triggers := &scan.TriggerService{Registry: registry, Gates: scancfg.DefaultGatesConfig()}
			want := unread
			if len(last) > 0 {
				want = nil
			}

			sel, err := scan.RequireSelectedScanners(t.Context(), registry, t.TempDir(), api.ScanCategorySAST)
			var gotScanners []scan.ScannerMeta
			if err == nil {
				gotScanners = sel.Scanners(func(*scancatalog.UnreadSelectionError) {})
			}
			if !errors.Is(err, want) || len(gotScanners) != len(last) {
				t.Errorf("require selected = (%v, %v), want (%d scanners, %v)", gotScanners, err, len(last), want)
			}

			full := &fullScanRecorder{}
			if err := (&scan.WorkflowObligation{Triggers: triggers, Full: full}).OnPhaseEnter(t.Context(), nil, 0, t.TempDir(), map[string]any{
				"categories": []any{string(api.ScanCategorySAST)}, "full": true,
			}); err != nil {
				t.Errorf("phase entry = %v, want nil", err)
			}

			plan, err := triggers.PrepareOverlayPromotion(t.Context(), api.WorkerTask{ID: "job", WorkspacePath: t.TempDir()}, []string{"main.go"}, nil)
			testutil.FailErr(t, "PrepareOverlayPromotion", err)
			if want != nil && plan.InitialFailure != want.Error() || want == nil && plan.ScannerID != "known" {
				t.Errorf("landed change plan = %+v", plan)
			}

			if _, err := scan.SelectedScannerContract(t.Context(), registry, "", "known"); !errors.Is(err, want) {
				t.Errorf("contract of the last known scanner = %v, want %v", err, want)
			}
			if _, err := scan.SelectedScannerContract(t.Context(), registry, "", "another"); !errors.Is(err, unread) {
				t.Errorf("contract of a scanner that may be selected = %v, want %v", err, unread)
			}
		})
	}
}
