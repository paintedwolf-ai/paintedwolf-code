package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"gopkg.in/yaml.v3"
)

var guidanceEmission = []invariants.Invariant{{
	Name:  "guidance-no-inline-emission",
	Claim: "Agent feedback is emitted through registered hint codes and templates, never as inline prose.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/coordinator/kick", "KickEngine.QueuePendingGuidance"),
		invariants.Func("internal/guidance", "FormatCoordinatorNudge"),
	},
	Check: func(r *invariants.Run) {
		scan := invariants.GuidanceEmissionOf(r)
		for _, site := range scan.QueuePendingGuidanceSites {
			r.ReportAt(site, invariants.ID{Call: "check", Finding: "violation", Key: "QueuePendingGuidance"}, "takes rendered text; queue a registered hint through the coordinator nudge")
		}
		for _, site := range scan.InlineCodeNudgeLiterals {
			r.ReportAt(site, invariants.ID{Call: "check", Finding: "violation", Key: "inline-code"}, "inline \"Code: …\" nudge literal; register a hint and template")
		}
	},
}, {
	Name:    "tool-envelope-no-inline-hint-consts",
	Claim:   "Tool envelope packages carry hints by registered code.",
	Anchors: []invariants.Anchor{invariants.Func("internal/guidance", "EnvelopeHintMessage")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/scan", "internal/repomap") {
			for _, decl := range f.Syntax().Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || gen.Tok != token.CONST {
					continue
				}
				for _, spec := range gen.Specs {
					value := spec.(*ast.ValueSpec)
					for i, name := range value.Names {
						if !strings.HasSuffix(name.Name, "Hint") || i >= len(value.Values) {
							continue
						}
						if _, ok := invariants.LiteralString(value.Values[i]); ok {
							r.ReportAt(name.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(name.Pos())}, "const %s holds hint prose; use the hint registry", name.Name)
						}
					}
				}
			}
		}
	},
}}

// catalogCopyWindow is long enough not to collide with common identifiers.
const catalogCopyWindow = 40

// copyPlaceholderRE matches format verbs and template tags that interrupt
// otherwise identical copy.
var copyPlaceholderRE = regexp.MustCompile(`%[+\-# 0-9.]*[a-zA-Z]|\{\{.*?\}\}|\{%.*?%\}`)

var catalogCopy = []invariants.Invariant{{
	Name:    "production-go-holds-no-catalog-copy",
	Claim:   "Production Go renders catalog copy instead of restating it: nothing renders both, so two copies drift apart unnoticed.",
	Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/packs")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/guidance/host_markers.go", Reason: "the single spelling of markers the host writes and reads back; the catalog and the constant are one vocabulary"},
		{Call: "check", Finding: "violation", Key: "internal/datamark/datamark.go", Reason: "the untrusted-retrieval teaching is rendered into every framed body as well as the prompt partial"},
	},
	Check: func(r *invariants.Run) {
		windows := catalogCopyWindows(r)
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				if source, ok := matchCatalogCopy(value, windows); ok {
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "restates catalog copy from %s; render the catalog body", source)
				}
			})
		}
	},
}}

// catalogCopyWindows indexes the first window of every prose line and policy
// copy field in the stock packs.
func catalogCopyWindows(r *invariants.Run) map[string]string {
	out := map[string]string{}
	add := func(text, source string) {
		text = normalizeCopy(text)
		if len(text) < catalogCopyWindow {
			return
		}
		if _, seen := out[text[:catalogCopyWindow]]; !seen {
			out[text[:catalogCopyWindow]] = source
		}
	}
	for _, file := range r.Tree("lycaon/config/packs", ".md", ".yaml") {
		rel := "lycaon/config/packs/" + file.Rel
		switch {
		case strings.HasSuffix(rel, ".md"):
			fenced := false
			for _, line := range strings.Split(file.Text(), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "```") {
					fenced = !fenced
					continue
				}
				// Fenced examples and tables share format boilerplate with code.
				if !fenced && line != "" && !strings.HasPrefix(line, "|") {
					add(line, rel)
				}
			}
		case strings.Contains(rel, "/policy/"):
			var unit map[string]any
			r.Must(yaml.Unmarshal(file.Bytes(), &unit))
			for _, key := range []string{"what", "cause", "why", "fix", "instead", "message", "title"} {
				if value, ok := unit[key].(string); ok {
					add(value, rel)
				}
			}
		}
	}
	r.Expect(len(out), "catalog copy windows")
	return out
}

func matchCatalogCopy(text string, windows map[string]string) (string, bool) {
	if len(text) < catalogCopyWindow {
		return "", false
	}
	normalized := normalizeCopy(text)
	for i := 0; i+catalogCopyWindow <= len(normalized); i++ {
		if source, ok := windows[normalized[i:i+catalogCopyWindow]]; ok {
			return source, true
		}
	}
	return "", false
}

func normalizeCopy(text string) string {
	if strings.ContainsAny(text, "%{") {
		text = copyPlaceholderRE.ReplaceAllString(text, " ")
	}
	return strings.Join(strings.Fields(text), " ")
}

// Host decisions read declared codes and typed fields, never prose.
var prose = []invariants.Invariant{{
	Name:    "mcp-error-bridge-reads-codes",
	Claim:   "The MCP CallTool error bridge reads the declared code field.",
	Anchors: []invariants.Anchor{invariants.GoPath("internal/mcp/call_envelope.go")},
	Check: func(r *invariants.Run) {
		f := r.GoFile("internal/mcp/call_envelope.go")
		r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
			r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "strings.%s classifies error prose", ref.Object.Name)
		},
			invariants.Identity{Pkg: "strings", Name: "Contains"},
			invariants.Identity{Pkg: "strings", Name: "ContainsAny"},
			invariants.Identity{Pkg: "strings", Name: "EqualFold"},
		)
	},
}}

// coordinatorScanRoots run turns; their decisions branch on typed state.
var coordinatorScanRoots = []string{"internal/session", "internal/coordinator", "internal/workflow"}

var userTextProbes = []string{"Contains", "HasPrefix", "HasSuffix", "EqualFold", "MatchString"}

var userTextParams = []string{"userPrompt", "userMessage", "message", "text"}

var userText = []invariants.Invariant{{
	Name:    "no-error-text-parsing-in-coordinator-packages",
	Claim:   "Errors are classified by sentinel and errors.Is, never by their text.",
	Anchors: []invariants.Anchor{invariants.Package("internal/session"), invariants.Package("internal/coordinator/loopwake"), invariants.Package("internal/workflow")},
	Check: func(r *invariants.Run) {
		errType := types.Universe.Lookup("error").Type().Underlying().(*types.Interface)
		probeTargets := []invariants.Identity{
			{Pkg: "strings", Name: "Contains"},
			{Pkg: "strings", Name: "HasPrefix"},
			{Pkg: "strings", Name: "HasSuffix"},
			{Pkg: "bytes", Name: "Contains"},
			{Pkg: "bytes", Name: "HasPrefix"},
			{Pkg: "bytes", Name: "HasSuffix"},
			{Pkg: "regexp", Name: "MatchString"},
			{Pkg: "regexp", Recv: "Regexp", Name: "MatchString"},
		}
		for _, pkg := range r.TypedPackages(coordinatorScanRoots...) {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				r.CallsTo(f, syntax[i], invariants.AcceptUse("a matcher alone reads no error text"), func(call *ast.CallExpr, target invariants.Identity) {
					for _, arg := range call.Args {
						inner, ok := ast.Unparen(arg).(*ast.CallExpr)
						if !ok || invariants.CalleeName(inner) != "Error" || len(inner.Args) != 0 {
							continue
						}
						sel, ok := inner.Fun.(*ast.SelectorExpr)
						if !ok {
							continue
						}
						if t := pkg.Info.TypeOf(sel.X); t != nil && types.Implements(t, errType) {
							r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "%s over an error's text; use typed sentinels and errors.Is", target.Name)
						}
					}
				}, probeTargets...)
			}
		}
	},
}, {
	Name:    "no-user-text-probe-to-behavior-sink",
	Claim:   "A string probe of the user's text never feeds a behavior sink.",
	Anchors: []invariants.Anchor{invariants.Package("internal/session"), invariants.Package("internal/workflow")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, coordinatorScanRoots...) {
			f.Funcs(func(fn *ast.FuncDecl) {
				params := map[string]bool{}
				for _, field := range fn.Type.Params.List {
					for _, name := range field.Names {
						if slices.Contains(userTextParams, name.Name) {
							params[name.Name] = true
						}
					}
				}
				probes, sinks := false, false
				invariants.CallExprs(fn.Body, func(call *ast.CallExpr) {
					name := invariants.CalleeName(call)
					probes = probes || slices.Contains(userTextProbes, name) && len(call.Args) > 0 &&
						isUserText(r, f, call.Args[0], params) && !probesNewline(name, call)
					sinks = sinks || deliversGuidance(r, f, call)
				})
				if probes && sinks {
					r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(fn.Pos())}, "%s probes user text and reaches a behavior sink", fn.Name.Name)
				}
			})
		}
	},
}}

// Interface methods, bound method values and renamed adapters share the
// declared anchor ID and Envelope types. A metrics Emit has neither.
func deliversGuidance(r *invariants.Run, f *invariants.GoFile, call *ast.CallExpr) bool {
	pkg := r.Types().Packages[f.Pkg]
	if pkg == nil {
		return false
	}
	fn := pkg.Info.TypeOf(call.Fun)
	if fn == nil {
		return false
	}
	sig, ok := fn.Underlying().(*types.Signature)
	if !ok || sig.Params().Len() < 2 {
		return false
	}
	params := sig.Params()
	isAnchor := func(i int, name string) bool {
		t, ok := types.Unalias(params.At(i).Type()).(*types.Named)
		return ok && t.Obj().Pkg() != nil && t.Obj().Pkg().Path() == "github.com/lycaon/lycaon/internal/coordinator/anchor" && t.Obj().Name() == name
	}
	return isAnchor(params.Len()-2, "ID") && isAnchor(params.Len()-1, "Envelope")
}

func probesNewline(name string, call *ast.CallExpr) bool {
	if name != "Contains" || len(call.Args) < 2 {
		return false
	}
	value, _ := invariants.LiteralString(call.Args[1])
	return value == "\n"
}

func isUserText(r *invariants.Run, f *invariants.GoFile, expr ast.Expr, params map[string]bool) bool {
	switch e := expr.(type) {
	case *ast.Ident:
		return params[e.Name] || slices.Contains(userTextParams, e.Name)
	case *ast.CallExpr:
		if res := r.ResolveCall(f, e); res.IsResolved() && res.Object.Recv == "" && res.Object.Pkg == "strings" {
			switch res.Object.Name {
			case "TrimSpace", "ToLower", "ToUpper":
				return len(e.Args) > 0 && isUserText(r, f, e.Args[0], params)
			}
		}
	case *ast.SelectorExpr:
		if id, ok := e.X.(*ast.Ident); ok {
			return params[id.Name] || slices.Contains(userTextParams, id.Name)
		}
	}
	return false
}
