// Command codegen-operations derives wire DTOs and operation bindings from OpenAPI.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

type operationSpec struct {
	OperationID   string      `yaml:"operationId"`
	PersonAction  string      `yaml:"x-person-action"`
	RateLimit     string      `yaml:"x-rate-limit"`
	ControlRead   string      `yaml:"x-control-read"`
	ImageResponse bool        `yaml:"x-image-response"`
	Parameters    []yaml.Node `yaml:"parameters"`
	Responses     map[string]struct {
		Content map[string]yaml.Node `yaml:"content"`
	} `yaml:"responses"`
}

// streams reports an operation whose success response is an event stream; it
// stays open until the client leaves.
func (o operationSpec) streams() bool {
	for code, response := range o.Responses {
		if strings.HasPrefix(code, "2") {
			if _, ok := response.Content["text/event-stream"]; ok {
				return true
			}
		}
	}
	return false
}

type document struct {
	Info struct {
		Version string `yaml:"version"`
	} `yaml:"info"`
	Paths      map[string]map[string]yaml.Node `yaml:"paths"`
	Components componentDefinitions            `yaml:"components"`
}

type operation struct {
	ID     string
	Method string
	Path   string
	Params []string
	Query  []queryParameter
	// RecordsPersonAction is the operation's x-person-action declaration.
	RecordsPersonAction bool
	// RateLimit is the operation's x-rate-limit class; empty takes the method default.
	RateLimit string
	// BoundedControlRead is the operation's x-control-read: bounded declaration.
	BoundedControlRead bool
	// Streams marks an event-stream response.
	Streams bool
	// ImageMediaTypes names the explicitly declared image response formats.
	ImageMediaTypes []string
}

// rateLimitClasses are the x-rate-limit values. Each names a host admission
// limiter; exempt bypasses admission so releasing resources stays possible.
var rateLimitClasses = []string{"sessions", "prompts", "source", "editor", "presence", "exempt"}

var operationIDPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
var contractVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
var pathParamPattern = regexp.MustCompile(`\{([^{}]+)\}`)

func main() {
	repoRoot := flag.String("repo-root", ".", "repository root")
	outputRoot := flag.String("output-root", "", "staging output root")
	flag.Parse()

	root, err := filepath.Abs(*repoRoot)
	if err != nil {
		fatal(err)
	}
	input := filepath.Join(root, "docs", "openapi.yaml")
	if strings.TrimSpace(*outputRoot) == "" {
		fatal(fmt.Errorf("generation requires --output-root"))
	}
	outRoot, err := filepath.Abs(*outputRoot)
	if err != nil {
		fatal(err)
	}
	raw, err := os.ReadFile(input) // #nosec G304 -- repository path
	if err != nil {
		fatal(err)
	}
	var spec document
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		fatal(err)
	}
	operations, err := loadOperations(spec)
	if err != nil {
		fatal(err)
	}
	contractVersion := strings.TrimSpace(spec.Info.Version)
	if !contractVersionPattern.MatchString(contractVersion) {
		fatal(fmt.Errorf("info.version %q must be MAJOR.MINOR.PATCH", contractVersion))
	}
	goBody, err := renderGo(operations, contractVersion)
	if err != nil {
		fatal(err)
	}
	dtoBody, err := renderGoDTOs(raw, operations)
	if err != nil {
		fatal(err)
	}
	dtoIndex, err := renderGoDTOIndex(raw)
	if err != nil {
		fatal(err)
	}
	tsBody, err := renderTS(operations, contractVersion)
	if err != nil {
		fatal(err)
	}
	tsVocabBody, err := renderDenVocab(raw)
	if err != nil {
		fatal(err)
	}
	boundsBody, err := renderSchemaBounds(raw)
	if err != nil {
		fatal(err)
	}
	outputs := map[string][]byte{
		filepath.Join(outRoot, "lycaon", "pkg", "api", "types.generated.go"):             dtoBody,
		filepath.Join(outRoot, "lycaon", "pkg", "api", "types_index.generated_test.go"):  dtoIndex,
		filepath.Join(outRoot, "lycaon", "internal", "api", "operations.generated.go"):   goBody,
		filepath.Join(outRoot, "lycaon-den", "src", "api", "operations.generated.ts"):    tsBody,
		filepath.Join(outRoot, "lycaon-den", "src", "api", "vocab.generated.ts"):         tsVocabBody,
		filepath.Join(outRoot, "lycaon-den", "src", "api", "schema-bounds.generated.ts"): boundsBody,
	}
	for path, body := range outputs {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			fatal(err)
		}
		if err := os.WriteFile(path, body, 0o600); err != nil { // #nosec G306 -- generated artifact
			fatal(err)
		}
		fmt.Fprintln(os.Stdout, "wrote", path)
	}
}

func loadOperations(spec document) ([]operation, error) {
	var out []operation
	seen := make(map[string]struct{})
	for path, item := range spec.Paths {
		var pathParams []yaml.Node
		if node, ok := item["parameters"]; ok {
			if err := node.Decode(&pathParams); err != nil {
				return nil, fmt.Errorf("%s parameters: %w", path, err)
			}
		}
		for method, node := range item {
			method = strings.ToUpper(method)
			switch method {
			case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
			default:
				continue
			}
			var candidate operationSpec
			if err := node.Decode(&candidate); err != nil {
				return nil, fmt.Errorf("%s %s: %w", method, path, err)
			}
			id := strings.TrimSpace(candidate.OperationID)
			if !operationIDPattern.MatchString(id) {
				return nil, fmt.Errorf("%s %s needs a valid operationId", method, path)
			}
			if _, ok := seen[id]; ok {
				return nil, fmt.Errorf("duplicate operationId %q", id)
			}
			seen[id] = struct{}{}
			records, err := personActionDeclaration(method, candidate.PersonAction)
			if err != nil {
				return nil, fmt.Errorf("%s %s (%s): %w", method, path, id, err)
			}
			matches := pathParamPattern.FindAllStringSubmatch(path, -1)
			params := make([]string, 0, len(matches))
			for _, match := range matches {
				params = append(params, match[1])
			}
			query, err := spec.Components.queryParameters(pathParams, candidate.Parameters)
			if err != nil {
				return nil, fmt.Errorf("%s %s (%s): %w", method, path, id, err)
			}
			rateLimit, bounded, err := admissionDeclarations(method, candidate.RateLimit, candidate.ControlRead)
			if err != nil {
				return nil, fmt.Errorf("%s %s (%s): %w", method, path, id, err)
			}
			media, err := candidate.imageMediaTypes()
			if err != nil {
				return nil, fmt.Errorf("%s %s (%s): %w", method, path, id, err)
			}
			out = append(out, operation{ID: id, ImageMediaTypes: media, Method: method, Path: path, Params: params, Query: query, RecordsPersonAction: records, RateLimit: rateLimit, BoundedControlRead: bounded, Streams: candidate.streams()})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// personActionDeclaration reads x-person-action. Every operation that can
// change state declares record or none; reads declare nothing.
func personActionDeclaration(method, declared string) (bool, error) {
	declared = strings.TrimSpace(declared)
	switch method {
	case "GET", "HEAD", "OPTIONS":
		if declared != "" {
			return false, fmt.Errorf("reads are never recorded; remove x-person-action")
		}
		return false, nil
	}
	switch declared {
	case "record":
		return true, nil
	case "none":
		return false, nil
	default:
		return false, fmt.Errorf("x-person-action must be record or none, got %q", declared)
	}
}

// admissionDeclarations reads x-rate-limit and x-control-read. An undeclared
// rate limit takes the method default: reads are unlimited, writes share one
// limiter. Only a GET may be a bounded control read.
func admissionDeclarations(method, rateLimit, controlRead string) (string, bool, error) {
	rateLimit = strings.TrimSpace(rateLimit)
	if rateLimit != "" && !slices.Contains(rateLimitClasses, rateLimit) {
		return "", false, fmt.Errorf("x-rate-limit must be one of %v, got %q", rateLimitClasses, rateLimit)
	}
	switch strings.TrimSpace(controlRead) {
	case "":
		return rateLimit, false, nil
	case "bounded":
		if method != "GET" {
			return "", false, fmt.Errorf("x-control-read: bounded applies only to GET")
		}
		return rateLimit, true, nil
	default:
		return "", false, fmt.Errorf("x-control-read must be bounded, got %q", controlRead)
	}
}

func renderGo(operations []operation, contractVersion string) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("// Code generated by codegen-operations. DO NOT EDIT.\n\npackage api\n\n")
	b.WriteString("// contractVersion is the Host API contract this build serves (OpenAPI info.version).\n")
	fmt.Fprintf(&b, "const contractVersion = %q\n\n", contractVersion)
	b.WriteString("type generatedOperation struct {\n\tID string\n\tMethod string\n\tPath string\n")
	b.WriteString("\t// Params are the path parameter names in template order.\n\tParams []string\n")
	b.WriteString("\t// RecordsPersonAction records each completed call as a person action.\n\tRecordsPersonAction bool\n")
	b.WriteString("\t// RateLimit is the declared admission class; empty takes the method default.\n\tRateLimit operationRateLimit\n")
	b.WriteString("\t// BoundedControlRead may spend the provisional control slot.\n\tBoundedControlRead bool\n")
	b.WriteString("\t// Streams marks an event-stream response that stays open until the client leaves.\n\tStreams bool\n}\n\n")
	b.WriteString("// operationRateLimit is an OpenAPI x-rate-limit class.\ntype operationRateLimit string\n\n")
	b.WriteString("// Declared x-rate-limit classes.\nconst (\n")
	for _, class := range rateLimitClasses {
		fmt.Fprintf(&b, "\trateLimit%s operationRateLimit = %q\n", exported(class), class)
	}
	b.WriteString(")\n\n")
	b.WriteString("var (\n")
	for _, op := range operations {
		fmt.Fprintf(&b, "\toperation%s = generatedOperation{ID: %q, Method: %q, Path: %q", exported(op.ID), op.ID, op.Method, op.Path)
		if len(op.Params) > 0 {
			fmt.Fprintf(&b, ", Params: %#v", op.Params)
		}
		if op.RecordsPersonAction {
			b.WriteString(", RecordsPersonAction: true")
		}
		if op.RateLimit != "" {
			fmt.Fprintf(&b, ", RateLimit: rateLimit%s", exported(op.RateLimit))
		}
		if op.BoundedControlRead {
			b.WriteString(", BoundedControlRead: true")
		}
		if op.Streams {
			b.WriteString(", Streams: true")
		}
		b.WriteString("}\n")
	}
	b.WriteString(")\n")
	b.WriteString("\nvar allGeneratedOperations = []generatedOperation{\n")
	for _, op := range operations {
		fmt.Fprintf(&b, "\toperation%s,\n", exported(op.ID))
	}
	b.WriteString("}\n")
	return format.Source(b.Bytes())
}

func renderTS(operations []operation, contractVersion string) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("// Code generated by codegen-operations. DO NOT EDIT.\n\n")
	b.WriteString("import type { operations } from \"./types.ts\";\n\n")
	b.WriteString("/** Host API contract this client was built against (OpenAPI info.version). */\n")
	fmt.Fprintf(&b, "export const API_CONTRACT_VERSION = %q;\n\n", contractVersion)
	b.WriteString("export const API_OPERATIONS = {\n")
	for _, op := range operations {
		fmt.Fprintf(&b, "  %s: { method: %q, path: %q", op.ID, op.Method, op.Path)
		if len(op.ImageMediaTypes) != 0 {
			encoded, err := json.Marshal(op.ImageMediaTypes)
			if err != nil {
				return nil, err
			}
			fmt.Fprintf(&b, ", imageMediaTypes: %s", encoded)
		}
		if len(op.Query) != 0 {
			b.WriteString(", query: [\n")
			for _, parameter := range op.Query {
				encoded, err := json.Marshal(parameter)
				if err != nil {
					return nil, fmt.Errorf("%s query parameter %q: %w", op.ID, parameter.Name, err)
				}
				fmt.Fprintf(&b, "    %s,\n", encoded)
			}
			b.WriteString("  ]")
		}
		b.WriteString(" },\n")
	}
	b.WriteString("} as const;\n\n")
	b.WriteString("export type OperationId = keyof typeof API_OPERATIONS;\n")
	b.WriteString("type SuccessStatus = 200 | 201 | 202 | 203 | 204 | 205 | 206;\n")
	b.WriteString("type ResponseBody<T> = T extends { content: { \"application/json\": infer Body } } ? Body : T extends { content?: never } ? void : unknown;\n")
	b.WriteString("export type OperationResponse<Id extends OperationId> = ResponseBody<operations[Id][\"responses\"][keyof operations[Id][\"responses\"] & SuccessStatus]>;\n")
	b.WriteString("export type OperationRequestBody<Id extends OperationId> = operations[Id] extends { requestBody: { content: { \"application/json\": infer Body } } } ? Body : never;\n")
	b.WriteString("export type OperationQuery<Id extends OperationId> = operations[Id] extends { parameters: { query?: infer Query } } ? Query : never;\n\n")
	b.WriteString("export type OperationPathParameters = {\n")
	for _, op := range operations {
		fmt.Fprintf(&b, "  %s: ", op.ID)
		if len(op.Params) == 0 {
			b.WriteString("Record<string, never>;\n")
			continue
		}
		b.WriteString("{ ")
		for _, param := range op.Params {
			fmt.Fprintf(&b, "%s: string | number; ", tsProperty(param))
		}
		b.WriteString("};\n")
	}
	b.WriteString("};\n\n")
	b.WriteString("export function operationPath<Id extends OperationId>(id: Id, ...args: keyof OperationPathParameters[Id] extends never ? [] : [OperationPathParameters[Id]]): string {\n")
	b.WriteString("  const params = (args[0] ?? {}) as Record<string, string | number>;\n")
	b.WriteString("  return API_OPERATIONS[id].path.replace(/\\{([^{}]+)\\}/g, (_match, key: string) => {\n")
	b.WriteString("    const value = params[key];\n")
	b.WriteString("    if (value == null) throw new Error(`Missing path parameter ${key} for ${id}`);\n")
	b.WriteString("    return encodeURIComponent(String(value));\n")
	b.WriteString("  });\n}\n")
	return b.Bytes(), nil
}

func exported(id string) string {
	return strings.ToUpper(id[:1]) + id[1:]
}

func tsProperty(value string) string {
	if operationIDPattern.MatchString(value) {
		return value
	}
	return fmt.Sprintf("%q", value)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
