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
		invariants.Func("internal/coordinator/kick", "KickEngine.QueuePendingText"),
		invariants.Func("internal/guidance", "FormatCoordinatorNudge"),
	},
	Check: func(r *invariants.Run) {
		scan := invariants.GuidanceEmissionOf(r)
		for _, site := range scan.QueuePendingTextSites {
			r.ReportAt(site, invariants.ID{Call: "check", Finding: "violation", Key: "QueuePendingText"}, "queue a registered hint through the coordinator nudge")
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
		for _, pkg := range r.TypedPackages(coordinatorScanRoots...) {
			for _, f := range pkg.Files {
				f.Funcs(func(fn *ast.FuncDecl) {
					if fn.Body == nil {
						return
					}
					textObjs := map[types.Object]bool{}
					if fn.Type.Params != nil {
						for _, field := range fn.Type.Params.List {
							for _, name := range field.Names {
								if slices.Contains(userTextParams, name.Name) {
									if obj := pkg.Info.Defs[name]; obj != nil {
										textObjs[obj] = true
									}
								}
							}
						}
					}
					// Track locals assigned from user text (by parameter name or api.Message.Content).
					ast.Inspect(fn.Body, func(n ast.Node) bool {
						switch s := n.(type) {
						case *ast.AssignStmt:
							for i, rhs := range s.Rhs {
								if i < len(s.Lhs) && isTypedUserText(r, pkg.Info, f, rhs, textObjs) {
									if id, ok := s.Lhs[i].(*ast.Ident); ok {
										if obj := pkg.Info.ObjectOf(id); obj != nil {
											textObjs[obj] = true
										}
									}
								}
							}
						case *ast.ValueSpec:
							for i, rhs := range s.Values {
								if i < len(s.Names) && isTypedUserText(r, pkg.Info, f, rhs, textObjs) {
									if obj := pkg.Info.ObjectOf(s.Names[i]); obj != nil {
										textObjs[obj] = true
									}
								}
							}
						}
						return true
					})
					report := func() {
						r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(fn.Pos())}, "%s probes user text and reaches a behavior sink", fn.Name.Name)
					}
					var sinks []token.Pos
					probesNamedText := false
					invariants.CallExprs(fn.Body, func(call *ast.CallExpr) {
						if deliversGuidance(r, f, call) {
							sinks = append(sinks, call.Pos())
						}
						name := invariants.CalleeName(call)
						probesNamedText = probesNamedText || slices.Contains(userTextProbes, name) && len(call.Args) > 0 &&
							isNamedUserText(r, f, call.Args[0]) && !probesNewline(name, call)
					})
					if len(sinks) == 0 {
						return
					}
					// Text named as the user's needs no control flow: the function already does both.
					if probesNamedText {
						report()
						return
					}
					probeFlags := map[types.Object]bool{}
					exprProbesUserText := func(expr ast.Expr) bool {
						found := false
						ast.Inspect(expr, func(n ast.Node) bool {
							if found {
								return false
							}
							switch node := n.(type) {
							case *ast.CallExpr:
								name := invariants.CalleeName(node)
								if slices.Contains(userTextProbes, name) && len(node.Args) > 0 &&
									isTypedUserText(r, pkg.Info, f, node.Args[0], textObjs) && !probesNewline(name, node) {
									found = true
									return false
								}
							case *ast.Ident:
								if probeFlags[pkg.Info.ObjectOf(node)] {
									found = true
									return false
								}
							}
							return true
						})
						return found
					}
					bodyDeliversGuidance := func(node ast.Node) bool {
						return node != nil && slices.ContainsFunc(sinks, func(pos token.Pos) bool {
							return node.Pos() <= pos && pos < node.End()
						})
					}
					// An early exit decides whether every later sink is reached.
					exitsBeforeGuidance := func(body *ast.BlockStmt) bool {
						if len(body.List) == 0 {
							return false
						}
						switch body.List[len(body.List)-1].(type) {
						case *ast.ReturnStmt, *ast.BranchStmt:
							return slices.ContainsFunc(sinks, func(pos token.Pos) bool { return pos >= body.End() })
						}
						return false
					}
					reported := false
					ast.Inspect(fn.Body, func(n ast.Node) bool {
						if reported {
							return false
						}
						switch node := n.(type) {
						case *ast.AssignStmt:
							for i, rhs := range node.Rhs {
								if i < len(node.Lhs) && exprProbesUserText(rhs) {
									if id, ok := node.Lhs[i].(*ast.Ident); ok {
										if obj := pkg.Info.ObjectOf(id); obj != nil {
											probeFlags[obj] = true
										}
									}
								}
							}
						case *ast.IfStmt:
							if exprProbesUserText(node.Cond) && (bodyDeliversGuidance(node.Body) || bodyDeliversGuidance(node.Else) || exitsBeforeGuidance(node.Body)) {
								report()
								reported = true
								return false
							}
						case *ast.SwitchStmt:
							if node.Tag != nil && exprProbesUserText(node.Tag) && bodyDeliversGuidance(node.Body) {
								report()
								reported = true
								return false
							}
							for _, stmt := range node.Body.List {
								if cc, ok := stmt.(*ast.CaseClause); ok {
									for _, ce := range cc.List {
										if exprProbesUserText(ce) && bodyDeliversGuidance(cc) {
											report()
											reported = true
											return false
										}
									}
								}
							}
						}
						return true
					})
				})
			}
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

// isNamedUserText reports text whose variable is named as the user's.
func isNamedUserText(r *invariants.Run, f *invariants.GoFile, expr ast.Expr) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return slices.Contains(userTextParams, e.Name)
	case *ast.CallExpr:
		if res := r.ResolveCall(f, e); res.IsResolved() && res.Object.Recv == "" && res.Object.Pkg == "strings" {
			switch res.Object.Name {
			case "TrimSpace", "ToLower", "ToUpper":
				return len(e.Args) > 0 && isNamedUserText(r, f, e.Args[0])
			}
		}
	case *ast.SelectorExpr:
		if id, ok := e.X.(*ast.Ident); ok {
			return slices.Contains(userTextParams, id.Name)
		}
	}
	return false
}

func isTypedUserText(r *invariants.Run, info *types.Info, f *invariants.GoFile, expr ast.Expr, textObjs map[types.Object]bool) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return textObjs[info.ObjectOf(e)] || slices.Contains(userTextParams, e.Name)
	case *ast.CallExpr:
		if res := r.ResolveCall(f, e); res.IsResolved() && res.Object.Recv == "" && res.Object.Pkg == "strings" {
			switch res.Object.Name {
			case "TrimSpace", "ToLower", "ToUpper":
				return len(e.Args) > 0 && isTypedUserText(r, info, f, e.Args[0], textObjs)
			}
		}
	case *ast.SelectorExpr:
		if sel := info.Selections[e]; sel != nil && sel.Kind() == types.FieldVal && sel.Obj().Name() == "Content" {
			if named, ok := pointee(sel.Recv()).(*types.Named); ok && named.Obj().Pkg() != nil &&
				named.Obj().Pkg().Path() == "github.com/lycaon/lycaon/pkg/api" && named.Obj().Name() == "Message" {
				return true
			}
		}
		if id, ok := e.X.(*ast.Ident); ok {
			return textObjs[info.ObjectOf(id)] || slices.Contains(userTextParams, id.Name)
		}
	}
	return false
}
