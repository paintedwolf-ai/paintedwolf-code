package shell

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"modernc.org/sqlite"
)

const (
	// UncreditedTransformed means an evidence relation was read without
	// projecting an unmodified content column, or reshaped before delivery.
	UncreditedTransformed = "transformed"
	// UncreditedAggregated means an evidence relation was read through an
	// aggregate, GROUP BY, HAVING, DISTINCT, window, or compound query.
	UncreditedAggregated = "aggregated"
	// UncreditedCut means an eligible row's bytes were truncated, cut, or
	// screened before reaching the model.
	UncreditedCut = "cut"
	// UncreditedNotIdentified means an unmodified content column was projected,
	// but the row's identity was not proven by unmodified provenance from a
	// single non-nullable reference.
	UncreditedNotIdentified = "not_identified"
)

type sourceMappingRecorder interface {
	RecordSourceMapping(toolcontract.StreamSourceMapping) error
}

// rowPlans holds what one statement's rows carry. Evidence and message reads
// are planned apart, so a join of both costs neither its credit.
type rowPlans struct {
	credit rowCreditPlan
	reads  rowCreditPlan
}

func planRows(p *admit.Plan, cols []sqlite.ColumnInfo, servedBy func(name string) []string) rowPlans {
	return rowPlans{
		credit: planRowCredit(p, cols, servedBy, evidenceColumns),
		reads:  planRowCredit(p, cols, servedBy, readColumns),
	}
}

func (r *rowPlans) active() bool {
	return r != nil && (r.credit.active() || r.reads.active())
}

// pins names every record one rendered row carries whole.
func (r *rowPlans) pins(mode string, values []any, rowBytes []byte) []toolcontract.SourcePin {
	if r == nil {
		return nil
	}
	var pins []toolcontract.SourcePin
	for _, plan := range []*rowCreditPlan{&r.credit, &r.reads} {
		if pin, ok := plan.rowPin(mode, values, rowBytes); ok {
			pins = append(pins, pin)
		}
	}
	return pins
}

// rowColumns selects the catalog columns a plan needs from a relation; no
// content columns means the relation takes no part in it.
type rowColumns func(recordrelations.Relation) (identity, content []string)

func evidenceColumns(rel recordrelations.Relation) (identity, content []string) {
	if rel.Evidence.Kind == "" || rel.Evidence.Kind == "none" {
		return nil, nil
	}
	return rel.Evidence.Identity, rel.Evidence.Content
}

func readColumns(rel recordrelations.Relation) (identity, content []string) {
	return rel.ReadColumns.Identity, rel.ReadColumns.Content
}

type rowCreditPlan struct {
	relation          recordrelations.Relation
	identityCols      []int
	contentCols       []int
	uncredited        []UncreditedRecordRead
	notedNullIdentity bool
	notedTransformed  bool
}

type dbTableKey struct {
	db    string
	table string
}

// planRowCredit decides which delivered columns identify and carry one record
// of a relation that columns selects.
// servedBy names the schemas whose table of that name is a bound relation, so a
// table the statement's author made under a relation's name never earns credit.
func planRowCredit(p *admit.Plan, cols []sqlite.ColumnInfo, servedBy func(name string) []string, columns rowColumns) rowCreditPlan {
	if p == nil {
		return rowCreditPlan{}
	}
	shape := admit.ClassifySelect(p)
	read := relationsRead(p, shape, servedBy, columns)
	if len(read) == 0 {
		return rowCreditPlan{}
	}

	if !shape.PlainSelect {
		reason := UncreditedTransformed
		if shape.Aggregated {
			reason = UncreditedAggregated
		}
		return uncreditedPlan(read, reason)
	}

	// Map unmodified source columns by (serving schema, folded table) -> folded origin column -> index.
	// Namesakes in schemas that do not serve the relation are ignored.
	unmodified := map[dbTableKey]map[string]int{}
	for i, col := range cols {
		db := admit.Fold(col.DatabaseName)
		table := admit.Fold(col.TableName)
		origin := admit.Fold(col.OriginName)
		if table == "" || origin == "" || !slices.Contains(servedBy(table), db) {
			continue
		}
		key := dbTableKey{db: db, table: table}
		if unmodified[key] == nil {
			unmodified[key] = map[string]int{}
		}
		if _, exists := unmodified[key][origin]; !exists {
			unmodified[key][origin] = i
		}
	}

	type candidate struct {
		rel         recordrelations.Relation
		db          string
		contentCols []int
	}
	var candidates []candidate
	for _, rel := range read {
		tableKey := admit.Fold(string(rel.Name))
		for _, db := range servedBy(tableKey) {
			byCol := unmodified[dbTableKey{db: db, table: tableKey}]
			if len(byCol) == 0 {
				continue
			}
			var contentIdx []int
			_, content := columns(rel)
			for _, contentCol := range content {
				if idx, ok := byCol[admit.Fold(contentCol)]; ok {
					contentIdx = append(contentIdx, idx)
				}
			}
			if len(contentIdx) > 0 {
				candidates = append(candidates, candidate{rel: rel, db: db, contentCols: contentIdx})
			}
		}
	}

	if len(candidates) == 0 {
		return uncreditedPlan(read, UncreditedTransformed)
	}
	if len(candidates) > 1 {
		rels := make([]recordrelations.Relation, 0, len(candidates))
		seen := map[recordrelations.Name]bool{}
		for _, c := range candidates {
			if !seen[c.rel.Name] {
				seen[c.rel.Name] = true
				rels = append(rels, c.rel)
			}
		}
		return uncreditedPlan(rels, UncreditedNotIdentified)
	}

	cand := candidates[0]
	rel := cand.rel
	tableKey := admit.Fold(string(rel.Name))
	ref, ok := shape.Tables[tableKey]
	count, nullable := ref.CountForSchema(cand.db, true)
	// A view hides how often it reads the relation, so its identity and content
	// columns can come from different rows.
	throughView := p.ThroughView[admit.Object{DB: cand.db, Name: tableKey}]
	if !ok || count != 1 || nullable || throughView {
		return uncreditedPlan([]recordrelations.Relation{rel}, UncreditedNotIdentified)
	}

	byCol := unmodified[dbTableKey{db: cand.db, table: tableKey}]
	identity, _ := columns(rel)
	if len(identity) == 0 {
		return uncreditedPlan([]recordrelations.Relation{rel}, UncreditedNotIdentified)
	}
	idCols := make([]int, len(identity))
	for i, idCol := range identity {
		idx, ok := byCol[admit.Fold(idCol)]
		if !ok {
			return uncreditedPlan([]recordrelations.Relation{rel}, UncreditedNotIdentified)
		}
		idCols[i] = idx
	}

	return rowCreditPlan{
		relation:     rel,
		identityCols: idCols,
		contentCols:  cand.contentCols,
	}
}

func relationsRead(p *admit.Plan, shape admit.SelectShape, servedBy func(name string) []string, columns rowColumns) []recordrelations.Relation {
	seen := map[recordrelations.Name]bool{}
	var out []recordrelations.Relation
	add := func(name string) {
		rel, ok := recordrelations.Lookup(name)
		if !ok || seen[rel.Name] {
			return
		}
		if _, content := columns(rel); len(content) == 0 {
			return
		}
		seen[rel.Name] = true
		out = append(out, rel)
	}
	nonRecordRead := map[string]bool{}
	for obj := range p.Reads {
		if slices.Contains(servedBy(obj.Name), admit.Fold(obj.DB)) {
			add(obj.Name)
		} else if obj.DB != "" {
			nonRecordRead[admit.Fold(obj.Name)] = true
		}
	}
	// Column-free virtual-table aggregates such as SELECT count(*) FROM messages
	// do not fire SQLite AuthRead per column; fall back to FROM-clause table
	// references a schema serves when not shadowed by a non-record read.
	for name, ref := range shape.Tables {
		if nonRecordRead[name] {
			continue
		}
		for _, db := range servedBy(name) {
			if count, _ := ref.CountForSchema(db, true); count > 0 {
				add(name)
				break
			}
		}
	}
	slices.SortFunc(out, func(a, b recordrelations.Relation) int {
		return strings.Compare(string(a.Name), string(b.Name))
	})
	return out
}

// DirectRecordQuery returns an executable read-only sqlite3 query that projects
// the relation's unmodified identity and content columns against the records
// database, or "" if the relation requires table-valued function arguments or
// lives in a root database that needs an explicit typed database operand.
func DirectRecordQuery(rel recordrelations.Relation) string {
	if rel.Database != recordrelations.RecordsDatabase {
		return ""
	}
	return DirectRecordQueryForDatabase(rel, recordrelations.RecordsDatabase, "$db/records.db")
}

// DirectRecordQueryForDatabase returns an executable read-only sqlite3 query
// targeting dbOperand for rel when dbKind matches rel.Database, or "" if rel
// cannot be addressed by that database or requires table-valued function arguments.
func DirectRecordQueryForDatabase(rel recordrelations.Relation, dbKind recordrelations.Database, dbOperand string) string {
	dbOperand = strings.TrimSpace(dbOperand)
	if rel.Name == "" || dbOperand == "" || rel.Database != dbKind || len(rel.Arguments) > 0 || len(rel.Evidence.Identity) == 0 || len(rel.Evidence.Content) == 0 {
		return ""
	}
	cols := make([]string, 0, len(rel.Evidence.Identity)+len(rel.Evidence.Content))
	seen := map[string]bool{}
	for _, c := range append(append([]string(nil), rel.Evidence.Identity...), rel.Evidence.Content...) {
		if !seen[c] {
			seen[c] = true
			cols = append(cols, c)
		}
	}
	q := "SELECT " + strings.Join(cols, ", ") + " FROM " + string(rel.Name)
	if len(rel.Requires) > 0 {
		preds := make([]string, 0, len(rel.Requires))
		for _, req := range rel.Requires {
			if req.Column == "" || req.From.Relation == "" || req.From.Column == "" {
				return ""
			}
			sub := "SELECT " + req.From.Column + " FROM " + string(req.From.Relation)
			if req.From.Order != "" {
				sub += " ORDER BY " + req.From.Order + " DESC"
			}
			sub += " LIMIT 1"
			preds = append(preds, req.Column+" = ("+sub+")")
		}
		q += " WHERE " + strings.Join(preds, " AND ")
	}
	return `sqlite3 -readonly "` + dbOperand + `" "` + q + `"`
}

func newUncreditedRead(rel recordrelations.Relation, reason string) UncreditedRecordRead {
	return UncreditedRecordRead{
		Relation:     string(rel.Name),
		EvidenceKind: string(rel.Evidence.Kind),
		Reason:       reason,
		DirectQuery:  DirectRecordQuery(rel),
	}
}

func uncreditedPlan(rels []recordrelations.Relation, reason string) rowCreditPlan {
	out := rowCreditPlan{uncredited: make([]UncreditedRecordRead, 0, len(rels))}
	for _, rel := range rels {
		out.uncredited = append(out.uncredited, newUncreditedRead(rel, reason))
	}
	return out
}

func (c *rowCreditPlan) active() bool {
	return c != nil && c.relation.Name != "" && len(c.identityCols) > 0
}

// lossyForMode reports whether formatting values in mode would alter or
// truncate any projected content or identity column (e.g. JSON cutting at NUL,
// blobs, invalid UTF-8, or column/line whitespace normalization).
func (c *rowCreditPlan) lossyForMode(mode string, values []any) bool {
	if !c.active() {
		return false
	}
	check := func(idx int) bool {
		if idx < 0 || idx >= len(values) {
			return false
		}
		switch x := values[idx].(type) {
		case nil:
			return false
		case []byte:
			return true
		case string:
			if !utf8.ValidString(x) || strings.ContainsRune(x, 0) {
				return true
			}
			if mode == "line" && strings.HasSuffix(x, "\n") {
				return true
			}
			if mode == "column" && (strings.Contains(x, "\r\n") || strings.Contains(x, "\t") || strings.HasSuffix(x, "\n")) {
				return true
			}
		}
		return false
	}
	for _, idx := range c.contentCols {
		if check(idx) {
			return true
		}
	}
	for _, idx := range c.identityCols {
		if check(idx) {
			return true
		}
	}
	return false
}

func (c *rowCreditPlan) rowPin(mode string, values []any, rowBytes []byte) (toolcontract.SourcePin, bool) {
	if !c.active() || len(rowBytes) == 0 || !utf8.Valid(rowBytes) {
		return toolcontract.SourcePin{}, false
	}
	if c.lossyForMode(mode, values) {
		c.noteTransformed()
		return toolcontract.SourcePin{}, false
	}
	parts := make([]string, len(c.identityCols))
	for i, idx := range c.identityCols {
		if idx < 0 || idx >= len(values) {
			c.noteNullIdentity()
			return toolcontract.SourcePin{}, false
		}
		part, ok := formatIdentityValue(values[idx])
		if !ok {
			c.noteNullIdentity()
			return toolcontract.SourcePin{}, false
		}
		parts[i] = url.PathEscape(part)
	}
	identity := strings.Join(parts, "/")
	sum := sha256.Sum256(rowBytes)
	digest := hex.EncodeToString(sum[:])
	return toolcontract.SourcePin{
		SourceID:       "record:" + string(c.relation.Name) + "/" + identity,
		Revision:       digest,
		SHA256:         digest,
		Representation: toolcontract.UTF8SourceBytes,
		StartByte:      0,
		EndByte:        int64(len(rowBytes)),
	}, true
}

func (c *rowCreditPlan) noteTransformed() {
	if c == nil || c.notedTransformed || c.relation.Name == "" {
		return
	}
	c.notedTransformed = true
	c.uncredited = append(c.uncredited, newUncreditedRead(c.relation, UncreditedTransformed))
}

func (c *rowCreditPlan) noteNullIdentity() {
	if c == nil || c.notedNullIdentity || c.relation.Name == "" {
		return
	}
	c.notedNullIdentity = true
	c.uncredited = append(c.uncredited, newUncreditedRead(c.relation, UncreditedNotIdentified))
}

func (c *rowCreditPlan) noteCut() {
	if c == nil || c.relation.Name == "" {
		return
	}
	c.uncredited = append(c.uncredited, newUncreditedRead(c.relation, UncreditedCut))
}

func formatIdentityValue(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "", false
	case string:
		if !utf8.ValidString(x) || strings.ContainsRune(x, 0) {
			return "", false
		}
		return x, true
	case int64:
		return strconv.FormatInt(x, 10), true
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), true
	case []byte:
		if !utf8.Valid(x) || bytes.IndexByte(x, 0) >= 0 {
			return "", false
		}
		return string(x), true
	default:
		return "", false
	}
}
