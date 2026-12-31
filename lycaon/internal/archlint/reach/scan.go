package reach

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/archlint"

	"golang.org/x/tools/go/ssa"
)

// tableRead matches a table named where SQL reads it. DELETE FROM is a write.
var tableRead = regexp.MustCompile(`(?i)(\bdelete\s+)?\b(?:from|join)\s+["` + "`" + `]?([a-z_][a-z0-9_]*)`)

func relPos(dir string, pos token.Position) string {
	pos.Filename = relPath(dir, pos.Filename)
	return pos.String()
}

// relPath names a path inside dir relative to it.
func relPath(dir, path string) string {
	if rel, err := filepath.Rel(dir, path); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return path
}

// scanFunction records what one reachable function reads and which context
// keys it sets or reads.
func scanFunction(fset *token.FileSet, fn *ssa.Function, cfg Config, p *pass) {
	for _, b := range fn.Blocks {
		for _, instr := range b.Instrs {
			if isVTabDeclare(instr) {
				continue
			}
			for _, op := range instr.Operands(nil) {
				switch v := (*op).(type) {
				case *ssa.Const:
					if v.Value != nil && v.Value.Kind() == constant.String {
						p.recordSQL(cfg, fset, fn, instr, constant.StringVal(v.Value))
					}
				case *ssa.Global:
					p.recordSQL(cfg, fset, fn, instr, p.embedded[v.Object()])
				}
			}
			call, ok := instr.(*ssa.Call)
			if !ok {
				continue
			}
			common := call.Common()
			switch {
			case common.StaticCallee() != nil && common.StaticCallee().String() == "context.WithValue" && len(common.Args) == 3:
				if id, ok := keyID(common.Args[1], cfg); ok {
					p.keysSet[id] = true
				}
			case common.IsInvoke() && common.Method.FullName() == "(context.Context).Value" && len(common.Args) == 1:
				if id, ok := keyID(common.Args[0], cfg); ok {
					if _, seen := p.keysRead[id]; !seen {
						p.keysRead[id] = archlint.Finding{
							Kind: KindUnsetCtxKey, Key: id, Pos: relPos(cfg.Dir, fset.Position(call.Pos())),
							Message: "context key " + id + " is read but no shipped program sets it",
						}
					}
				}
			}
		}
	}
}

// isVTabDeclare reports a SQLite virtual-table schema declaration, which
// describes a module's columns to SQLite rather than a stored table.
func isVTabDeclare(instr ssa.Instruction) bool {
	call, ok := instr.(*ssa.Call)
	if !ok {
		return false
	}
	common := call.Common()
	if common.IsInvoke() {
		return common.Method.FullName() == "(modernc.org/sqlite/vtab.Context).Declare"
	}
	callee := common.StaticCallee()
	if callee == nil {
		return false
	}
	name := callee.String()
	return name == "(modernc.org/sqlite/vtab.Context).Declare" || name == "(*modernc.org/sqlite/vtab.Context).Declare"
}

// recordSQL notes a string fn holds, and each table it reads as SQL.
func (p *pass) recordSQL(cfg Config, fset *token.FileSet, fn *ssa.Function, instr ssa.Instruction, text string) {
	p.recordReads(text)
	if pkg := fn.Package(); text != "" && pkg != nil && cfg.reported(pkg.Pkg.Path()) {
		p.recordText(cfg, pkg.Pkg.Path(), text, fset.Position(instr.Pos()))
	}
}

// recordReads notes each table the SQL text reads.
func (p *pass) recordReads(sql string) {
	for _, m := range tableRead.FindAllStringSubmatch(sql, -1) {
		if m[1] == "" {
			p.reads[strings.ToLower(m[2])] = true
		}
	}
}

// collectEmbeddedStrings maps each package-level variable a //go:embed directive
// fills to its file's text, so a statement kept in a .sql file counts as a
// read where a reachable function loads the variable.
func collectEmbeddedStrings(fset *token.FileSet, files []*ast.File, info *types.Info, out map[types.Object]string) error {
	readEmbed := func(dir string, comments []*ast.Comment, specs []ast.Spec) error {
		// Only a string or []byte variable holds one file's text; an embed.FS holds a tree.
		var holders []types.Object
		for _, spec := range specs {
			for _, id := range spec.(*ast.ValueSpec).Names {
				if object := info.Defs[id]; object != nil && object.Type().String() != "embed.FS" {
					holders = append(holders, object)
				}
			}
		}
		if len(holders) == 0 {
			return nil
		}
		for _, comment := range comments {
			name, ok := strings.CutPrefix(comment.Text, "//go:embed ")
			if !ok {
				continue
			}
			name = strings.TrimSpace(name)
			if unquoted, err := strconv.Unquote(name); err == nil {
				name = unquoted
			}
			body, err := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- a //go:embed source in the loaded module
			if err != nil {
				return fmt.Errorf("read //go:embed %q in %s: %w", name, dir, err)
			}
			for _, object := range holders {
				out[object] = string(body)
			}
		}
		return nil
	}
	for _, file := range files {
		dir := filepath.Dir(fset.Position(file.Pos()).Filename)
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			if gen.Doc != nil {
				if err := readEmbed(dir, gen.Doc.List, gen.Specs); err != nil {
					return err
				}
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || vs.Doc == nil {
					continue
				}
				if err := readEmbed(dir, vs.Doc.List, []ast.Spec{vs}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// queriedTexts returns the scoped (package, text) keys of the variables
// Config.Queried names. A name that matches none exempts nothing, so its
// columns are reported.
func queriedTexts(names []string, embedded map[types.Object]string) map[sqlText]bool {
	out := map[sqlText]bool{}
	for object, text := range embedded {
		if slices.Contains(names, object.Pkg().Path()+"."+object.Name()) {
			out[sqlText{pkg: object.Pkg().Path(), text: text}] = true
		}
	}
	return out
}

// keyID names a context key by its constant value, global or named type, and
// reports whether the key belongs to a reported package.
func keyID(v ssa.Value, cfg Config) (string, bool) {
	if mi, ok := v.(*ssa.MakeInterface); ok {
		v = mi.X
	}
	if load, ok := v.(*ssa.UnOp); ok && load.Op == token.MUL {
		if g, ok := load.X.(*ssa.Global); ok && g.Pkg != nil {
			return g.Pkg.Pkg.Path() + "." + g.Name(), cfg.reported(g.Pkg.Pkg.Path())
		}
	}
	t := v.Type()
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return "", false
	}
	id := named.Obj().Pkg().Path() + "." + named.Obj().Name()
	if c, ok := v.(*ssa.Const); ok && c.Value != nil {
		id += "(" + c.Value.ExactString() + ")"
	}
	return id, cfg.reported(named.Obj().Pkg().Path())
}

// unsetKeys reports keys some GOOS reads that no GOOS sets.
func unsetKeys(passes []*pass) []archlint.Finding {
	set := map[string]bool{}
	read := map[string]archlint.Finding{}
	for _, p := range passes {
		for id := range p.keysSet {
			set[id] = true
		}
		for id, f := range p.keysRead {
			if _, seen := read[id]; !seen {
				read[id] = f
			}
		}
	}
	var out []archlint.Finding
	for id, f := range read {
		if !set[id] {
			out = append(out, f)
		}
	}
	return out
}

// writeOnlyTables reports tables no reachable query or schema view reads.
func writeOnlyTables(schema Schema, passes []*pass) []archlint.Finding {
	read := map[string]bool{}
	for _, p := range passes {
		for t := range p.reads {
			read[t] = true
		}
	}
	for _, body := range schema.Readers {
		for _, m := range tableRead.FindAllStringSubmatch(body, -1) {
			if m[1] == "" {
				read[strings.ToLower(m[2])] = true
			}
		}
	}
	var out []archlint.Finding
	for _, t := range schema.Tables {
		if !read[strings.ToLower(t.Name)] {
			out = append(out, archlint.Finding{
				Kind: KindWriteOnlyTable, Key: t.Name, Pos: t.Pos,
				Message: "table " + t.Name + " has no reader a shipped program reaches",
			})
		}
	}
	return out
}
