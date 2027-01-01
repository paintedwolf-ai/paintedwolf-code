package jq

import (
	"context"
	"errors"

	"github.com/itchyny/gojq"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools/native/docedit"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
)

// EditRequest is one jq transformation of a structured document's text.
type EditRequest struct {
	// Path names the source in rejections.
	Path   string
	Format string
	Query  string
	Text   string
	// Variables are the program's named values.
	Variables []Variable
}

// Output is one result of a jq program and the document it came from, or a
// negative Input for a value of no document.
type Output struct {
	Value any
	Input int
}

// Edit runs query over the document and changes the text where the results
// differ from the input. It never writes; the caller lands the text. quote
// spells the texts that have to stay recognizable in the file, or is nil.
func Edit(ctx context.Context, req EditRequest, quote docedit.Quoter) (string, error) {
	doc, err := OpenDocument(req.Path, req.Format, req.Text)
	if err != nil {
		return "", err
	}
	doc.SpellWith(quote)
	program, err := CompileProgram(req.Query, ProgramOptions{Variables: req.Variables})
	if err != nil {
		return "", RejectQuery(req.Query, err)
	}
	inputs, err := doc.Inputs()
	if err != nil {
		return "", err
	}
	found, err := doc.Run(ctx, program, req.Query, inputs)
	if err != nil {
		return "", err
	}
	return doc.Apply(req.Query, inputs, found)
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

// RejectQuery is the refusal of a query that is no jq program.
func RejectQuery(query string, err error) error {
	return safecmd.Reject(policycode.JqQueryInvalid, map[string]any{"query": query, "detail": err.Error()})
}

// Run keeps every result of program over inputs; a stream past the scan cap is
// refused rather than written short. query names the program in refusals.
func (d *Document) Run(ctx context.Context, program *Program, query string, inputs []any) ([]Output, error) {
	caps := safecmd.JQCaps()
	runCtx, cancel := caps.WithTimeout(ctx)
	defer cancel()
	var results []Output
	for i, input := range inputs {
		halt, err := program.Run(runCtx, input, func(v any) error {
			if len(results) >= safecmd.JQScanCap {
				return safecmd.Reject(policycode.JqEditStreamCap, map[string]any{"path": d.path, "cap": safecmd.JQScanCap})
			}
			results = append(results, Output{Value: v, Input: i})
			return nil
		})
		if runCtx.Err() != nil && ctx.Err() == nil {
			return nil, safecmd.Reject(policycode.JqTimeout, map[string]any{"query": query, "timeout_ms": caps.Timeout.Milliseconds()})
		}
		var queryErr *QueryError
		if errors.As(err, &queryErr) {
			detail := queryErr.Error()
			if d.unquoted {
				detail = gojq.ErrorKinds(queryErr.Err)
			}
			return nil, safecmd.Reject(policycode.JqQueryError, map[string]any{"query": query, "detail": detail})
		}
		if err != nil {
			return nil, err
		}
		if halt != nil {
			break
		}
	}
	return results, nil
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
