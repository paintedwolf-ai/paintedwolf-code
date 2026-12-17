// Command codegen-policy-codes writes the stock policy code catalog: in
// internal/policycode/codes.generated.go one named value per code the stock
// policy registry and the approval outcome catalog declare, with the result
// visibility the policy vocabulary gives it; in stock.generated.go the
// lookup table of those codes and the retired codes, which keep resolving for
// persisted records but have no name host code could raise.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/approvaloutcome"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

func main() {
	root := flag.String("root", ".", "lycaon module root")
	check := flag.Bool("check", false, "exit 1 if the generated file is stale")
	flag.Parse()
	if err := run(*root, *check); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func stockOutcomes() (*approvaloutcome.Config, error) {
	data, err := config.ReadEmbedded(config.ApprovalOutcomeCodes)
	if err != nil {
		return nil, err
	}
	var cfg approvaloutcome.Config
	if err := config.DecodeYAML(data, &cfg); err != nil {
		return nil, err
	}
	if err := approvaloutcome.ValidateRows(context.Background(), &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func run(root string, check bool) error {
	registry, err := os.ReadFile(filepath.Join(root, "..", "schemas", "guidance_registry.json")) // #nosec G304 -- repo path
	if err != nil {
		return err
	}
	outcomes, err := stockOutcomes()
	if err != nil {
		return err
	}
	vocabulary, err := policycode.LoadVocabulary()
	if err != nil {
		return err
	}
	retired, err := config.ReadEmbedded(config.RetiredPolicyCodes)
	if err != nil {
		return err
	}
	reserved, err := packageScope(filepath.Join(root, "internal", "policycode"))
	if err != nil {
		return err
	}
	codes, err := declaredCodes(registry, outcomes, vocabulary, reserved)
	if err != nil {
		return err
	}
	retiredCodes, err := retiredCodes(retired, codes)
	if err != nil {
		return err
	}
	named, err := renderNamed(codes)
	if err != nil {
		return err
	}
	table, err := renderStock(append(codes, retiredCodes...))
	if err != nil {
		return err
	}
	for path, src := range map[string][]byte{
		filepath.Join(root, "internal", "policycode", "codes.generated.go"): named,
		filepath.Join(root, "internal", "policycode", "stock.generated.go"): table,
	} {
		if err := emit(path, src, check); err != nil {
			return err
		}
	}
	return nil
}

func emit(path string, src []byte, check bool) error {
	if check {
		have, err := os.ReadFile(path) // #nosec G304 -- module path
		if err != nil || !bytes.Equal(have, src) {
			return fmt.Errorf("stale %s — run ./task codegen:guidance-registry", path)
		}
		return nil
	}
	if err := os.WriteFile(path, src, 0o600); err != nil {
		return err
	}
	fmt.Println("wrote", path)
	return nil
}

// retiredCodes reads the retired code catalog. It refuses a code a live row or
// approval outcome declares, and a visibility that is not a result visibility.
func retiredCodes(raw []byte, live []declared) ([]declared, error) {
	rows, err := policycode.ParseRetired(raw)
	if err != nil {
		return nil, err
	}
	declaredLive := map[string]bool{}
	for _, c := range live {
		declaredLive[c.id] = true
	}
	out := make([]declared, 0, len(rows))
	for id, visibility := range rows {
		if declaredLive[id] {
			return nil, fmt.Errorf("retired policy code %s is still declared", id)
		}
		out = append(out, declared{id: id, visibility: visibility})
	}
	slices.SortFunc(out, func(a, b declared) int { return strings.Compare(a.id, b.id) })
	return out, nil
}

type declared struct {
	id, ident  string
	visibility api.ToolResultUiVisibility
	approval   bool
}

// approvalOutcomesFunc names the generated function listing approval outcomes.
const approvalOutcomesFunc = "ApprovalOutcomes"

// packageScope returns the exported package-level names policycode's own
// sources declare, which no generated code may shadow.
func packageScope(dir string) (map[string]bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{approvalOutcomesFunc: true}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || strings.HasSuffix(name, ".generated.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name.IsExported() {
					names[d.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.IsExported() {
							names[s.Name.Name] = true
						}
					case *ast.ValueSpec:
						for _, n := range s.Names {
							if n.IsExported() {
								names[n.Name] = true
							}
						}
					}
				}
			}
		}
	}
	return names, nil
}

// declaredCodes reads every registry row and approval outcome. A code whose
// identifier reserved holds is refused.
func declaredCodes(registry []byte, outcomes *approvaloutcome.Config, vocabulary *policycode.Vocabulary, reserved map[string]bool) ([]declared, error) {
	var reg struct {
		HintCodes map[string]struct {
			Category string `json:"category"`
			Severity string `json:"severity"`
			Emit     string `json:"emit"`
		} `json:"hint_codes"`
	}
	if err := json.Unmarshal(registry, &reg); err != nil {
		return nil, fmt.Errorf("guidance registry: %w", err)
	}
	var out []declared
	for id, row := range reg.HintCodes {
		if strings.TrimSpace(row.Category) == "" {
			return nil, fmt.Errorf("%s: stock policy declares no category", id)
		}
		visibility, err := vocabulary.Visibility(policycode.Metadata{Category: row.Category, Severity: row.Severity, Emit: row.Emit})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		out = append(out, declared{id: id, visibility: visibility})
	}
	for id, row := range outcomes.Outcomes {
		out = append(out, declared{id: id, visibility: row.UIVisibility, approval: true})
	}
	idents := map[string]string{}
	for i := range out {
		ident := identFor(out[i].id)
		if reserved[ident] {
			return nil, fmt.Errorf("code %s names reserved identifier %s", out[i].id, ident)
		}
		if prior, dup := idents[ident]; dup {
			return nil, fmt.Errorf("codes %s and %s share identifier %s", prior, out[i].id, ident)
		}
		idents[ident] = out[i].id
		out[i].ident = ident
	}
	slices.SortFunc(out, func(a, b declared) int { return strings.Compare(a.ident, b.ident) })
	return out, nil
}

// identFor spells an identifier from a code: TOOL_ARGS_INVALID → ToolArgsInvalid.
func identFor(id string) string {
	var b strings.Builder
	for _, part := range strings.Split(strings.ToLower(id), "_") {
		if part != "" {
			b.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	return b.String()
}

const header = "// Code generated by codegen-policy-codes. DO NOT EDIT.\n" +
	"// Source: schemas/guidance_registry.json, security/host/approval-outcome-codes.yaml,\n" +
	"// platform/host/retired-policy-codes.yaml\n\n"

// renderNamed names every live code and approval outcome.
func renderNamed(codes []declared) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(header)
	b.WriteString("package policycode\n\n")
	b.WriteString("import \"github.com/lycaon/lycaon/pkg/api\"\n\n")
	b.WriteString("// Declared codes.\nvar (\n")
	for _, c := range codes {
		fmt.Fprintf(&b, "\t%s = Code{%s, %s}\n", c.ident, strconv.Quote(c.id), visibilityIdent(c.visibility))
	}
	b.WriteString(")\n\n")
	fmt.Fprintf(&b, "// %s returns the outcomes declared by the stock approval catalog.\n", approvalOutcomesFunc)
	fmt.Fprintf(&b, "func %s() []Code {\nreturn []Code{\n", approvalOutcomesFunc)
	for _, c := range codes {
		if c.approval {
			fmt.Fprintf(&b, "%s,\n", c.ident)
		}
	}
	b.WriteString("}\n}\n")
	return format.Source(b.Bytes())
}

// renderStock writes the lookup table of every stock code, retired included.
func renderStock(codes []declared) ([]byte, error) {
	slices.SortFunc(codes, func(a, b declared) int { return strings.Compare(a.id, b.id) })
	var b bytes.Buffer
	b.WriteString(header)
	b.WriteString("package policycode\n\n")
	b.WriteString("import \"github.com/lycaon/lycaon/pkg/api\"\n\n")
	b.WriteString("var stock = map[string]Code{\n")
	for _, c := range codes {
		fmt.Fprintf(&b, "\t%s: {%s, %s},\n", strconv.Quote(c.id), strconv.Quote(c.id), visibilityIdent(c.visibility))
	}
	b.WriteString("}\n")
	return format.Source(b.Bytes())
}

func visibilityIdent(v api.ToolResultUiVisibility) string {
	if v == api.ToolResultUiVisibilityBenign {
		return "api.ToolResultUiVisibilityBenign"
	}
	return "api.ToolResultUiVisibilityNormal"
}
