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

// EditResult is the edited document.
type EditResult struct {
	Format    string
	Text      string
	Documents int
}

// queryResult is one query result and the source document that produced it.
type queryResult struct {
	value any
	input int
}

// Edit runs query over the document and changes the text where the results
// differ from the input. It never writes; the caller lands the text.
func Edit(ctx context.Context, req EditRequest) (EditResult, error) {
	doc, err := OpenDocument(req.Path, req.Format, req.Text)
	if err != nil {
		return EditResult{}, err
	}
	program, err := CompileProgram(req.Query, ProgramOptions{Variables: req.Variables})
	if err != nil {
		return EditResult{}, safecmd.Reject(policycode.JqQueryInvalid, map[string]any{
			"query": req.Query, "detail": err.Error(),
		})
	}
	source := doc.Values()
	inputs := make([]any, len(source))
	for i, v := range source {
		if inputs[i], err = queryValue(v); err != nil {
			return EditResult{}, doc.Reject(err)
		}
	}
	found, err := runEditQuery(ctx, program, inputs, req)
	if err != nil {
		return EditResult{}, err
	}
	results := make([]docedit.Result, len(found))
	for i, r := range found {
		if results[i], err = traced(source[r.input], inputs[r.input], r); err != nil {
			return EditResult{}, doc.Reject(err)
		}
	}
	text, err := doc.Edit(req.Query, source, results, doc.plainValues)
	if err != nil {
		return EditResult{}, err
	}
	return EditResult{Format: doc.Format(), Text: text, Documents: len(results)}, nil
}

func traced(source *docedit.Value, input any, r queryResult) (docedit.Result, error) {
	given, err := resultValue(input)
	if err != nil {
		return docedit.Result{}, err
	}
	plain, err := resultValue(r.value)
	if err != nil {
		return docedit.Result{}, err
	}
	value, err := docedit.Trace(source, given, plain)
	return docedit.Result{Value: value, Input: r.input, Plain: plain}, err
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

// runEditQuery keeps every result; a stream past the scan cap is refused
// rather than written short.
func runEditQuery(ctx context.Context, program *Program, inputs []any, req EditRequest) ([]queryResult, error) {
	caps := safecmd.JQCaps()
	runCtx, cancel := caps.WithTimeout(ctx)
	defer cancel()
	var results []queryResult
	for i, input := range inputs {
		halt, err := program.Run(runCtx, input, func(v any) error {
			if len(results) >= safecmd.JQScanCap {
				return safecmd.Reject(policycode.JqEditStreamCap, map[string]any{"path": req.Path, "cap": safecmd.JQScanCap})
			}
			results = append(results, queryResult{value: v, input: i})
			return nil
		})
		if runCtx.Err() != nil && ctx.Err() == nil {
			return nil, safecmd.Reject(policycode.JqTimeout, map[string]any{"query": req.Query, "timeout_ms": caps.Timeout.Milliseconds()})
		}
		var queryErr *QueryError
		if errors.As(err, &queryErr) {
			return nil, safecmd.Reject(policycode.JqQueryError, map[string]any{"query": req.Query, "detail": queryErr.Error()})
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
