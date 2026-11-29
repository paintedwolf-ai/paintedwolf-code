package sweeps

import (
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
)

// conformanceOp is one OpenAPI operation as the conformance sweep drives it.
type conformanceOp struct {
	ID     string
	Method string
	Path   string
	// PathParams are in template order.
	PathParams []*openapi3.Parameter
	Query      []*openapi3.Parameter
	// BodyMedia lists the declared request media types; empty means no body.
	BodyMedia    []string
	BodyRequired bool
	// BodyMaxBytes is the largest body a binary media schema admits
	// (its maxLength); zero when undeclared.
	BodyMaxBytes uint64
	// JSONBody is the application/json request schema, when declared.
	JSONBody *openapi3.Schema
	// Declared holds every explicitly declared status; `default` declares none.
	Declared   map[int]bool
	HasDefault bool
	// Streams marks a text/event-stream success response.
	Streams bool
	// JSONSuccess marks a 2xx application/json response.
	JSONSuccess bool
	// Authenticated marks an operation whose effective security requires a
	// credential.
	Authenticated bool
	// IdempotentRelease marks a release whose unknown handle is already
	// released (x-idempotent-release).
	IdempotentRelease bool
	// UpsertTarget names an address an operation can create before it exists.
	UpsertTarget string
	// MultiStream is the page stream a list answering several arrays declares
	// (x-multi-stream-list); nil for a list of one array.
	MultiStream *pageStream
	// ReadEffect names the work a read declares it may start
	// (x-read-starts-work).
	ReadEffect string
}

var templateParamRE = regexp.MustCompile(`\{([^}]+)\}`)

// conformanceOperations lists every operation in doc, sorted by operationId.
func conformanceOperations(doc *openapi3.T) []*conformanceOp {
	var ops []*conformanceOp
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			out := newConformanceOp(path, strings.ToUpper(method), item.Parameters, op)
			security := doc.Security
			if op.Security != nil {
				security = *op.Security
			}
			out.Authenticated = len(security) > 0
			out.IdempotentRelease = op.Extensions["x-idempotent-release"] == true
			out.UpsertTarget, _ = op.Extensions["x-upsert-target"].(string)
			out.MultiStream = declaredPageStream(op.Extensions["x-multi-stream-list"])
			out.ReadEffect, _ = op.Extensions["x-read-starts-work"].(string)
			ops = append(ops, out)
		}
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].ID < ops[j].ID })
	return ops
}

func newConformanceOp(path, method string, shared openapi3.Parameters, op *openapi3.Operation) *conformanceOp {
	out := &conformanceOp{ID: op.OperationID, Method: method, Path: path, Declared: map[int]bool{}}
	if out.ID == "" {
		out.ID = method + " " + path
	}
	byName := map[string]*openapi3.Parameter{}
	for _, ref := range append(append(openapi3.Parameters{}, shared...), op.Parameters...) {
		if ref == nil || ref.Value == nil {
			continue
		}
		switch ref.Value.In {
		case openapi3.ParameterInPath:
			byName[ref.Value.Name] = ref.Value
		case openapi3.ParameterInQuery:
			out.Query = append(out.Query, ref.Value)
		}
	}
	for _, match := range templateParamRE.FindAllStringSubmatch(path, -1) {
		param := byName[match[1]]
		if param == nil {
			param = &openapi3.Parameter{Name: match[1], In: openapi3.ParameterInPath, Required: true}
		}
		out.PathParams = append(out.PathParams, param)
	}
	if body := op.RequestBody; body != nil && body.Value != nil {
		out.BodyRequired = body.Value.Required
		for media, content := range body.Value.Content {
			out.BodyMedia = append(out.BodyMedia, media)
			if media == "application/json" && content.Schema != nil {
				out.JSONBody = content.Schema.Value
			}
			if content.Schema != nil && content.Schema.Value != nil && content.Schema.Value.MaxLength != nil {
				out.BodyMaxBytes = max(out.BodyMaxBytes, *content.Schema.Value.MaxLength)
			}
		}
		sort.Strings(out.BodyMedia)
	}
	for key, ref := range op.Responses.Map() {
		if key == "default" {
			out.HasDefault = true
			continue
		}
		status, err := strconv.Atoi(key)
		if err != nil {
			continue
		}
		out.Declared[status] = true
		if status >= 200 && status < 300 && ref.Value != nil {
			if _, ok := ref.Value.Content["text/event-stream"]; ok {
				out.Streams = true
			}
			if _, ok := ref.Value.Content["application/json"]; ok {
				out.JSONSuccess = true
			}
		}
	}
	return out
}

// declares reports whether status is declared. `default` stands only for the
// unexpected failure, 500: every other status must be declared by number.
func (op *conformanceOp) declares(status int) bool {
	return op.Declared[status] || (status == http.StatusInternalServerError && op.HasDefault)
}

// query returns the named query parameter.
func (op *conformanceOp) query(name string) *openapi3.Parameter {
	for _, p := range op.Query {
		if p.Name == name {
			return p
		}
	}
	return nil
}

// pageParams returns JSON list continuation inputs, excluding stream cursors.
func (op *conformanceOp) pageParams() []string {
	if op.Method != http.MethodGet || !op.JSONSuccess {
		return nil
	}
	var names []string
	for _, name := range []string{"cursor", "before", "after"} {
		if op.query(name) != nil {
			names = append(names, name)
		}
	}
	return names
}

// prefix is the path template up to and including path parameter i: the
// address of the resource that parameter names.
func (op *conformanceOp) prefix(i int) string {
	marker := "{" + op.PathParams[i].Name + "}"
	return op.Path[:strings.Index(op.Path, marker)+len(marker)]
}

// namesResource reports whether path parameter i can name an unknown resource.
// A closed enum has no well-formed unknown member.
func (op *conformanceOp) namesResource(i int) bool {
	schema := paramSchema(op.PathParams[i])
	return schema == nil || len(schema.Enum) == 0
}

// upsertTarget reports whether the operation can create the addressed resource.
func (op *conformanceOp) upsertTarget(i int) bool {
	name := op.PathParams[i].Name
	return name == op.UpsertTarget || (op.Method == http.MethodPut && i == len(op.PathParams)-1 &&
		strings.HasSuffix(op.Path, "{"+name+"}"))
}

func paramSchema(p *openapi3.Parameter) *openapi3.Schema {
	if p == nil || p.Schema == nil {
		return nil
	}
	return p.Schema.Value
}

// pageStream is how a list pages: the query parameter that takes a cursor, the
// answer field that continues it, and the arrays limit bounds.
type pageStream struct {
	cursor, next string
	// arrays is empty for a list of one array, found by listMembers.
	arrays []string
}

// declaredPageStream reads an x-multi-stream-list declaration.
func declaredPageStream(raw any) *pageStream {
	decl, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	stream := &pageStream{}
	stream.cursor, _ = decl["cursor"].(string)
	stream.next, _ = decl["next"].(string)
	bounded, _ := decl["bounded"].([]any)
	for _, name := range bounded {
		if text, ok := name.(string); ok {
			stream.arrays = append(stream.arrays, text)
		}
	}
	return stream
}

// pageStream is the stream op pages by, if it pages.
func (op *conformanceOp) pageStream() (pageStream, bool) {
	if op.MultiStream != nil {
		return *op.MultiStream, true
	}
	pages := op.pageParams()
	if len(pages) == 0 {
		return pageStream{}, false
	}
	return pageStream{cursor: pages[0], next: continuationField(pages[0])}, true
}
