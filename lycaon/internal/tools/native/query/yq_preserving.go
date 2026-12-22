package query

import (
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
	"github.com/mikefarah/yq/v4/pkg/yqlib"
)

var jsonDecimalLiteralPattern = regexp.MustCompile(`^-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$`)

// isSameFormatStructuredTarget reports whether an ordinary nonsecret yq -i
// invocation targets JSON, YAML, or TOML without explicit format conversion.
// Formatting switches (-P, -I, -N, -0) and eval-all never bypass loss checks.
func (r *yqRun) isSameFormatStructuredTarget() (explicitInput string, ok bool) {
	rawIn := yqOption(r.inv, "-p", "auto")
	rawOut := yqOption(r.inv, "-o", "auto")
	inAuto := rawIn == "" || rawIn == "auto" || rawIn == "a"
	outAuto := rawOut == "" || rawOut == "auto" || rawOut == "a"
	if !inAuto {
		explicitInput = normalizeStructuredFormat(rawIn)
		if explicitInput == "" {
			return "", false
		}
	}
	resolvedIn := normalizeStructuredFormat(r.input)
	if resolvedIn == "" {
		return "", false
	}
	if r.inv.flag("-j") {
		return explicitInput, resolvedIn == "json"
	}
	if !outAuto {
		resolvedOut := normalizeStructuredFormat(rawOut)
		if resolvedOut == "" || resolvedOut != resolvedIn {
			// Explicit format conversion (e.g. -o json on YAML) keeps existing semantics.
			return "", false
		}
	}
	return explicitInput, true
}

func (r *yqRun) usePreservingEncoder() bool {
	return !r.all && len(r.files) == 1 && !r.inv.flag("-P") && !r.inv.flag("-I") && !r.inv.flag("-N") && !r.inv.flag("-0")
}

func normalizeStructuredFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "json":
		return "json"
	case "yaml", "yml":
		return "yaml"
	case "toml":
		return "toml"
	default:
		return ""
	}
}

// inPlacePreserving enforces jq-edit's loss checks on all same-format JSON,
// YAML, and TOML in-place yq edits before any mutation, and uses the
// target-format preserving encoder when no explicit reformatting switch is set.
func (r *yqRun) inPlacePreserving(displayPath string, src *source, destination toolcontract.ExecutionRevision, explicitInput string) (handled bool, err error) {
	if r.inv.flag("-0") {
		return true, r.inv.usage("-0", "no NUL separator for same-format in-place structured edit")
	}
	doc, err := nativejq.OpenPreservingDocument(displayPath, explicitInput, src.text)
	if err != nil {
		return true, err
	}
	maxBytes := r.inv.owners.limit("whole_file_bytes")
	if doc.Format() == "json" {
		if len(r.files) > 1 {
			return true, safecmd.Reject("JQ_EDIT_LOSSY", map[string]any{
				"path": displayPath, "format": "json", "kind": "multi_input",
			})
		}
		var (
			hasExplicitIndent bool
			indentUnit        string
		)
		if indentText, hasIndent := r.inv.value("-I"); hasIndent {
			n, convErr := strconv.Atoi(strings.TrimPrefix(indentText, "="))
			if convErr != nil || n < 0 {
				return true, r.fail(errors.New("indent must not be negative"))
			}
			if maxBytes > 0 && int64(n) > maxBytes {
				return true, tools.CommandLimitExceeded("whole_file_bytes", maxBytes, int64(n))
			}
			hasExplicitIndent = true
			indentUnit = strings.Repeat(" ", n)
		} else if r.inv.flag("-P") {
			hasExplicitIndent = true
			indentUnit = "  "
		}
		// Always evaluate single-file JSON through the exact UseNumber
		// CandidateNode tree (including under -I, -P, -N, and eval-all) so
		// whitespace/formatting switches never round high-precision decimals.
		nodes, err := r.evaluatePreservingJSON(doc, src.label)
		if err != nil {
			return true, r.fail(err)
		}
		values := make([]any, 0, len(nodes))
		for _, node := range nodes {
			v, err := candidateNodeToValue(node)
			if err != nil {
				return true, r.fail(err)
			}
			values = append(values, v)
		}
		var encoded string
		if hasExplicitIndent {
			encoded, err = doc.EncodeWithIndentLimit(r.expression, values, indentUnit, maxBytes)
		} else {
			encoded, err = doc.EncodeWithLimit(r.expression, values, maxBytes)
		}
		if err != nil {
			var budgetErr *nativejq.BudgetExceededError
			if errors.As(err, &budgetErr) {
				return true, tools.CommandLimitExceeded("whole_file_bytes", budgetErr.Limit, budgetErr.Observed)
			}
			return true, err
		}
		if encoded == src.text {
			return true, nil
		}
		work := &queryWorking{inv: r.inv}
		defer work.Close()
		if err := work.resize(int64(len(encoded))); err != nil {
			return true, err
		}
		return true, r.inv.publishText(src, destination, encoded, work)
	}
	if !r.usePreservingEncoder() {
		// Loss checks passed; allow explicit formatting flags (-P/-I/-N) or
		// multi-file eval-all to render with the requested yqlib printer.
		return false, nil
	}
	collector := &candidateCollector{}
	if err := r.evaluate(collector); err != nil {
		return true, r.fail(err)
	}
	values := make([]any, 0, len(collector.nodes))
	for _, node := range collector.nodes {
		v, err := candidateNodeToValue(node)
		if err != nil {
			return true, r.fail(err)
		}
		values = append(values, v)
	}
	encoded, err := doc.EncodeWithLimit(r.expression, values, maxBytes)
	if err != nil {
		var budgetErr *nativejq.BudgetExceededError
		if errors.As(err, &budgetErr) {
			return true, tools.CommandLimitExceeded("whole_file_bytes", budgetErr.Limit, budgetErr.Observed)
		}
		return true, err
	}
	if encoded == src.text {
		return true, nil
	}
	work := &queryWorking{inv: r.inv}
	defer work.Close()
	if err := work.resize(int64(len(encoded))); err != nil {
		return true, err
	}
	return true, r.inv.publishText(src, destination, encoded, work)
}

func (r *yqRun) evaluatePreservingJSON(doc *nativejq.PreservingDocument, label string) ([]*yqlib.CandidateNode, error) {
	expr := r.expression
	if expr == "" {
		expr = "."
	}
	eval := yqlib.NewAllAtOnceEvaluator()
	inputs := doc.Inputs()
	if r.all && len(inputs) > 1 {
		docs := list.New()
		for i, input := range inputs {
			root := valueToCandidateNode(doc, nil, input)
			root.SetDocument(uint(i))
			root.SetFilename(label)
			root.EvaluateTogether = true
			docs.PushBack(root)
		}
		matches, err := eval.EvaluateCandidateNodes(expr, docs)
		if err != nil {
			return nil, err
		}
		var out []*yqlib.CandidateNode
		for el := matches.Front(); el != nil; el = el.Next() {
			if node, ok := el.Value.(*yqlib.CandidateNode); ok && node != nil {
				out = append(out, node)
			}
		}
		return out, nil
	}
	var out []*yqlib.CandidateNode
	for i, input := range inputs {
		root := valueToCandidateNode(doc, nil, input)
		root.SetDocument(uint(i))
		root.SetFilename(label)
		docs := list.New()
		docs.PushBack(root)
		matches, err := eval.EvaluateCandidateNodes(expr, docs)
		if err != nil {
			return nil, err
		}
		for el := matches.Front(); el != nil; el = el.Next() {
			if node, ok := el.Value.(*yqlib.CandidateNode); ok && node != nil {
				out = append(out, node)
			}
		}
	}
	return out, nil
}

func valueToCandidateNode(doc *nativejq.PreservingDocument, path []string, v any) *yqlib.CandidateNode {
	switch t := v.(type) {
	case nil:
		return &yqlib.CandidateNode{Kind: yqlib.ScalarNode, Tag: "!!null", Value: "null"}
	case bool:
		return &yqlib.CandidateNode{Kind: yqlib.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(t)}
	case string:
		return &yqlib.CandidateNode{Kind: yqlib.ScalarNode, Tag: "!!str", Value: t}
	case json.Number:
		tag := "!!int"
		if strings.ContainsAny(t.String(), ".eE") {
			tag = "!!float"
		}
		return &yqlib.CandidateNode{Kind: yqlib.ScalarNode, Tag: tag, Value: t.String()}
	case map[string]any:
		n := &yqlib.CandidateNode{Kind: yqlib.MappingNode, Tag: "!!map"}
		for _, k := range doc.OrderedKeys(path, t) {
			kNode := &yqlib.CandidateNode{Kind: yqlib.ScalarNode, Tag: "!!str", Value: k, IsMapKey: true}
			vNode := valueToCandidateNode(doc, append(path, k), t[k])
			n.AddKeyValueChild(kNode, vNode)
		}
		return n
	case []any:
		n := &yqlib.CandidateNode{Kind: yqlib.SequenceNode, Tag: "!!seq"}
		for i, elem := range t {
			n.AddChild(valueToCandidateNode(doc, append(path, "["+strconv.Itoa(i)+"]"), elem))
		}
		return n
	default:
		return &yqlib.CandidateNode{Kind: yqlib.ScalarNode, Tag: "!!str", Value: fmt.Sprint(t)}
	}
}

// candidateCollector implements yqlib.Printer to capture evaluated
// CandidateNodes directly without lossy float64 JSON re-serialization.
type candidateCollector struct {
	nodes []*yqlib.CandidateNode
}

func (c *candidateCollector) PrintResults(matchingNodes *list.List) error {
	if matchingNodes == nil {
		return nil
	}
	for el := matchingNodes.Front(); el != nil; el = el.Next() {
		if node, ok := el.Value.(*yqlib.CandidateNode); ok && node != nil {
			c.nodes = append(c.nodes, node)
		}
	}
	return nil
}

func (c *candidateCollector) PrintedAnything() bool { return len(c.nodes) > 0 }
func (c *candidateCollector) SetAppendix(io.Reader) {}
func (c *candidateCollector) SetNulSepOutput(bool)  {}

// candidateNodeToValue converts a yqlib CandidateNode directly into Go values
// while keeping exact decimal/exponent numeric literals as json.Number.
func candidateNodeToValue(n *yqlib.CandidateNode) (any, error) {
	if n == nil {
		return nil, nil
	}
	switch n.Kind {
	case yqlib.AliasNode:
		if n.Alias != nil {
			return candidateNodeToValue(n.Alias)
		}
		return nil, errors.New("unresolved alias node")
	case yqlib.MappingNode:
		obj := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind != yqlib.ScalarNode {
				return nil, errors.New("complex mapping key cannot be encoded")
			}
			v, err := candidateNodeToValue(n.Content[i+1])
			if err != nil {
				return nil, err
			}
			obj[k.Value] = v
		}
		return obj, nil
	case yqlib.SequenceNode:
		arr := make([]any, 0, len(n.Content))
		for _, child := range n.Content {
			v, err := candidateNodeToValue(child)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		return arr, nil
	case yqlib.ScalarNode:
		return candidateScalarToValue(n)
	default:
		return nil, fmt.Errorf("unsupported node kind %v", n.Kind)
	}
}

func candidateScalarToValue(n *yqlib.CandidateNode) (any, error) {
	switch n.Tag {
	case "!!null":
		return nil, nil
	case "!!bool":
		b, err := strconv.ParseBool(strings.ToLower(strings.TrimSpace(n.Value)))
		if err != nil {
			return nil, err
		}
		return b, nil
	case "!!int":
		cleaned := strings.ReplaceAll(strings.TrimSpace(n.Value), "_", "")
		if jsonDecimalLiteralPattern.MatchString(cleaned) {
			return json.Number(cleaned), nil
		}
		iv, err := strconv.ParseInt(cleaned, 0, 64)
		if err != nil {
			return nil, err
		}
		return json.Number(strconv.FormatInt(iv, 10)), nil
	case "!!float":
		cleaned := strings.ReplaceAll(strings.TrimSpace(n.Value), "_", "")
		switch strings.ToLower(cleaned) {
		case ".nan", "nan":
			return math.NaN(), nil
		case ".inf", "+.inf", "inf", "+inf":
			return math.Inf(1), nil
		case "-.inf", "-inf":
			return math.Inf(-1), nil
		}
		if jsonDecimalLiteralPattern.MatchString(cleaned) {
			return json.Number(cleaned), nil
		}
		f, err := strconv.ParseFloat(cleaned, 64)
		if err != nil {
			return nil, err
		}
		return f, nil
	default:
		return n.Value, nil
	}
}
