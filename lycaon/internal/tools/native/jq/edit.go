package jq

import (
	"github.com/itchyny/gojq"
	"github.com/lycaon/lycaon/internal/tools/native/docedit"
)

// Output is one result of a jq program and the document it came from, or a
// negative Input for a value of no document.
type Output struct {
	Value any
	Input int
}

// Inputs are the documents as a jq program is given them.
func (d *Document) Inputs() ([]any, error) {
	source := d.Values()
	inputs := make([]any, len(source))
	for i, v := range source {
		input, err := queryValue(v)
		if err != nil {
			return nil, d.Reject(err)
		}
		inputs[i] = input
	}
	return inputs, nil
}

// Apply changes the text where a program's outputs differ from its inputs.
func (d *Document) Apply(query string, inputs []any, outputs []Output) (string, error) {
	source := d.Values()
	results := make([]docedit.Result, len(outputs))
	for i, out := range outputs {
		var err error
		if out.Input < 0 || out.Input >= len(source) {
			var plain *docedit.Value
			plain, err = resultValue(out.Value)
			results[i] = docedit.Result{Value: plain, Input: -1, Plain: plain}
		} else {
			results[i], err = traced(source[out.Input], inputs[out.Input], out)
		}
		if err != nil {
			return "", d.Reject(err)
		}
	}
	return d.Edit(query, source, results, d.plainValues)
}

// Admit refuses outputs that Apply would refuse for their number, when the
// caller prints them as the whole document instead.
func (d *Document) Admit(query string, outputs []Output) error {
	inputs := make([]int, len(outputs))
	for i, out := range outputs {
		inputs[i] = out.Input
	}
	return d.admitResults(query, inputs)
}

func traced(source *docedit.Value, input any, r Output) (docedit.Result, error) {
	given, err := resultValue(input)
	if err != nil {
		return docedit.Result{}, err
	}
	plain, err := resultValue(r.Value)
	if err != nil {
		return docedit.Result{}, err
	}
	value, err := docedit.Trace(source, given, plain)
	return docedit.Result{Value: value, Input: r.Input, Plain: plain}, err
}

// plainValues reads text into the values a jq program sees.
func (d *Document) plainValues(text string) ([]*docedit.Value, error) {
	again, err := openAs(d.format, text)
	if err != nil {
		return nil, err
	}
	out := make([]*docedit.Value, len(again.Values()))
	for i, v := range again.Values() {
		if out[i], err = plainValue(v); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func plainValue(v *docedit.Value) (*docedit.Value, error) {
	input, err := queryValue(v)
	if err != nil {
		return nil, err
	}
	return resultValue(input)
}

// YAMLRoundtrip prints query outputs with the comments, styles and number
// spellings of the YAML documents they came from (-Y / --yaml-roundtrip).
type YAMLRoundtrip struct {
	docs []*docedit.Value
}

// Add parses text and appends its YAML documents to the roundtrip source set.
func (r *YAMLRoundtrip) Add(text string) {
	nodes, err := decodeYAML(text)
	if err != nil {
		return
	}
	for _, node := range nodes {
		v, err := CandidateValue(node)
		if err != nil {
			v = &docedit.Value{}
		}
		r.docs = append(r.docs, v)
	}
}

// EncodeDoc renders one query result v against the 0-based source document docIndex.
func (r *YAMLRoundtrip) EncodeDoc(docIndex int, v any) ([]byte, error) {
	if _, isObject := v.(*gojq.OrderedObject); !isObject || r == nil || docIndex < 0 || docIndex >= len(r.docs) {
		return EncodeYAML(v)
	}
	source := r.docs[docIndex]
	result, err := resultValue(v)
	if err != nil {
		return EncodeYAML(v)
	}
	value := docedit.Find(source, result, plainValue)
	if value == nil {
		if value = related(source, result); value == nil {
			return EncodeYAML(v)
		}
	}
	text, err := docedit.WriteYAML(value)
	if err != nil {
		return EncodeYAML(v)
	}
	return []byte(text), nil
}

// related traces a result to a source mapping it shares a key with.
func related(source, result *docedit.Value) *docedit.Value {
	given, err := plainValue(source)
	if err != nil {
		return nil
	}
	for _, m := range result.Members {
		if _, shared := given.Member(m.Key); shared {
			if value, err := docedit.Trace(source, given, result); err == nil {
				return value
			}
			return nil
		}
	}
	return nil
}
