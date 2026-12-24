package jq

import (
	"context"
	"errors"

	"github.com/itchyny/gojq"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
)

// EditRequest is one jq transformation of a structured document's text.
type EditRequest struct {
	// Path names the source in rejections.
	Path   string
	Format string
	Query  string
	Text   string
	Vars   map[string]any
	// Memory resizes the account of what the edit holds beyond the parsed
	// document; nil leaves it uncounted.
	Memory func(bytes int64) error
}

// EditResult is the re-encoded document.
type EditResult struct {
	Format    string
	Text      string
	Documents int
}

// editDocument is a parsed source that re-encodes query results in its own
// format, preserving what the source states beyond the decoded values.
type editDocument interface {
	inputs() []any
	encode(results []editValue) (string, error)
}

// editValue is one query result and the source document that produced it.
type editValue struct {
	value any
	input int
}

// errLossy reports a source construct the re-encoded document cannot carry.
type errLossy struct {
	kind string
	line int
}

func (e *errLossy) Error() string {
	return "document holds a " + e.kind + " that the rewrite cannot preserve"
}

// errEncode reports a result the source format cannot represent.
type errEncode struct{ detail string }

func (e *errEncode) Error() string { return e.detail }

// Edit runs query over the document and re-encodes the results in the
// source's format. It never writes; the caller lands the text.
func Edit(ctx context.Context, req EditRequest) (EditResult, error) {
	format, err := DetectFormat(req.Path, req.Format)
	if err != nil {
		return EditResult{}, err
	}
	doc, parsedAs, err := parseEditDocument(req.Text, format)
	if err != nil {
		return EditResult{}, editParseReject(req.Path, format, parsedAs, err)
	}
	memory := &editMemory{resize: req.Memory}
	program, err := CompileProgram(req.Query, ProgramOptions{Variables: sortedVariables(req.Vars), Memory: memory.evaluate})
	if err != nil {
		return EditResult{}, safecmd.Reject(policycode.JqQueryInvalid, map[string]any{
			"query": req.Query, "detail": err.Error(),
		})
	}
	results, err := runEditQuery(ctx, program, memory, doc.inputs(), req)
	if err != nil {
		return EditResult{}, err
	}
	if len(results) == 0 {
		return EditResult{}, safecmd.Reject(policycode.JqEditEmpty, map[string]any{"path": req.Path, "query": req.Query})
	}
	if len(doc.inputs()) == 1 && len(results) > 1 {
		return EditResult{}, safecmd.Reject(policycode.JqEditResultCount, map[string]any{
			"path": req.Path, "count": len(results),
		})
	}
	text, err := doc.encode(results)
	if err != nil {
		return EditResult{}, editEncodeReject(req.Path, parsedAs, err)
	}
	return EditResult{Format: parsedAs, Text: text, Documents: len(results)}, nil
}

func parseEditDocument(text, format string) (editDocument, string, error) {
	if format != "auto" {
		doc, err := documentFormats[format].parse(text)
		return doc, format, err
	}
	for _, name := range formatsByPriority() {
		if name == "auto" {
			continue
		}
		doc, err := documentFormats[name].parse(text)
		if err == nil || lossyOrDepth(err) {
			return doc, name, err
		}
	}
	return nil, "", errors.New("could not parse document in any supported format")
}

func lossyOrDepth(err error) bool {
	var lossy *errLossy
	return errors.As(err, &lossy) || errors.Is(err, errDocumentDepthExceeded)
}

func editParseReject(path, format, parsedAs string, err error) error {
	if errors.Is(err, errDocumentDepthExceeded) {
		return safecmd.Reject(policycode.JqDocumentDepth, map[string]any{"path": path, "max_depth": maxDocumentDepth})
	}
	var lossy *errLossy
	if errors.As(err, &lossy) {
		return lossyReject(path, parsedAs, lossy)
	}
	if parsedAs != "" {
		format = parsedAs
	}
	return safecmd.Reject(policycode.JqParse, map[string]any{"path": path, "format": format, "detail": err.Error()})
}

func editEncodeReject(path, format string, err error) error {
	var lossy *errLossy
	if errors.As(err, &lossy) {
		return lossyReject(path, format, lossy)
	}
	return safecmd.Reject(policycode.JqEditEncode, map[string]any{"path": path, "format": format, "detail": err.Error()})
}

func lossyReject(path, format string, lossy *errLossy) error {
	data := map[string]any{"path": path, "format": format, "kind": lossy.kind}
	if lossy.line > 0 {
		data["line"] = lossy.line
	}
	return safecmd.Reject(policycode.JqEditLossy, data)
}

// editMemory accounts for an edit: what its query holds and the results kept
// for the rewritten document.
type editMemory struct {
	resize          func(bytes int64) error
	evaluated, kept int64
}

func (m *editMemory) evaluate(bytes int64) error {
	if m.resize == nil {
		return nil
	}
	if err := m.resize(bytes + m.kept); err != nil {
		return err
	}
	m.evaluated = bytes
	return nil
}

// keep admits a result by its printed length, since values that share parts
// lose that sharing in the document. resultCopies covers the decoded value and
// the text.
func (m *editMemory) keep(v any) error {
	if m.resize == nil {
		return nil
	}
	const resultCopies, longest = 4, 1 << 30
	size := resultCopies * gojq.EncodedSize(v, gojq.MarshalOptions{}, longest/resultCopies)
	if err := m.resize(m.evaluated + m.kept + size); err != nil {
		return err
	}
	m.kept += size
	return nil
}

// runEditQuery keeps every result; a stream past the scan cap is refused
// rather than written short.
func runEditQuery(ctx context.Context, program *Program, memory *editMemory, inputs []any, req EditRequest) ([]editValue, error) {
	caps := safecmd.JQCaps()
	runCtx, cancel := caps.WithTimeout(ctx)
	defer cancel()
	var results []editValue
	for i, input := range inputs {
		halt, err := program.Run(runCtx, gojq.FromGo(input), func(v any) error {
			if len(results) >= safecmd.JQScanCap {
				return safecmd.Reject(policycode.JqEditStreamCap, map[string]any{"path": req.Path, "cap": safecmd.JQScanCap})
			}
			if err := memory.keep(v); err != nil {
				return err
			}
			results = append(results, editValue{value: gojq.ToGo(v), input: i})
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
