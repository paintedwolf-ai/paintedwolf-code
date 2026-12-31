package jq

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"

	"github.com/itchyny/gojq"
	"github.com/lycaon/lycaon/internal/tools/native/docedit"
)

// queryValue is what a jq program is given for a document value. A number
// JSON can spell keeps its literal, aliases become the value they name, and
// merged keys become members.
func queryValue(v *docedit.Value) (any, error) {
	return (&expansion{anchors: map[string]any{}, budget: maxExpandedNodes}).value(v)
}

// maxExpandedNodes bounds what aliases may expand to.
const maxExpandedNodes = 1 << 20

type expansion struct {
	anchors map[string]any
	budget  int
}

func (x *expansion) value(v *docedit.Value) (any, error) {
	out, err := x.plain(v)
	if err == nil && v.Meta.Anchor != "" {
		x.anchors[v.Meta.Anchor] = out
	}
	return out, err
}

func (x *expansion) plain(v *docedit.Value) (any, error) {
	switch v.Kind {
	case docedit.Null:
		return nil, nil
	case docedit.Bool:
		b, err := strconv.ParseBool(v.Text)
		return b, err
	case docedit.Number:
		return queryNumber(v.Text)
	case docedit.Alias:
		out, ok := x.anchors[v.Text]
		if !ok {
			return nil, fmt.Errorf("unknown anchor %q", v.Text)
		}
		if x.budget -= valueNodes(out); x.budget < 0 {
			return nil, docedit.ErrDepth
		}
		return out, nil
	case docedit.Sequence:
		out := make([]any, 0, len(v.Items))
		for _, item := range v.Items {
			child, err := x.value(item)
			if err != nil {
				return nil, err
			}
			out = append(out, child)
		}
		return out, nil
	case docedit.Mapping:
		return x.object(v)
	default:
		return v.Text, nil
	}
}

func (x *expansion) object(v *docedit.Value) (any, error) {
	out := gojq.NewObject(len(v.Members))
	var merged []*gojq.OrderedObject
	for _, m := range v.Members {
		child, err := x.value(m.Value)
		if err != nil {
			return nil, err
		}
		if m.Key != "<<" || m.KeyKind == docedit.String {
			out.Set(m.Key, child)
			continue
		}
		list, ok := child.([]any)
		if !ok {
			list = []any{child}
		}
		for _, item := range list {
			if o, ok := item.(*gojq.OrderedObject); ok {
				merged = append(merged, o)
			}
		}
	}
	for _, o := range merged {
		o.Range(func(k string, inherited any) bool {
			if _, own := out.Get(k); !own {
				out.Set(k, inherited)
			}
			return true
		})
	}
	return out, nil
}

func valueNodes(v any) int {
	count := 1
	switch t := v.(type) {
	case []any:
		for _, item := range t {
			count += valueNodes(item)
		}
	case *gojq.OrderedObject:
		t.Range(func(_ string, item any) bool {
			count += valueNodes(item)
			return true
		})
	}
	return count
}

func queryNumber(text string) (any, error) {
	if json.Valid([]byte(text)) {
		return gojq.CanonicalNumber(json.Number(text))
	}
	if plain, ok := docedit.DecimalText(text); ok && json.Valid([]byte(plain)) {
		return gojq.CanonicalNumber(json.Number(plain))
	}
	switch docedit.CanonicalNumber(text) {
	case "nan":
		return math.NaN(), nil
	case "inf":
		return math.Inf(1), nil
	case "-inf":
		return math.Inf(-1), nil
	}
	return nil, fmt.Errorf("invalid number %q", text)
}

// resultValue turns a jq value into the value the editor compares.
func resultValue(v any) (*docedit.Value, error) {
	switch t := v.(type) {
	case nil:
		return &docedit.Value{Kind: docedit.Null, Text: "null"}, nil
	case bool:
		return &docedit.Value{Kind: docedit.Bool, Text: strconv.FormatBool(t)}, nil
	case string:
		return &docedit.Value{Kind: docedit.String, Text: t}, nil
	case int:
		return &docedit.Value{Kind: docedit.Number, Text: strconv.Itoa(t)}, nil
	case *big.Int:
		return &docedit.Value{Kind: docedit.Number, Text: t.String()}, nil
	case json.Number:
		return &docedit.Value{Kind: docedit.Number, Text: t.String()}, nil
	case float64:
		return floatValue(t)
	case []any:
		out := &docedit.Value{Kind: docedit.Sequence}
		for _, item := range t {
			child, err := resultValue(item)
			if err != nil {
				return nil, err
			}
			out.Items = append(out.Items, child)
		}
		return out, nil
	case *gojq.OrderedObject:
		out := &docedit.Value{Kind: docedit.Mapping}
		for _, k := range t.Keys() {
			item, _ := t.Get(k)
			child, err := resultValue(item)
			if err != nil {
				return nil, err
			}
			out.Members = append(out.Members, docedit.Member{Key: k, KeyKind: docedit.String, Value: child})
		}
		return out, nil
	}
	return nil, &docedit.Unrepresentable{Detail: fmt.Sprintf("unsupported value %T", v)}
}

func floatValue(f float64) (*docedit.Value, error) {
	text := ".nan"
	switch {
	case math.IsInf(f, 1):
		text = ".inf"
	case math.IsInf(f, -1):
		text = "-.inf"
	case !math.IsNaN(f):
		raw, err := gojq.Marshal(f)
		if err != nil {
			return nil, err
		}
		text = string(raw)
	}
	return &docedit.Value{Kind: docedit.Number, Text: text}, nil
}
