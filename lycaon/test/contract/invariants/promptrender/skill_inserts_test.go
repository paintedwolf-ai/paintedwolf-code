package promptrender

import (
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolvocab"
)

// Every INSERT statement on the first page of a bundled skill compiles, is
// admitted for its reader, executes in SQLite, and produces rows that pass
// the declared relation schema (and delivery validation for deliveries).
// Every skill gated on an insert operation — and every repaired INSERT-leading
// skill — must show a working INSERT statement on its first page.
func TestSkillFirstPageInsertsWork(t *testing.T) {
	t.Parallel()
	defer holdRecipients()()

	stock, err := LoadStock(t.Context())
	requireRender(t, err)
	loadedSkills, err := StockSkills(stock)
	requireRender(t, err)
	operations, err := extpacks.LoadEffectiveOperationSchemas(stock.Catalog)
	requireRender(t, err)
	view := &catalogview.View{OperationSchemas: operations}

	coordinators, err := cachedCoordinatorPairs()
	requireRender(t, err)
	workers, err := cachedWorkerPairs()
	requireRender(t, err)

	type readerCase struct {
		label  string
		reader prompts.Reader
	}
	var readers []readerCase
	for _, c := range coordinators {
		if c.state.Overlay.ID == "stock" &&
			c.auth.Reader.CanChangeRecord("user_questions.insert") &&
			c.auth.Reader.CanChangeRecord("user_questions.insert_secret") &&
			c.auth.Reader.CanChangeRecord("workers.insert") &&
			c.auth.Reader.CanChangeRecord("plan.insert") {
			readers = append(readers, readerCase{label: "coordinator:" + c.state.ID, reader: c.auth.Reader})
			break
		}
	}
	for _, w := range workers {
		if w.ws.Overlay.ID == "stock" &&
			w.auth.Reader.CanChangeRecord("decision_requests.insert") &&
			w.auth.Reader.CanChangeRecord("deliveries.insert") &&
			w.auth.Reader.Mints()["read"] {
			readers = append(readers, readerCase{label: "worker:" + w.ws.ID, reader: w.auth.Reader})
			break
		}
	}
	if len(readers) != 2 {
		t.Fatalf("selected %d readers, want 1 coordinator and 1 worker", len(readers))
	}

	mustHaveInsert := map[string]bool{
		"ask-for-a-decision":               true,
		"orchestrate-a-large-task":         true,
		"use-secrets-without-reading-them": true,
		"survey-a-threat-model":            true,
		"commit-in-logical-groups":         true,
	}

	totalExecuted := 0
	for _, rc := range readers {
		vars, err := prompts.SkillVars(rc.reader)
		requireRender(t, err)
		for _, sk := range loadedSkills {
			if sk.Project || !toolvocab.SkillToolsOfferedForReader(sk, rc.reader) {
				continue
			}
			rendered, err := RenderSkill(t.Context(), sk, vars)
			requireRender(t, err)
			var body string
			for _, part := range rendered {
				if !part.Resource {
					body = part.Text
					break
				}
			}

			if viols := offeredStatementViolations(body, rc.reader); len(viols) > 0 {
				t.Errorf("%s/%s: offered statement violations: %+v", rc.label, sk.Name, viols)
			}

			inserts := extractSkillInserts(body)
			gatedOnInsert := false
			for _, op := range sk.AnyOfOperations() {
				if strings.HasSuffix(op, ".insert") {
					gatedOnInsert = true
					break
				}
			}
			if (gatedOnInsert || mustHaveInsert[sk.Name]) && len(inserts) == 0 {
				// Only require when this reader actually has a write op the skill teaches.
				if skillTeachesInsertForReader(sk.Name, rc.reader) {
					t.Errorf("%s/%s: INSERT-leading skill has no runnable INSERT statement on its first page", rc.label, sk.Name)
				}
			}

			for _, stmt := range inserts {
				change, ok := readRecordChange(stmt)
				if !ok || change.form != recordrelations.WriteFormInsert {
					continue
				}
				if err := executeAndValidateSkillInsert(t, change.relation, stmt, view, rc.reader); err != nil {
					t.Errorf("%s/%s (%s): %v\n%s", rc.label, sk.Name, change.relation, err, stmt)
					continue
				}
				totalExecuted++
			}
		}
	}
	if totalExecuted == 0 {
		t.Fatal("executed 0 skill INSERT statements")
	}
}

func skillTeachesInsertForReader(name string, r prompts.Reader) bool {
	switch name {
	case "ask-for-a-decision":
		return r.CanChangeRecord("user_questions.insert") || r.CanChangeRecord("decision_requests.insert")
	case "orchestrate-a-large-task":
		return r.CanChangeRecord("workers.insert")
	case "use-secrets-without-reading-them":
		return r.CanChangeRecord("user_questions.insert_secret")
	case "survey-a-threat-model":
		return r.CanChangeRecord("deliveries.insert")
	case "commit-in-logical-groups":
		return r.CanChangeRecord("plan.insert")
	default:
		return true
	}
}

func extractSkillInserts(text string) []string {
	var out []string
	for _, match := range recordsCall.FindAllStringSubmatchIndex(text, -1) {
		if match[2] >= 0 {
			continue // -readonly
		}
		rest := text[match[1]:]
		statement := quotedSQL.FindStringSubmatch(rest)
		if statement == nil {
			statement = singleQuotedSQL.FindStringSubmatch(rest)
		}
		if statement == nil {
			statement = heredocSQL.FindStringSubmatch(rest)
		}
		if statement == nil {
			continue
		}
		if insertChange.MatchString(statement[1]) {
			out = append(out, statement[1])
		}
	}
	return out
}

func executeAndValidateSkillInsert(t *testing.T, relName recordrelations.Name, statement string, view *catalogview.View, reader prompts.Reader) error {
	t.Helper()
	if relName == recordrelations.Deliveries {
		filled := filledDelivery.Replace(statement)
		return deliver(t, filled, view, heldObservations(reader.Mints()))
	}
	rel, ok := recordrelations.Lookup(string(relName))
	if !ok || rel.Write == nil {
		return fmt.Errorf("unknown or read-only relation %q", relName)
	}
	store, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	store.SetMaxOpenConns(1)

	columns := slices.Sorted(maps.Keys(rel.Write.Columns))
	if _, err := store.ExecContext(t.Context(), "CREATE TABLE "+string(relName)+"("+strings.Join(columns, ", ")+")"); err != nil {
		return fmt.Errorf("create table %s: %w", relName, err)
	}
	if _, err := store.ExecContext(t.Context(), statement); err != nil {
		return fmt.Errorf("exec SQL: %w", err)
	}
	rows, err := store.QueryContext(t.Context(), "SELECT "+strings.Join(columns, ", ")+" FROM "+string(relName))
	if err != nil {
		return fmt.Errorf("select rows: %w", err)
	}
	defer func() { _ = rows.Close() }()

	count := 0
	for rows.Next() {
		count++
		cells := make([]any, len(columns))
		scanned := make([]any, len(columns))
		for i := range cells {
			scanned[i] = &cells[i]
		}
		if err := rows.Scan(scanned...); err != nil {
			return fmt.Errorf("scan row %d: %w", count, err)
		}
		row := map[string]any{}
		var present []string
		for i, col := range columns {
			if cells[i] != nil {
				row[col] = cells[i]
				present = append(present, col)
			}
		}
		found, err := view.CheckRow(recordrelations.WriteRequest{
			Relation: relName,
			Op:       recordrelations.RequestInsert,
			Position: count,
			Columns:  present,
			Values:   row,
		})
		if err != nil {
			return fmt.Errorf("check row %d: %w", count, err)
		}
		if len(found.Faults) > 0 {
			return fmt.Errorf("row %d failed schema check: %+v", count, found.Faults)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("statement inserted 0 rows")
	}
	return nil
}
