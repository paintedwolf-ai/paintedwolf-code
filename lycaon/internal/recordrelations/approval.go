package recordrelations

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/nativemanifest"
)

// ApprovalTier says how hard an operation is to undo.
type ApprovalTier string

const (
	TierReversible   ApprovalTier = nativemanifest.TierReversible
	TierRecoverable  ApprovalTier = nativemanifest.TierRecoverable
	TierIrreversible ApprovalTier = nativemanifest.TierIrreversible
)

// rank orders the tiers, the hardest to undo last. An unknown tier has none.
func (t ApprovalTier) rank() int {
	switch t {
	case TierReversible:
		return 1
	case TierRecoverable:
		return 2
	case TierIrreversible:
		return 3
	}
	return 0
}

// Harder returns the one of two tiers that is harder to undo.
func (t ApprovalTier) Harder(other ApprovalTier) ApprovalTier {
	if other.rank() > t.rank() {
		return other
	}
	return t
}

// RowApproval is what the approval gate and its card know an operation as:
// either how the act is judged and shown, or why no rule can be about it.
type RowApproval struct {
	Tier  ApprovalTier `yaml:"tier,omitempty"`
	Title string       `yaml:"title,omitempty"`
	// Text names values of the row as {column}. A line whose columns are all
	// empty is left out.
	Text string `yaml:"text,omitempty"`
	// IfWrong says what a mistaken yes leads to. An operation that changes only
	// the host's own records, and reversibly, needs none.
	IfWrong  string `yaml:"if_wrong,omitempty"`
	Unjudged string `yaml:"unjudged,omitempty"`
}

var rowColumn = regexp.MustCompile(`\{([a-z_]+)\}`)

func (a RowApproval) validate(effect EffectClass, cols map[string]WriteColumnSpec) error {
	if strings.TrimSpace(a.Unjudged) != "" {
		if a != (RowApproval{Unjudged: a.Unjudged}) {
			return errors.New("approval that is unjudged states nothing else")
		}
		return nil
	}
	if a.Tier.rank() == 0 {
		return fmt.Errorf("approval has unknown tier %q", a.Tier)
	}
	if strings.TrimSpace(a.Title) == "" || strings.TrimSpace(a.Text) == "" {
		return errors.New("approval needs a title and a text, or the reason why no rule can be about the operation")
	}
	if strings.TrimSpace(a.IfWrong) == "" && (a.Tier != TierReversible || effect != EffectHostState) {
		return errors.New("approval needs if_wrong, what a mistaken yes leads to")
	}
	for _, name := range rowColumn.FindAllStringSubmatch(a.Text, -1) {
		if _, ok := cols[name[1]]; !ok {
			return fmt.Errorf("approval text names undeclared column %q", name[1])
		}
	}
	return nil
}

// Describe writes the act of r, a row with the columns cols, in plain words. A
// further line of a value is indented, so that it cannot pass for one of the card.
func (a RowApproval) Describe(cols map[string]WriteColumnSpec, r WriteRequest) string {
	row := maps.Clone(r.Before)
	if row == nil {
		row = map[string]any{}
	}
	maps.Copy(row, r.Values)
	var lines []string
	for line := range strings.Lines(a.Text) {
		line = strings.TrimRight(line, "\n")
		named, filled := false, false
		line = rowColumn.ReplaceAllStringFunc(line, func(name string) string {
			column := name[1 : len(name)-1]
			value := plainText(row[column], cols[column].Shape == ShapeJSON)
			named, filled = true, filled || value != ""
			return strings.ReplaceAll(value, "\n", "\n  ")
		})
		if filled || !named {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	return strings.Join(lines, "\n")
}

// plainText writes a column's value, and JSON without the marks of its form.
func plainText(value any, isJSON bool) string {
	switch v := value.(type) {
	case nil:
		return ""
	case []byte:
		return plainText(string(v), isJSON)
	case string:
		var decoded any
		if isJSON {
			decoder := json.NewDecoder(strings.NewReader(v))
			decoder.UseNumber()
			if decoder.Decode(&decoded) == nil {
				return plainText(decoded, false)
			}
		}
		return v
	case []any:
		var parts []string
		for _, part := range v {
			if text := plainText(part, false); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, ", ")
	case map[string]any:
		var parts []string
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if text := plainText(v[key], false); text != "" {
				parts = append(parts, strings.ReplaceAll(key, "_", " ")+": "+text)
			}
		}
		return strings.Join(parts, "; ")
	default:
		return fmt.Sprint(v)
	}
}

// ApprovalOf returns what the operation with this lasting name declares.
func ApprovalOf(operation string) (RowApproval, bool) {
	for _, relation := range compiled {
		if op, ok := relation.Write.OperationByID(operation); ok {
			return op.Approval, true
		}
	}
	return RowApproval{}, false
}

// ActsOf returns the titles of the operations that stand for a released tool.
func ActsOf(tool string) []string {
	var titles []string
	for _, relation := range compiled {
		if relation.Write == nil {
			continue
		}
		for _, op := range relation.Write.Operations {
			if slices.Contains(op.ReleasedTools, tool) && op.Approval.Title != "" && !slices.Contains(titles, op.Approval.Title) {
				titles = append(titles, op.Approval.Title)
			}
		}
	}
	return titles
}
