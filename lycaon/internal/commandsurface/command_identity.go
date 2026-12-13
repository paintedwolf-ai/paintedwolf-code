package commandsurface

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// CommandIdentity preserves Bash expansion and control semantics. Static argv
// forms also ignore equivalent literal quoting.
func CommandIdentity(line string) string {
	line = strings.TrimSpace(line)
	catalog, catalogErr := programLanguage()
	if catalogErr != nil || line == "" || !utf8.ValidString(line) || int64(len(line)) > languageLimit(catalog, "program_bytes") {
		return ""
	}
	tree, err := syntax.NewParser(syntax.Variant(syntax.LangBash), syntax.WithBudget(syntax.Budget{MaxBytes: languageLimit(catalog, "evaluation_memory_bytes")})).Parse(strings.NewReader(line), "")
	if err != nil || len(tree.Stmts) == 0 {
		return ""
	}
	static := true
	syntax.Walk(tree, func(node syntax.Node) bool {
		switch n := node.(type) {
		case nil, *syntax.File, *syntax.CallExpr, *syntax.Word, *syntax.BinaryCmd:
		case *syntax.Stmt:
			if n.Negated || n.Background {
				static = false
			}
		case *syntax.SglQuoted:
			if n.Dollar {
				static = false
			}
		case *syntax.DblQuoted:
			if n.Dollar {
				static = false
			}
		case *syntax.Lit:
			if strings.ContainsAny(n.Value, "*?[{~") {
				static = false
			}
		default:
			static = false
		}
		return static
	})
	prefix := "program:"
	if static {
		prefix = "argv:"
		syntax.Walk(tree, func(node syntax.Node) bool {
			if word, ok := node.(*syntax.Word); ok {
				literal, literalErr := expand.Fields(&expand.Config{}, word)
				if literalErr != nil || len(literal) != 1 {
					static = false
					return false
				}
				// JSON encodes literal values for identity, never execution.
				encoded, _ := json.Marshal(literal[0])
				word.Parts = []syntax.WordPart{&syntax.Lit{Value: string(encoded)}}
			}
			return true
		})
		if !static {
			return ""
		}
	}
	var formatted bytes.Buffer
	if err := syntax.NewPrinter().Print(&formatted, tree); err != nil {
		return ""
	}
	return prefix + formatted.String()
}

// SameCommandLine compares valid program identities without evaluating them.
func SameCommandLine(left, right string) bool {
	identity := CommandIdentity(left)
	return identity != "" && identity == CommandIdentity(right)
}

// ReferencesBarePython reports whether line contains any call expression whose
// command word is bare "python" or "python3" (or a dynamic/unparseable command
// word where bare Python invocation cannot be ruled out).
func ReferencesBarePython(line string) bool {
	line = strings.TrimSpace(line)
	catalog, catalogErr := programLanguage()
	if catalogErr != nil || line == "" || !utf8.ValidString(line) || int64(len(line)) > languageLimit(catalog, "program_bytes") {
		return line != ""
	}
	tree, err := syntax.NewParser(syntax.Variant(syntax.LangBash), syntax.WithBudget(syntax.Budget{MaxBytes: languageLimit(catalog, "evaluation_memory_bytes")})).Parse(strings.NewReader(line), "")
	if err != nil || len(tree.Stmts) == 0 {
		return true
	}
	found := false
	syntax.Walk(tree, func(node syntax.Node) bool {
		if found {
			return false
		}
		call, ok := node.(*syntax.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		if callArgsMayInvokeBarePython(call.Args) {
			found = true
			return false
		}
		return true
	})
	return found
}

func staticLiteralWord(w *syntax.Word) (string, bool) {
	if w == nil || len(w.Parts) == 0 {
		return "", false
	}
	var b strings.Builder
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			b.WriteString(p.Value)
		case *syntax.SglQuoted:
			if p.Dollar {
				return "", false
			}
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			if p.Dollar {
				return "", false
			}
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return "", false
				}
				b.WriteString(lit.Value)
			}
		default:
			return "", false
		}
	}
	return b.String(), true
}

func callArgsMayInvokeBarePython(args []*syntax.Word) bool {
	for i := 0; i < len(args); {
		word, static := staticLiteralWord(args[i])
		if !static {
			return true
		}
		if word == "python" || word == "python3" {
			return true
		}
		switch word {
		case "command", "builtin", "exec", "nohup":
			i++
			for i < len(args) {
				opt, ok := staticLiteralWord(args[i])
				if !ok {
					return true
				}
				if opt == "--" {
					i++
					break
				}
				if !strings.HasPrefix(opt, "-") || opt == "-" {
					break
				}
				i++
			}
		case "env":
			i++
			for i < len(args) {
				tok, ok := staticLiteralWord(args[i])
				if !ok {
					return true
				}
				if tok == "--" {
					i++
					break
				}
				if strings.HasPrefix(tok, "-") || strings.Contains(tok, "=") {
					i++
					continue
				}
				break
			}
		case "timeout", "nice":
			i++
			for i < len(args) {
				tok, ok := staticLiteralWord(args[i])
				if !ok {
					return true
				}
				if tok == "--" {
					i++
					break
				}
				if strings.HasPrefix(tok, "-") {
					i++
					continue
				}
				if word == "timeout" {
					i++
				}
				break
			}
		default:
			return false
		}
	}
	return false
}

// SameVerifyRecipe reports whether a run of command under runRuntime satisfies
// the declared verify recipe (declaredCommand, declaredRuntime). For commands
// that do not reference bare python/python3, python_runtime does not affect
// execution so unrelated commands continue to match. For commands that may
// invoke bare python/python3, the effective runtime selections must match
// (unmarked declared recipes default to "path"; omitted runs default to "auto").
func SameVerifyRecipe(command, runRuntime string, pythonObserved bool, declaredCommand, declaredRuntime string) bool {
	if !SameCommandLine(command, declaredCommand) {
		return false
	}
	if !pythonObserved && !ReferencesBarePython(declaredCommand) {
		return true
	}
	want := strings.TrimSpace(declaredRuntime)
	if want == "" {
		want = "path"
	}
	got := strings.TrimSpace(runRuntime)
	if got == "" {
		got = "auto"
	}
	return got == want
}

// CheckKey keeps check programs and working directories separate.
func CheckKey(command, cwd string) string {
	identity := CommandIdentity(command)
	if identity == "" {
		identity = "rendered:" + command
	}
	return identity + "\x00" + cwd
}
