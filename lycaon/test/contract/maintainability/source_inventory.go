package maintainability

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

type source struct {
	Path, Language string
	Test           bool
	Body           []byte
}

// discoverSources reads the handwritten sources of a checkout.
func discoverSources(tree *workingTree) ([]source, error) {
	generated, err := generatedOutputs(tree)
	if err != nil {
		return nil, err
	}
	var sources []source
	for _, relative := range tree.files() {
		language := languageOf(relative)
		// A tracked deletion or a link is not maintained source.
		if language == "" || excludedPath(relative) || generated[relative] || !tree.regular(relative) {
			continue
		}
		body, err := tree.read(relative)
		if err != nil {
			return nil, fmt.Errorf("read maintained source %s: %w", relative, err)
		}
		sources = append(sources, source{relative, language, testPath(relative), body})
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("maintainability source inventory is empty")
	}
	return sources, nil
}

func languageOf(relative string) string {
	switch filepath.Ext(relative) {
	case ".go":
		return "go"
	case ".ts", ".mts", ".cts":
		return "typescript"
	case ".tsx":
		return "tsx"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript"
	case ".rs":
		return "rust"
	case ".py":
		return "python"
	case ".sh", ".bash":
		return "bash"
	case ".md":
		// Only design docs carry a word budget.
		if strings.HasPrefix(relative, "docs/") {
			return "markdown"
		}
	}
	if relative == "task" {
		return "bash"
	}
	return ""
}

// excludedPath drops upstream material and source-shaped fixture inputs.
func excludedPath(relative string) bool {
	if strings.HasPrefix(relative, "third_party/") || strings.HasPrefix(relative, "lycaon/test/fixtures/") {
		return true
	}
	parts := strings.Split(relative, "/")
	return slices.Contains(parts, "vendor") || slices.Contains(parts, "node_modules") || slices.Contains(parts, "testdata")
}

//go:embed test-code.json
var testCodeRule []byte

// testCode is the one declaration of test code, which scripts changed coverage reads too.
var testCode = func() (rule struct {
	Directories []string `json:"directories"`
	Names       []string `json:"names"`
}) {
	if err := json.Unmarshal(testCodeRule, &rule); err != nil || len(rule.Directories) == 0 || len(rule.Names) == 0 {
		panic(fmt.Sprintf("maintainability test-code rule is invalid: %v", err))
	}
	for _, pattern := range rule.Names {
		if _, err := path.Match(pattern, ""); err != nil {
			panic(fmt.Sprintf("maintainability test-code name glob %q: %v", pattern, err))
		}
	}
	return rule
}()

func testPath(relative string) bool {
	for _, part := range strings.Split(path.Dir(relative), "/") {
		if slices.Contains(testCode.Directories, part) {
			return true
		}
	}
	name := path.Base(relative)
	for _, pattern := range testCode.Names {
		if matched, _ := path.Match(pattern, name); matched {
			return true
		}
	}
	return false
}

// generatedOutputs trusts generator declarations, never filenames or
// self-declared headers, so handwritten code cannot opt out of its budget.
func generatedOutputs(tree *workingTree) (map[string]bool, error) {
	var taskfile struct {
		Tasks map[string]struct {
			Dir       string
			Generates []string
		}
	}
	raw, err := tree.read("Taskfile.yml")
	if err == nil {
		err = yaml.Unmarshal(raw, &taskfile)
	}
	if err != nil {
		return nil, fmt.Errorf("read generator declarations: %w", err)
	}
	out := map[string]bool{}
	for name, task := range taskfile.Tasks {
		if !strings.HasPrefix(name, "codegen:") && name != "db:sqlc" {
			continue
		}
		dir := ""
		switch task.Dir {
		case "":
		case "{{.GO_DIR}}":
			dir = "lycaon"
		default:
			return nil, fmt.Errorf("unrecognized generator directory %q for %s", task.Dir, name)
		}
		for _, pattern := range task.Generates {
			if strings.Contains(pattern, "{{") {
				return nil, fmt.Errorf("unresolved generator output %s: %s", name, pattern)
			}
			matches, err := glob(tree, path.Join(dir, pattern))
			if err != nil {
				return nil, fmt.Errorf("expand generator output %s: %w", pattern, err)
			}
			for _, match := range matches {
				out[match] = true
			}
		}
	}
	// codegen:wire-enums derives its outputs from the vocabulary files.
	vocabulary, err := glob(tree, "docs/openapi/vocab/*.yaml")
	if err != nil {
		return nil, err
	}
	for _, file := range vocabulary {
		var entry struct {
			Name         string
			GoFile       string            `yaml:"go_file"`
			GoPackage    string            `yaml:"go_package"`
			OpenAPI      bool              `yaml:"openapi"`
			Groups       map[string]string `yaml:"groups"`
			StateMachine *struct {
				TSFile string `yaml:"ts_file"`
			} `yaml:"state_machine"`
			TSLabels *struct{ Path string } `yaml:"ts_labels"`
			TSGroups *struct{ Path string } `yaml:"ts_groups"`
		}
		raw, err := tree.read(file)
		if err == nil {
			err = yaml.Unmarshal(raw, &entry)
		}
		if err != nil {
			return nil, fmt.Errorf("read wire vocabulary %s: %w", file, err)
		}
		if entry.GoFile == "" {
			var snake strings.Builder
			for i, r := range entry.Name {
				if r >= 'A' && r <= 'Z' {
					if i > 0 {
						snake.WriteByte('_')
					}
					r += 'a' - 'A'
				}
				snake.WriteRune(r)
			}
			entry.GoFile = snake.String() + "_ids.generated.go"
		}
		goDir := "lycaon/pkg/api"
		if entry.GoPackage != "" {
			goDir = entry.GoPackage
		}
		out[goDir+"/"+entry.GoFile] = true
		if entry.StateMachine != nil {
			out[entry.StateMachine.TSFile] = true
		}
		if entry.TSLabels != nil {
			out[entry.TSLabels.Path] = true
		}
		if entry.TSGroups != nil {
			out[entry.TSGroups.Path] = true
		}
		if len(entry.Groups) > 0 && (entry.GoPackage == "" || entry.OpenAPI) {
			out["lycaon-den/src/api/vocab-groups.generated.ts"] = true
		}
		if entry.Name == "ApiErrorCode" {
			out["lycaon-den/src/api/api-error-recovery.generated.ts"] = true
		}
		if entry.Name == "EventTopic" {
			out["lycaon-den/src/api/event-topics.generated.ts"] = true
			out["lycaon-den/src/api/event-payloads.generated.ts"] = true
		}
	}
	if predicates, err := glob(tree, "docs/openapi/vocab/predicates/*.yaml"); err != nil {
		return nil, err
	} else if len(predicates) > 0 {
		out["lycaon/pkg/api/predicates.generated.go"] = true
	}
	return out, nil
}
