package jq

import (
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
)

// ScalarPathStep identifies one literal key or index step in a structured document.
type ScalarPathStep struct {
	Key     string
	Index   int
	IsIndex bool
}

// PreservingDocument is a parsed JSON, YAML, or TOML document that checks for
// lossy source constructs before mutation and re-encodes in the source format.
type PreservingDocument struct {
	path   string
	format string
	doc    editDocument
}

// OpenPreservingDocument resolves the target format, parses text, and rejects
// lossy source constructs (such as commented TOML, YAML anchors/merge keys, or
// unsupported depth) before any mutation occurs.
func OpenPreservingDocument(path, explicitFormat, text string) (*PreservingDocument, error) {
	normalized := strings.ToLower(strings.TrimSpace(explicitFormat))
	if normalized == "yml" {
		normalized = "yaml"
	}
	format, err := DetectFormat(path, normalized)
	if err != nil {
		return nil, err
	}
	doc, parsedAs, err := parseEditDocument(text, format)
	if err != nil {
		return nil, editParseReject(path, format, parsedAs, err)
	}
	return &PreservingDocument{path: path, format: parsedAs, doc: doc}, nil
}

// Format returns the resolved source format ("json", "yaml", or "toml").
func (d *PreservingDocument) Format() string { return d.format }

// DocumentCount returns the number of documents parsed from the source.
func (d *PreservingDocument) DocumentCount() int { return len(d.doc.inputs()) }

// Inputs returns the decoded document values in source order.
func (d *PreservingDocument) Inputs() []any { return d.doc.inputs() }

// OrderedKeys returns the keys of m at path in exact source order (with any
// newly introduced keys sorted after them), so order-sensitive expressions
// observe the same key order as the source document.
func (d *PreservingDocument) OrderedKeys(path []string, m map[string]any) []string {
	var order *keyOrder
	switch typed := d.doc.(type) {
	case *jsonEdit:
		order = typed.order
	case *yamlEdit:
		order = typed.order
	case *tomlEdit:
		order = typed.order
	}
	if order == nil {
		order = newKeyOrder()
	}
	pos := rootPos
	for _, seg := range path {
		if seg == "[]" {
			pos = elemPos(pos)
		} else if len(seg) >= 3 && seg[0] == '[' && seg[len(seg)-1] == ']' {
			pos = pos + "\x1f" + seg
		} else {
			pos = childPos(pos, seg)
		}
	}
	return order.ordered(pos, m)
}

// EncodeWithIndentLimit re-encodes transformed JSON values with an explicit
// indentation unit while enforcing maxBytes before allocation when maxBytes > 0.
func (d *PreservingDocument) EncodeWithIndentLimit(query string, values []any, indent string, maxBytes int64) (string, error) {
	je, ok := d.doc.(*jsonEdit)
	if !ok {
		return d.EncodeWithLimit(query, values, maxBytes)
	}
	if len(values) == 0 {
		return "", safecmd.Reject(policycode.JqEditEmpty, map[string]any{"path": d.path, "query": query})
	}
	inputs := d.doc.inputs()
	if len(inputs) == 1 && len(values) > 1 {
		return "", safecmd.Reject(policycode.JqEditResultCount, map[string]any{"path": d.path, "count": len(values)})
	}
	results := make([]editValue, len(values))
	for i, v := range values {
		inputIdx := i
		if inputIdx >= len(inputs) {
			inputIdx = len(inputs) - 1
		}
		results[i] = editValue{value: v, input: inputIdx}
	}
	out, err := je.encodeWithIndentLimit(results, indent, maxBytes)
	if err != nil {
		var budgetErr *BudgetExceededError
		if errors.As(err, &budgetErr) {
			return "", budgetErr
		}
		return "", editEncodeReject(d.path, d.format, err)
	}
	return out, nil
}

// DocumentValue pairs an evaluated document value with its source document
// index (or -1 when synthetic/unknown) so filtered or reordered multi-document
// edits preserve each surviving document's true source identity.
type DocumentValue struct {
	Value      any
	InputIndex int
}

// EncodeWithLimit re-encodes transformed document values while enforcing
// maxBytes before allocation on bounded encoders when maxBytes > 0.
func (d *PreservingDocument) EncodeWithLimit(query string, values []any, maxBytes int64) (string, error) {
	inputs := d.doc.inputs()
	docs := make([]DocumentValue, len(values))
	for i, v := range values {
		inputIdx := i
		if inputIdx >= len(inputs) {
			inputIdx = len(inputs) - 1
		}
		docs[i] = DocumentValue{Value: v, InputIndex: inputIdx}
	}
	return d.EncodeDocumentsWithLimit(query, docs, maxBytes)
}

// EncodeDocumentsWithLimit re-encodes transformed document values using each
// value's explicit source document index (or -1 for synthetic documents).
func (d *PreservingDocument) EncodeDocumentsWithLimit(query string, docs []DocumentValue, maxBytes int64) (string, error) {
	if len(docs) == 0 {
		return "", safecmd.Reject(policycode.JqEditEmpty, map[string]any{"path": d.path, "query": query})
	}
	inputs := d.doc.inputs()
	if len(inputs) == 1 && len(docs) > 1 {
		return "", safecmd.Reject(policycode.JqEditResultCount, map[string]any{"path": d.path, "count": len(docs)})
	}
	results := make([]editValue, len(docs))
	for i, dv := range docs {
		inputIdx := dv.InputIndex
		if inputIdx < -1 || inputIdx >= len(inputs) {
			inputIdx = -1
		}
		results[i] = editValue{value: dv.Value, input: inputIdx}
	}
	var (
		out string
		err error
	)
	if je, ok := d.doc.(*jsonEdit); ok {
		out, err = je.encodeWithLimit(results, maxBytes)
	} else {
		out, err = d.doc.encode(results)
	}
	if err != nil {
		var budgetErr *BudgetExceededError
		if errors.As(err, &budgetErr) {
			return "", budgetErr
		}
		return "", editEncodeReject(d.path, d.format, err)
	}
	return out, nil
}

// ValidateScalarTarget performs all value-independent path traversal, parent
// type, array bounds, and scalar-leaf checks on a single-document file before
// any secret resolution occurs. When hasOldGuard is true, an absent path,
// incompatible parent, out-of-range index, or non-string leaf reports
// matched=false with err=nil so the caller emits JQ_EDIT_EMPTY with zero
// secret lookups. When hasOldGuard is false, new leaf key creation inside an
// existing mapping is permitted.
func (d *PreservingDocument) ValidateScalarTarget(steps []ScalarPathStep, hasOldGuard bool) (matched bool, err error) {
	if len(steps) == 0 {
		return false, safecmd.Reject(policycode.JqQueryInvalid, map[string]any{"detail": "scalar assignment requires a non-empty field or index path"})
	}
	inputs := d.doc.inputs()
	if len(inputs) != 1 {
		return false, safecmd.Reject(policycode.JqEditResultCount, map[string]any{"path": d.path, "count": len(inputs)})
	}
	ok, verr := validateScalarAt(inputs[0], steps, hasOldGuard)
	if verr != nil {
		return false, safecmd.Reject(policycode.JqEditEncode, map[string]any{"path": d.path, "format": d.format, "detail": verr.Error()})
	}
	return ok, nil
}

func validateScalarAt(node any, steps []ScalarPathStep, hasOldGuard bool) (bool, error) {
	step := steps[0]
	last := len(steps) == 1
	if step.IsIndex {
		arr, ok := node.([]any)
		if !ok {
			if hasOldGuard {
				return false, nil
			}
			return false, fmt.Errorf("index [%d] requires an array", step.Index)
		}
		if step.Index < 0 || step.Index >= len(arr) {
			if hasOldGuard {
				return false, nil
			}
			return false, fmt.Errorf("index [%d] is out of range", step.Index)
		}
		if last {
			if !checkScalarTargetShape(arr[step.Index], true, hasOldGuard) {
				if hasOldGuard {
					return false, nil
				}
				return false, fmt.Errorf("target at index [%d] is not a scalar", step.Index)
			}
			return true, nil
		}
		return validateScalarAt(arr[step.Index], steps[1:], hasOldGuard)
	}
	obj, ok := node.(map[string]any)
	if !ok {
		if hasOldGuard {
			return false, nil
		}
		return false, fmt.Errorf("field %q requires an object", step.Key)
	}
	existing, exists := obj[step.Key]
	if last {
		if !checkScalarTargetShape(existing, exists, hasOldGuard) {
			if hasOldGuard {
				return false, nil
			}
			return false, fmt.Errorf("target field %q is not a scalar", step.Key)
		}
		return true, nil
	}
	if !exists {
		if hasOldGuard {
			return false, nil
		}
		return false, fmt.Errorf("parent field %q does not exist", step.Key)
	}
	return validateScalarAt(existing, steps[1:], hasOldGuard)
}

func checkScalarTargetShape(existing any, exists bool, hasOldGuard bool) bool {
	if hasOldGuard {
		if !exists {
			return false
		}
		_, ok := existing.(string)
		return ok
	}
	if !exists {
		return true
	}
	switch existing.(type) {
	case map[string]any, []any:
		return false
	default:
		return true
	}
}

// AssignScalar updates a single scalar string at steps in a single-document
// file and re-encodes it in the source format. When oldValue is non-nil, the
// existing scalar at steps must be a string equal to *oldValue; otherwise
// matched is false and no error is returned so the caller can emit a value-free
// no-match diagnostic.
func (d *PreservingDocument) AssignScalar(steps []ScalarPathStep, newValue string, oldValue *string) (text string, matched bool, err error) {
	if len(steps) == 0 {
		return "", false, safecmd.Reject(policycode.JqQueryInvalid, map[string]any{"detail": "scalar assignment requires a non-empty field or index path"})
	}
	inputs := d.doc.inputs()
	if len(inputs) != 1 {
		return "", false, safecmd.Reject(policycode.JqEditResultCount, map[string]any{"path": d.path, "count": len(inputs)})
	}
	cloned := cloneValue(inputs[0])
	updated, ok, err := assignScalarAt(cloned, steps, newValue, oldValue)
	if err != nil {
		return "", false, safecmd.Reject(policycode.JqEditEncode, map[string]any{"path": d.path, "format": d.format, "detail": err.Error()})
	}
	if !ok {
		return "", false, nil
	}
	encoded, err := d.doc.encode([]editValue{{value: updated, input: 0}})
	if err != nil {
		return "", false, editEncodeReject(d.path, d.format, err)
	}
	return encoded, true, nil
}

func cloneValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = cloneValue(e)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = cloneValue(e)
		}
		return out
	default:
		return v
	}
}

func assignScalarAt(node any, steps []ScalarPathStep, newValue string, oldValue *string) (any, bool, error) {
	step := steps[0]
	last := len(steps) == 1
	if step.IsIndex {
		arr, ok := node.([]any)
		if !ok {
			if oldValue != nil {
				return node, false, nil
			}
			return nil, false, fmt.Errorf("index [%d] requires an array", step.Index)
		}
		if step.Index < 0 || step.Index >= len(arr) {
			if oldValue != nil {
				return node, false, nil
			}
			return nil, false, fmt.Errorf("index [%d] is out of range", step.Index)
		}
		if last {
			if !checkScalarTarget(arr[step.Index], true, oldValue) {
				if oldValue != nil {
					return node, false, nil
				}
				return nil, false, fmt.Errorf("target at index [%d] is not a scalar", step.Index)
			}
			arr[step.Index] = newValue
			return arr, true, nil
		}
		child, matched, err := assignScalarAt(arr[step.Index], steps[1:], newValue, oldValue)
		if err != nil || !matched {
			return node, matched, err
		}
		arr[step.Index] = child
		return arr, true, nil
	}
	obj, ok := node.(map[string]any)
	if !ok {
		if oldValue != nil {
			return node, false, nil
		}
		return nil, false, fmt.Errorf("field %q requires an object", step.Key)
	}
	existing, exists := obj[step.Key]
	if last {
		if !checkScalarTarget(existing, exists, oldValue) {
			if oldValue != nil {
				return node, false, nil
			}
			return nil, false, fmt.Errorf("target field %q is not a scalar", step.Key)
		}
		obj[step.Key] = newValue
		return obj, true, nil
	}
	if !exists {
		if oldValue != nil {
			return node, false, nil
		}
		return nil, false, fmt.Errorf("parent field %q does not exist", step.Key)
	}
	child, matched, err := assignScalarAt(existing, steps[1:], newValue, oldValue)
	if err != nil || !matched {
		return node, matched, err
	}
	obj[step.Key] = child
	return obj, true, nil
}

func checkScalarTarget(existing any, exists bool, oldValue *string) bool {
	if oldValue != nil {
		if !exists {
			return false
		}
		s, ok := existing.(string)
		return ok && s == *oldValue
	}
	if !exists {
		return true
	}
	switch existing.(type) {
	case map[string]any, []any:
		return false
	default:
		return true
	}
}
