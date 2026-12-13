package query

import (
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
	"github.com/mikefarah/yq/v4/pkg/yqlib"
)

// isSameFormatPreservingEdit reports whether an ordinary nonsecret yq -i
// invocation targets a single JSON, YAML, or TOML document without explicit
// format conversion or reformatting flags.
func (r *yqRun) isSameFormatPreservingEdit() (explicitInput string, ok bool) {
	if r.all || len(r.files) != 1 {
		return "", false
	}
	if r.inv.flag("-P") || r.inv.flag("-I") || r.inv.flag("-N") || r.inv.flag("-0") {
		return "", false
	}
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

// inPlacePreserving runs jq-edit's loss checks and target-format encoders on
// same-format JSON, YAML, and TOML in-place yq edits before replacing the file.
func (r *yqRun) inPlacePreserving(displayPath string, src *source, destination toolcontract.ExecutionRevision, explicitInput string) error {
	doc, err := nativejq.OpenPreservingDocument(displayPath, explicitInput, src.text)
	if err != nil {
		return err
	}
	collector := &candidateCollector{}
	if err := r.evaluate(collector); err != nil {
		return r.fail(err)
	}
	values := make([]any, 0, len(collector.nodes))
	for _, node := range collector.nodes {
		v, err := candidateNodeToValue(node)
		if err != nil {
			return r.fail(err)
		}
		values = append(values, v)
	}
	encoded, err := doc.Encode(r.expression, values)
	if err != nil {
		return err
	}
	if encoded == src.text {
		return nil
	}
	work := &queryWorking{inv: r.inv}
	defer work.Close()
	if err := work.resize(int64(len(encoded))); err != nil {
		return err
	}
	return r.inv.publishText(src, destination, encoded, work)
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

// candidateNodeToValue converts a yqlib CandidateNode directly into Go values
// while keeping exact decimal/exponent numeric literals as json.Number.
func candidateNodeToValue(n *yqlib.CandidateNode) (any, error) {
	if n == nil {
		return nil, nil
	}
	switch n.Kind {
	case yqlib.DocumentNode:
		if len(n.Content) == 0 {
			return nil, nil
		}
		return candidateNodeToValue(n.Content[0])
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
		if isJSONDecimalLiteral(cleaned) {
			return json.Number(cleaned), nil
		}
		// Non-decimal integer literal (e.g. YAML 0x10 or 0o10).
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
		if isJSONDecimalLiteral(cleaned) {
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

func isJSONDecimalLiteral(s string) bool {
	if s == "" {
		return false
	}
	var num json.Number
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&num); err != nil {
		return false
	}
	return dec.More() == false && num.String() == s
}
