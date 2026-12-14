// Command codegen-wire-enums generates wire vocabularies from docs/openapi/vocab.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	repoRoot := flag.String("repo-root", ".", "repository root (contains docs/openapi/vocab)")
	check := flag.Bool("check", false, "exit 1 if any output is stale")
	stageDir := flag.String("stage-dir", "", "write outputs under this directory plus a manifest of repo-relative paths; never touches the repository")
	flag.Parse()

	absRoot, err := filepath.Abs(*repoRoot)
	if err != nil {
		fatal(err)
	}
	outputs, err := planOutputs(absRoot)
	if err != nil {
		fatal(err)
	}
	if *check {
		if err := checkOutputs(outputs); err != nil {
			fatal(err)
		}
		fmt.Fprintln(os.Stdout, "wire enum codegen OK")
		return
	}
	if *stageDir == "" {
		fatal(fmt.Errorf("--stage-dir is required to generate; scripts/codegen-wire-enums.sh publishes the staged tree"))
	}
	if err := stageOutputs(absRoot, *stageDir, outputs); err != nil {
		fatal(err)
	}
}

// planOutputs renders every generated file from the vocabularies under absRoot.
func planOutputs(absRoot string) ([]outputFile, error) {
	vocabDir := filepath.Join(absRoot, "docs", "openapi", "vocab")
	enums, err := loadVocabDir(vocabDir)
	if err != nil {
		return nil, err
	}
	if len(enums) == 0 {
		return nil, fmt.Errorf("no enum YAML under %s", vocabDir)
	}

	var outputs []outputFile
	schemaOutputs := map[string]int{}
	for _, e := range enums {
		if e.GoPackage == "" || e.OpenAPI {
			openapiPath := filepath.Join(absRoot, "docs", "openapi", "components", "schemas", e.openAPIFileName())
			openapiBody := renderOpenAPI(e)
			outputs = append(outputs, outputFile{path: openapiPath, body: openapiBody, hint: "OpenAPI " + e.Name})
		}

		goDir := filepath.Join(absRoot, filepath.FromSlash(e.goDir()))
		if err := e.resolvePackage(goDir); err != nil {
			return nil, err
		}
		goPath := filepath.Join(goDir, e.goFileName())
		goBody, err := renderGo(e)
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, outputFile{path: goPath, body: goBody, hint: "pkg/api " + e.Name})

		if e.JSONSchema != "" {
			jsonPath := filepath.Join(absRoot, filepath.FromSlash(e.JSONSchema))
			jsonBody, err := renderJSONSchema(e)
			if err != nil {
				return nil, err
			}
			outputs = append(outputs, outputFile{path: jsonPath, body: jsonBody, hint: "JSON Schema " + e.Name})
		}

		if e.StateMachine != nil {
			tsPath := filepath.Join(absRoot, filepath.FromSlash(e.StateMachine.TSFile))
			outputs = append(outputs, outputFile{path: tsPath, body: renderTSStateMachine(e), hint: "Den " + e.Name + " state machine"})
		}

		for _, rel := range e.ToolSchemas {
			schemaPath := filepath.Join(absRoot, filepath.FromSlash(rel))
			// Multiple independent domains can project onto one schema. Build
			// one staged file, carrying forward every preceding projection.
			index, exists := schemaOutputs[schemaPath]
			if !exists {
				source, err := os.ReadFile(schemaPath) // #nosec G304 -- vocabulary-declared repository path
				if err != nil {
					return nil, err
				}
				index = len(outputs)
				schemaOutputs[schemaPath] = index
				outputs = append(outputs, outputFile{path: schemaPath, body: source, hint: "tool schema " + rel})
			}
			schemaBody, err := renderToolSchemaEnum(e, outputs[index].body)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", rel, err)
			}
			outputs[index].body = schemaBody
		}

		if e.TSGroups != nil {
			body, err := renderTSGroups(e)
			if err != nil {
				return nil, err
			}
			outputs = append(outputs, outputFile{path: filepath.Join(absRoot, filepath.FromSlash(e.TSGroups.Path)), body: body, hint: "Den " + e.Name + " groups"})
		}

		if e.TSLabels != nil {
			labelPath := filepath.Join(absRoot, filepath.FromSlash(e.TSLabels.Path))
			labelBody := renderLabelsTS(e)
			outputs = append(outputs, outputFile{path: labelPath, body: labelBody, hint: "Den " + e.Name + " labels"})
		}
	}

	predicates, err := loadPredicates(filepath.Join(vocabDir, "predicates"), enums)
	if err != nil {
		return nil, err
	}
	if len(predicates) > 0 {
		body, err := renderGoPredicates(predicates, enums)
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, outputFile{path: filepath.Join(absRoot, "lycaon", "pkg", "api", "predicates.generated.go"), body: body, hint: "pkg/api predicates"})
	}

	sqlOutputs, err := planSQLOutputs(absRoot, enums, predicates)
	if err != nil {
		return nil, err
	}
	outputs = append(outputs, sqlOutputs...)

	if body, ok := renderGroupsTS(enums); ok {
		path := filepath.Join(absRoot, "lycaon-den", "src", "api", "vocab-groups.generated.ts")
		outputs = append(outputs, outputFile{path: path, body: body, hint: "Den vocabulary groups"})
	}

	vocabJSON, err := renderVocabCatalogJSON(enums)
	if err != nil {
		return nil, err
	}
	outputs = append(outputs, outputFile{
		path: filepath.Join(absRoot, "schemas", "wire_vocabularies.generated.json"),
		body: vocabJSON,
		hint: "JSON wire vocabulary catalog",
	})
	if e, ok := findEnum(enums, "ApiErrorCode"); ok {
		path := filepath.Join(absRoot, "lycaon-den", "src", "api", "api-error-recovery.generated.ts")
		outputs = append(outputs, outputFile{path: path, body: renderErrorRecoveryTS(e), hint: "Den API error recovery"})
	}

	if e, ok := findEnum(enums, "MessageKind"); ok {
		path := filepath.Join(absRoot, "lycaon-den", "src", "api", "message-kinds.generated.ts")
		outputs = append(outputs, outputFile{path: path, body: renderMessageKindsTS(e), hint: "Den MessageKind model history and presentation"})
	}

	if et, ok := findEnum(enums, "EventTopic"); ok {
		tsPath := filepath.Join(absRoot, "lycaon-den", "src", "api", "event-topics.generated.ts")
		tsBody, err := renderEventTopicsTS(et)
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, outputFile{path: tsPath, body: tsBody, hint: "Den EventTopic list"})

		payloadsPath := filepath.Join(absRoot, "lycaon-den", "src", "api", "event-payloads.generated.ts")
		payloadsBody, err := renderEventPayloadsTS(et)
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, outputFile{path: payloadsPath, body: payloadsBody, hint: "Den event payload map"})

		envelopePath := filepath.Join(absRoot, "docs", "openapi", "components", "schemas", "event-envelope.generated.yaml")
		envelopeBody := renderEventEnvelopeOpenAPI(et)
		outputs = append(outputs, outputFile{path: envelopePath, body: envelopeBody, hint: "OpenAPI event envelope"})

		for _, topic := range et.Values {
			path := filepath.Join(absRoot, "docs", "schemas", "events", topic.ID+".json")
			body, err := renderEventPayloadJSONSchema(topic)
			if err != nil {
				return nil, err
			}
			outputs = append(outputs, outputFile{path: path, body: body, hint: "JSON Schema event payload " + topic.ID})
		}
		envelopeJSONPath := filepath.Join(absRoot, "docs", "schemas", "events", "envelope.json")
		envelopeJSONBody, err := renderEventEnvelopeJSONSchema()
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, outputFile{path: envelopeJSONPath, body: envelopeJSONBody, hint: "JSON Schema event envelope"})
	}

	return outputs, nil
}

// planSQLOutputs renders the codegen regions of every SQL source that has any.
func planSQLOutputs(absRoot string, enums []EnumDef, predicates []PredicateDef) ([]outputFile, error) {
	byName := make(map[string]EnumDef, len(enums))
	for _, e := range enums {
		byName[e.Name] = e
	}
	byPredicate := make(map[string]PredicateDef, len(predicates))
	for _, p := range predicates {
		byPredicate[p.Name] = p
	}
	paths, err := sqlRegionFiles(absRoot)
	if err != nil {
		return nil, err
	}
	var outputs []outputFile
	for _, path := range paths {
		source, err := os.ReadFile(path) // #nosec G304 -- repository SQL source
		if err != nil {
			return nil, err
		}
		body, regions, err := renderSQLRegions(byName, byPredicate, source)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if regions > 0 {
			outputs = append(outputs, outputFile{path: path, body: body, hint: "SQL vocabulary regions"})
		}
	}
	return outputs, nil
}

// checkOutputs reports the first output whose file differs from its rendering.
func checkOutputs(outputs []outputFile) error {
	for _, out := range outputs {
		existing, err := os.ReadFile(out.path) // #nosec G304 -- path from Taskfile / repo layout
		if err != nil || string(existing) != string(out.body) {
			return fmt.Errorf("stale %s (%s) — run ./task codegen:wire-enums", out.path, out.hint)
		}
	}
	return nil
}

// stageOutputs writes outputs under stageDir at their repository-relative
// paths, plus a manifest of those paths.
func stageOutputs(absRoot, stageDir string, outputs []outputFile) error {
	var manifest strings.Builder
	for _, out := range outputs {
		rel, err := filepath.Rel(absRoot, out.path)
		if err != nil || strings.HasPrefix(rel, "..") {
			return fmt.Errorf("generated output outside repository: %s", out.path)
		}
		staged := filepath.Join(stageDir, rel)
		if err := os.MkdirAll(filepath.Dir(staged), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(staged, out.body, 0o600); err != nil { // #nosec G306 -- generated artifact
			return err
		}
		manifest.WriteString(rel + "\n")
	}
	return os.WriteFile(filepath.Join(stageDir, "manifest"), []byte(manifest.String()), 0o600) // #nosec G306 -- staging metadata
}

type outputFile struct {
	path string
	body []byte
	hint string
}

func findEnum(enums []EnumDef, name string) (EnumDef, bool) {
	for _, e := range enums {
		if e.Name == name {
			return e, true
		}
	}
	return EnumDef{}, false
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

func kebabSchemaFile(name string) string {
	var b strings.Builder
	for i, r := range name {
		if i > 0 && r >= 'A' && r <= 'Z' {
			b.WriteByte('-')
		}
		if r >= 'A' && r <= 'Z' {
			b.WriteRune(r - 'A' + 'a')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
