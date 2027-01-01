package promptrender

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	citedPath = "src/app.go"
	citedText = "func main() {}"
	citedPage = "https://example.com/guide"
)

// citable is what a worker can name as the source of a finding.
type citable struct{ file, page, scan, program bool }

// heldObservations are results of each kind that the reader can hold, and of no
// other, by the handles that an example names them with.
func heldObservations(held map[string]bool) evidence.Ledger {
	var out []evidence.Record
	if held["read"] {
		out = append(out, evidence.Record{
			Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: citedPath,
			LineRanges: []evidence.LineRange{{Start: 7, End: 7}}, Body: []string{hostmarker.FormatNumberedLines([]string{citedText}, 7)},
		})
	}
	if held["web"] {
		out = append(out, evidence.Record{Handle: "web#1", Kind: "web", Shape: evidence.ShapeURL, URL: citedPage})
	}
	if held["scan"] {
		out = append(out, evidence.Record{Handle: "scan#1", Kind: "scan", Shape: evidence.ShapeArtifact})
	}
	if held["command"] {
		out = append(out, evidence.Record{Handle: "command#1", Kind: "command", Shape: evidence.ShapeCommand})
	}
	return evidence.AssembleLedger(out)
}

var filledDelivery = strings.NewReplacer(
	"<line>", "7", "'PATH'", "'"+citedPath+"'", "THAT LINE AS SHOWN", citedText, "ADDRESS AS RETURNED", citedPage, "#N'", "#1'",
)

// deliver runs the statement and hands its row to the checks that a delivery
// passes before it is accepted.
func deliver(t *testing.T, statement string, view *catalogview.View, ev evidence.Ledger) error {
	t.Helper()
	store, err := sql.Open("sqlite", ":memory:")
	requireRender(t, err)
	defer func() { requireRender(t, store.Close()) }()
	store.SetMaxOpenConns(1)
	deliveries, ok := recordrelations.Lookup(string(recordrelations.Deliveries))
	if !ok {
		t.Fatal("no relation takes deliveries")
	}
	columns := slices.Sorted(maps.Keys(deliveries.Write.Columns))
	if _, err := store.ExecContext(t.Context(), "CREATE TABLE deliveries("+strings.Join(columns, ", ")+")"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ExecContext(t.Context(), statement); err != nil {
		return err
	}
	cells, scanned := make([]any, len(columns)), make([]any, len(columns))
	for i := range cells {
		scanned[i] = &cells[i]
	}
	requireRender(t, store.QueryRowContext(t.Context(), "SELECT "+strings.Join(columns, ", ")+" FROM deliveries").Scan(scanned...))
	row := map[string]any{}
	for i, name := range columns {
		row[name] = cells[i]
	}
	found, err := view.CheckRow(recordrelations.WriteRequest{
		Relation: recordrelations.Deliveries, Op: recordrelations.RequestInsert, Position: 1, Columns: columns, Values: row,
	})
	requireRender(t, err)
	if len(found.Faults) > 0 {
		return fmt.Errorf("the columns do not take the row: %+v", found.Faults)
	}
	submitted := false
	_, err = workerdeliveries.RowPreparer{Submit: func(_ context.Context, values map[string]any) (*api.WorkerReportAcceptance, error) {
		submitted = true
		report, err := workercompletion.DecodeReport(values)
		if err != nil {
			return nil, err
		}
		if len(report.Findings) == 0 || len(report.CoverageGaps) == 0 {
			return nil, errors.New("the example shows no finding or no gap")
		}
		findings := make([]guidance.WorkerFindingInput, len(report.Findings))
		for i, f := range report.Findings {
			findings[i] = guidance.WorkerFindingInput{Path: f.Path, Line: f.Line, Excerpt: f.Excerpt, Evidence: f.Evidence}
		}
		if got := guidance.EvaluateWorkerCitations(evidence.CitationRoots{}, findings, report.CitedURLs, guidance.WorkerNarrativeInput{}, ev); got.Code != "" {
			return nil, fmt.Errorf("%s: %v", got.Code, got.Offenders)
		}
		return &api.WorkerReportAcceptance{}, nil
	}}.Prepare(t.Context(), recordcommits.Commit{}, []recordrelations.WriteRequest{{Relation: recordrelations.Deliveries, Values: row}})
	if submitted && err != nil && strings.Contains(err.Error(), "worker report is incomplete") {
		// The checks passed; only the runtime fills the accepted report.
		return nil
	}
	return err
}

// Every worker is shown a delivery that the host accepts once it holds the
// worker's own observations, on any request and on the last one of a round.
func TestEveryShownDeliveryIsAccepted(t *testing.T) {
	t.Parallel()
	defer holdRecipients()()
	stock, err := LoadStock(t.Context())
	requireRender(t, err)
	workers, err := cachedWorkerPairs()
	requireRender(t, err)
	engines, views := map[string]*prompts.FileTemplateEngine{}, map[string]*catalogview.View{}
	tried, covered := map[string]bool{}, map[citable]int{}
	for _, w := range workers {
		if !rendersWorkerPersona(w.ws) {
			continue
		}
		last, err := w.auth.Reader.Restricted([]string{toolcontract.ToolCommand})
		requireRender(t, err)
		for request, reader := range map[string]prompts.Reader{"any": w.auth.Reader, "last": last} {
			if !reader.CanChangeRecord("deliveries.insert") {
				continue
			}
			revision := engineRev(stock, w.ws.Overlay)
			if engines[revision] == nil {
				engines[revision] = engineForOverlay(stock, w.ws.Overlay)
				catalog := stock.Catalog
				if w.ws.Overlay.Catalog != nil {
					catalog = w.ws.Overlay.Catalog
				}
				operations, err := extpacks.LoadEffectiveOperationSchemas(catalog)
				requireRender(t, err)
				views[revision] = &catalogview.View{OperationSchemas: operations}
			}
			vars, err := prompts.Vars(reader, nil)
			requireRender(t, err)
			text, err := engines[revision].Render(t.Context(), "partials/act-deliver.md", vars)
			requireRender(t, err)
			held := reader.Mints()
			kinds := citable{held["read"], held["web"], held["scan"], vars["command_runs_programs"] == true}
			key := fmt.Sprint(revision, kinds, text)
			if tried[key] {
				continue
			}
			tried[key] = true
			covered[kinds]++
			at := recordsCall.FindStringIndex(text)
			if at == nil {
				t.Errorf("%s, %s request: no delivery is shown", w.ws.ID, request)
				continue
			}
			statement := heredocSQL.FindStringSubmatch(text[at[1]:])
			if statement == nil {
				t.Errorf("%s, %s request: no statement is shown", w.ws.ID, request)
				continue
			}
			filled := filledDelivery.Replace(statement[1])
			if strings.Contains(filled, citedPage) != held["web"] || strings.Contains(filled, citedPath) != held["read"] {
				t.Errorf("%s, %s request: the example does not fit %+v:\n%s", w.ws.ID, request, kinds, filled)
			}
			if err := deliver(t, filled, views[revision], heldObservations(held)); err != nil {
				t.Errorf("%s, %s request: %v\n%s", w.ws.ID, request, err, filled)
			}
		}
	}
	for _, want := range []citable{
		{page: true}, {page: true, scan: true},
		{file: true, program: true}, {file: true, scan: true, program: true},
		{file: true, page: true, scan: true, program: true},
	} {
		if covered[want] == 0 {
			t.Errorf("no worker can cite exactly %+v; seen %v", want, covered)
		}
	}
}
