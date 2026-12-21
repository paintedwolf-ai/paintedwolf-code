package shell

import (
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

type rowCreditPlan struct {
	relation          recordrelations.Relation
	identityCols      []int
	uncredited        []UncreditedRecordRead
	notedNullIdentity bool
}

func planRowCredit(p *admit.Plan, cols []sqlite.ColumnInfo) rowCreditPlan {
	if p == nil {
		return rowCreditPlan{}
	}
	readEvidence := evidenceRelationsRead(p)
	if len(readEvidence) == 0 {
		return rowCreditPlan{}
	}

	shape := admit.ClassifySelect(p)
	if !shape.PlainSelect {
		reason := UncreditedTransformed
		if shape.Aggregated {
			reason = UncreditedAggregated
		}
		return uncreditedPlan(readEvidence, reason)
	}

	// Map unmodified source columns by folded table name -> folded origin column -> index.
	unmodified := map[string]map[string]int{}
	for i, col := range cols {
		table := admit.Fold(col.TableName)
		origin := admit.Fold(col.OriginName)
		if table == "" || origin == "" {
			continue
		}
		if unmodified[table] == nil {
			unmodified[table] = map[string]int{}
		}
		if _, exists := unmodified[table][origin]; !exists {
			unmodified[table][origin] = i
		}
	}

	var candidates []recordrelations.Relation
	for _, rel := range readEvidence {
		byCol := unmodified[admit.Fold(string(rel.Name))]
		if len(byCol) == 0 {
			continue
		}
		for _, contentCol := range rel.Evidence.Content {
			if _, ok := byCol[admit.Fold(contentCol)]; ok {
				candidates = append(candidates, rel)
				break
			}
		}
	}

	if len(candidates) == 0 {
		return uncreditedPlan(readEvidence, UncreditedTransformed)
	}
	if len(candidates) > 1 {
		return uncreditedPlan(candidates, UncreditedNotIdentified)
	}

	rel := candidates[0]
	tableKey := admit.Fold(string(rel.Name))
	ref, ok := shape.Tables[tableKey]
	if !ok || ref.Count != 1 || ref.Nullable {
		return uncreditedPlan([]recordrelations.Relation{rel}, UncreditedNotIdentified)
	}

	byCol := unmodified[tableKey]
	if len(rel.Evidence.Identity) == 0 {
		return uncreditedPlan([]recordrelations.Relation{rel}, UncreditedNotIdentified)
	}
	idCols := make([]int, len(rel.Evidence.Identity))
	for i, idCol := range rel.Evidence.Identity {
		idx, ok := byCol[admit.Fold(idCol)]
		if !ok {
			return uncreditedPlan([]recordrelations.Relation{rel}, UncreditedNotIdentified)
		}
		idCols[i] = idx
	}

	return rowCreditPlan{
		relation:     rel,
		identityCols: idCols,
	}
}

func evidenceRelationsRead(p *admit.Plan) []recordrelations.Relation {
	seen := map[recordrelations.Name]bool{}
	var out []recordrelations.Relation
	for obj := range p.Reads {
		rel, ok := recordrelations.Lookup(obj.Name)
		if !ok || rel.Evidence.Kind == "" || rel.Evidence.Kind == recordrelations.EvidenceNone {
			continue
		}
		if seen[rel.Name] {
			continue
		}
		seen[rel.Name] = true
		out = append(out, rel)
	}
	slices.SortFunc(out, func(a, b recordrelations.Relation) int {
		return strings.Compare(string(a.Name), string(b.Name))
	})
	return out
}

func uncreditedPlan(rels []recordrelations.Relation, reason string) rowCreditPlan {
	out := rowCreditPlan{uncredited: make([]UncreditedRecordRead, 0, len(rels))}
	for _, rel := range rels {
		out.uncredited = append(out.uncredited, UncreditedRecordRead{
			Relation: string(rel.Name),
			Reason:   reason,
		})
	}
	return out
}

func (c *rowCreditPlan) active() bool {
	return c != nil && c.relation.Name != "" && len(c.identityCols) > 0
}

func (c *rowCreditPlan) rowPin(values []any, rowBytes []byte) (toolcontract.SourcePin, bool) {
	if !c.active() || len(rowBytes) == 0 || !utf8.Valid(rowBytes) {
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

func (c *rowCreditPlan) noteNullIdentity() {
	if c == nil || c.notedNullIdentity || c.relation.Name == "" {
		return
	}
	c.notedNullIdentity = true
	c.uncredited = append(c.uncredited, UncreditedRecordRead{
		Relation: string(c.relation.Name),
		Reason:   UncreditedNotIdentified,
	})
}

func (c *rowCreditPlan) noteCut() {
	if c == nil || c.relation.Name == "" {
		return
	}
	c.uncredited = append(c.uncredited, UncreditedRecordRead{
		Relation: string(c.relation.Name),
		Reason:   UncreditedCut,
	})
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
		if !utf8.Valid(x) || strings.ContainsRune(string(x), 0) {
			return "", false
		}
		return string(x), true
	default:
		return "", false
	}
}
