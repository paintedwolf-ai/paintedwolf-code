// Package hintsites checks the production source references behind catalog
// banners and incoming rejections. It inventories producers, not executions or the full call graph.
package hintsites

import (
	"go/ast"
	"go/token"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const module = "github.com/lycaon/lycaon/internal/"

// Each sink identifies a concrete producer and its code argument, not
// merely a method spelling. Template producers use the guidance ref slot.
type sink struct {
	owner    string
	arg      int
	template bool
}

var producers = map[string]sink{
	"AppendOutputBanner":      {"guidance", 1, false},
	"EnvelopeHintMessage":     {"guidance", 3, false},
	"RenderHintFields":        {"guidance", 1, false},
	"Message":                 {"bundledhint", 1, false},
	"RenderGuidance":          {"guidance", 1, true},
	"RenderGuidanceWithReach": {"guidance", 2, true},
	"raise":                   {"guidance.enrichAccumulator", 0, false},
	"raiseRejection":          {"guidance.enrichAccumulator", 0, false},
	"toolReject":              {"coordinator/promptloop.toolInvocations", 0, false},
	"WithFeedback":            {"guidance.ToolResultFacts", 0, false},
	"EvidenceCheckMeta":       {"guidance.HintConfig", 0, false},
}

type candidate struct {
	sink   sink
	owner  string
	values []string
}

// Inventory retains symbols and candidate arguments only. ASTs can be
// released after each file, even for a whole checkout.
type Inventory struct {
	rejections *rejectionSources
	constants  map[string]string
	fields     map[string]string
	sites      []candidate
	templates  map[string][]string
}

// New constructs an inventory for one candidate source tree.
func New() *Inventory {
	return &Inventory{
		constants: map[string]string{},
		fields:    map[string]string{},
		templates: map[string][]string{},
	}
}

var codeLine = regexp.MustCompile(`(?m)^[ \t]*Code:[ \t]+([A-Z][A-Z0-9_]*)[ \t]*\r?$`)

// Template records literal code lines only. A template is inert unless
// production renders it by unit identity.
func (i *Inventory) Template(rel string, body []byte) {
	parts := strings.SplitN(rel, "/", 4)
	if len(parts) != 4 || parts[2] != "guidance" || !strings.HasSuffix(parts[3], ".md") {
		return
	}
	ref := strings.TrimSuffix(parts[3], ".md")
	for _, m := range codeLine.FindAllSubmatch(body, -1) {
		i.templates[ref] = append(i.templates[ref], string(m[1]))
	}
}

// Production selects host implementation files relative to the Go module.
func Production(rel string) bool {
	if !strings.HasPrefix(rel, "internal/") || !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_") || part == "testdata" || part == "testutil" || part == "testsetup" || part == "vendor" {
			return false
		}
	}
	return true
}

// File examines a module-relative source file, including declarations in
// different files or packages from their uses.
func (i *Inventory) File(rel string, f *ast.File) {
	if !Production(rel) || ast.IsGenerated(f) {
		return
	}
	src := source{inventory: i, pkg: strings.TrimPrefix(path.Dir(rel), "internal/"), imports: map[string]string{}}
	for _, imp := range f.Imports {
		raw, _ := strconv.Unquote(imp.Path.Value)
		name := path.Base(raw)
		if imp.Name != nil {
			name = imp.Name.Name
		}
		if target, ok := strings.CutPrefix(raw, module); ok {
			src.imports[name] = target
		}
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if st, ok := s.Type.(*ast.StructType); ok {
						for _, field := range st.Fields.List {
							for _, n := range field.Names {
								if typ := src.qualified(field.Type); typ != "" {
									i.fields[src.pkg+"."+s.Name.Name+"."+n.Name] = typ
								}
							}
						}
					}
				case *ast.ValueSpec:
					if i.rejections != nil {
						src.refusal(s)
					}
					if d.Tok == token.CONST && len(s.Names) == len(s.Values) {
						for k, n := range s.Names {
							if value := src.value(s.Values[k]); len(value) == 1 {
								i.constants[src.pkg+"."+n.Name] = value[0]
							}
						}
					}
				}
			}
		case *ast.FuncDecl:
			if d.Body != nil && (i.rejections != nil || hasProducer(d.Body)) {
				src.returnsCode = src.refusalReturn(d)
				src.function(d.Recv, d.Type, d.Body)
			}
		}
	}
}

func hasProducer(body *ast.BlockStmt) bool {
	for n := range ast.Preorder(body) {
		if c, ok := n.(*ast.CallExpr); ok {
			if _, known := producers[callName(c)]; known {
				return true
			}
		}
	}
	return false
}

func (i *Inventory) resolve(value string) string {
	for depth := 0; strings.HasPrefix(value, "@"); depth++ {
		if depth >= 32 {
			return ""
		}
		value = i.constants[value[1:]]
	}
	literal, _ := strconv.Unquote(value)
	return literal
}

func (i *Inventory) owner(expr string) string {
	parts := strings.Split(expr, ".")
	if len(parts) < 3 {
		return expr
	}
	name := strings.Join(parts[:2], ".")
	for _, field := range parts[2:] {
		name = i.fields[name+"."+field]
	}
	return name
}

// Missing lists banners with no recognized producer in stable order.
func (i *Inventory) Missing(banners []string) []string {
	active := map[string]bool{}
	for _, site := range i.sites {
		if i.owner(site.owner) != site.sink.owner {
			continue
		}
		for _, v := range site.values {
			if name := i.resolve(v); name != "" {
				if site.sink.template {
					for _, code := range i.templates[name] {
						active[code] = true
					}
				} else {
					active[name] = true
				}
			}
		}
	}
	var missing []string
	for _, code := range banners {
		if !active[code] {
			missing = append(missing, code)
		}
	}
	slices.Sort(missing)
	return missing
}
