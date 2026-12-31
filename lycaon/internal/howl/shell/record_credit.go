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
	"github.com/lycaon/lycaon/internal/howl/schema"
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
	servedBy          string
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
		db := schema.Fold(col.DatabaseName)
		table := schema.Fold(col.TableName)
		origin := schema.Fold(col.OriginName)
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
	for _, served := range read {
		rel := served.relation
		tableKey := schema.Fold(string(rel.Name))
		for _, db := range servedBy(tableKey) {
			byCol := unmodified[dbTableKey{db: db, table: tableKey}]
			if len(byCol) == 0 {
				continue
			}
			var contentIdx []int
			_, content := columns(rel)
			for _, contentCol := range content {
				if idx, ok := byCol[schema.Fold(contentCol)]; ok {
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
		var reads []evidenceRead
		for _, c := range candidates {
			reads = addEvidenceRead(reads, c.rel, c.db)
		}
		return uncreditedPlan(reads, UncreditedNotIdentified)
	}

	cand := candidates[0]
	rel := cand.rel
	unidentified := func() rowCreditPlan {
		return uncreditedPlan([]evidenceRead{{relation: rel, servedBy: cand.db}}, UncreditedNotIdentified)
	}
	tableKey := schema.Fold(string(rel.Name))
	ref, ok := shape.Tables[tableKey]
	count, nullable := ref.CountForSchema(cand.db, p.Unqualified(tableKey) == cand.db)
	// A view hides how often it reads the relation, so its identity and content
	// columns can come from different rows.
	throughView := p.ThroughView[admit.Object{DB: cand.db, Name: tableKey}]
	if !ok || count != 1 || nullable || throughView {
		return unidentified()
	}

	byCol := unmodified[dbTableKey{db: cand.db, table: tableKey}]
	identity, _ := columns(rel)
	if len(identity) == 0 {
		return unidentified()
	}
	idCols := make([]int, len(identity))
	for i, idCol := range identity {
		idx, ok := byCol[schema.Fold(idCol)]
		if !ok {
			return unidentified()
		}
		idCols[i] = idx
	}

	return rowCreditPlan{
		relation:     rel,
		servedBy:     cand.db,
		identityCols: idCols,
		contentCols:  cand.contentCols,
	}
}

// evidenceRead is a relation a statement read and the schema that
// served it, or no schema when several did.
type evidenceRead struct {
	relation recordrelations.Relation
	servedBy string
}

func addEvidenceRead(reads []evidenceRead, rel recordrelations.Relation, db string) []evidenceRead {
	for i := range reads {
		if reads[i].relation.Name == rel.Name {
			if reads[i].servedBy != db {
				reads[i].servedBy = ""
			}
			return reads
		}
	}
	return append(reads, evidenceRead{relation: rel, servedBy: db})
}

func relationsRead(p *admit.Plan, shape admit.SelectShape, servedBy func(name string) []string, columns rowColumns) []evidenceRead {
	var out []evidenceRead
	add := func(name, db string) {
		rel, ok := recordrelations.Lookup(name)
		if !ok {
			return
		}
		if _, content := columns(rel); len(content) == 0 {
			return
		}
		out = addEvidenceRead(out, rel, db)
	}
	nonRecordRead := map[string]bool{}
	for obj := range p.Reads {
		db := schema.Fold(obj.DB)
		if slices.Contains(servedBy(obj.Name), db) {
			add(obj.Name, db)
		} else if obj.DB != "" {
			nonRecordRead[schema.Fold(obj.Name)] = true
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
			if count, _ := ref.CountForSchema(db, p.Unqualified(name) == db); count > 0 {
				add(name, db)
			}
		}
	}
	slices.SortFunc(out, func(a, b evidenceRead) int {
		return strings.Compare(string(a.relation.Name), string(b.relation.Name))
	})
	return out
}

func newUncreditedRead(rel recordrelations.Relation, servedBy, reason string) UncreditedRecordRead {
	return UncreditedRecordRead{
		Relation:     string(rel.Name),
		EvidenceKind: string(rel.Evidence.Kind),
		Reason:       reason,
		servedBy:     servedBy,
	}
}

func uncreditedPlan(reads []evidenceRead, reason string) rowCreditPlan {
	out := rowCreditPlan{uncredited: make([]UncreditedRecordRead, 0, len(reads))}
	for _, read := range reads {
		out.uncredited = append(out.uncredited, newUncreditedRead(read.relation, read.servedBy, reason))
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

// hasContent reports whether the row holds any content. A row whose content is
// all NULL, such as a command that still runs, is evidence of nothing.
func (c *rowCreditPlan) hasContent(values []any) bool {
	return slices.ContainsFunc(c.contentCols, func(idx int) bool { return idx >= 0 && idx < len(values) && values[idx] != nil })
}

func (c *rowCreditPlan) rowPin(mode string, values []any, rowBytes []byte) (toolcontract.SourcePin, bool) {
	if !c.active() || len(rowBytes) == 0 || !utf8.Valid(rowBytes) {
		return toolcontract.SourcePin{}, false
	}
	if !c.hasContent(values) {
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
	c.uncredited = append(c.uncredited, newUncreditedRead(c.relation, c.servedBy, UncreditedTransformed))
}

func (c *rowCreditPlan) noteNullIdentity() {
	if c == nil || c.notedNullIdentity || c.relation.Name == "" {
		return
	}
	c.notedNullIdentity = true
	c.uncredited = append(c.uncredited, newUncreditedRead(c.relation, c.servedBy, UncreditedNotIdentified))
}

func (c *rowCreditPlan) noteCut() {
	if c == nil || c.relation.Name == "" {
		return
	}
	c.uncredited = append(c.uncredited, newUncreditedRead(c.relation, c.servedBy, UncreditedCut))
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
