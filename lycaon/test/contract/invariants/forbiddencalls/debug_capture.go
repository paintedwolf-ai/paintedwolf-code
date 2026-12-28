package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/token"
	"strings"

	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

var debugCapture = []invariants.Invariant{{
	// Capture filenames and their redirect variables are spelled once, in
	// internal/debugpaths.
	Name:    "debug-capture-names-live-in-debugpaths",
	Claim:   "Capture filenames and their redirect variables are spelled once, in internal/debugpaths.",
	Anchors: []invariants.Anchor{invariants.Func("internal/debugpaths", "Files"), invariants.Decl("internal/debugpaths", "FullDebugEnv")},
	Check: func(r *invariants.Run) {
		names := map[string]bool{debugpaths.FullDebugEnv: true, debugpaths.SessionDirEnv: true}
		files := debugpaths.Files()
		r.Expect(len(files), "debug capture catalog")
		for _, file := range files {
			for _, name := range []string{file.Name, file.FileEnv, file.EnableEnv} {
				if name != "" {
					names[name] = true
				}
			}
		}
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config", "test") {
			if invariants.Under(f, "internal/debugpaths") {
				continue
			}
			invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				if names[value] {
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(lit.Pos())}, "spells %s; use internal/debugpaths", value)
				}
			})
		}
	},
}}

var debugSwitch = []invariants.Invariant{{
	// Every *DebugEnabled gate delegates to debugpaths.Enabled, which honours
	// the main switch, so LYCAON_DEBUG_ALL reaches every capture.
	Name:    "debug-gates-delegate-to-the-chokepoint",
	Claim:   "Every *DebugEnabled gate delegates to debugpaths.Enabled, which honours the main switch, so LYCAON_DEBUG_ALL reaches every capture.",
	Anchors: []invariants.Anchor{invariants.Func("internal/debugpaths", "Enabled"), invariants.Func("internal/debugpaths", "FullDebugEnabled")},
	Check: func(r *invariants.Run) {
		enabledDecl := r.Declaration("internal/debugpaths", "Enabled")
		enabled := enabledDecl.Node.(*ast.FuncDecl)
		honours := false
		r.RefsTo(enabledDecl.File, enabled.Body, func(ref invariants.Reference) {
			if ref.Use == invariants.RefCall {
				honours = true
			}
		}, invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/debugpaths", Name: "FullDebugEnabled"})
		if !honours {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "debugpaths.Enabled must call FullDebugEnabled")
		}
		gates := 0
		enabledTarget := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/debugpaths", Name: "Enabled"}
		for _, f := range r.GoFiles(invariants.Production, "internal/observability") {
			f.Funcs(func(fn *ast.FuncDecl) {
				if fn.Recv != nil || !strings.HasSuffix(fn.Name.Name, "DebugEnabled") {
					return
				}
				gates++
				delegates := false
				r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
					if ref.Use == invariants.RefCall {
						delegates = true
					}
				}, enabledTarget)
				if !delegates {
					r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(fn.Pos())}, "%s must return debugpaths.Enabled(...)", fn.Name.Name)
				}
			})
		}
		r.Expect(gates, "*DebugEnabled gates in internal/observability")
	},
}, {
	// Debug toggles are read through debugpaths, never os.Getenv.
	// Call-only: value uses (such as an injected lookup) have no argument to inspect.
	Name:    "no-direct-debug-toggle-getenv",
	Claim:   "Debug toggles are read through debugpaths, never os.Getenv. Call-only: value uses (such as an injected lookup) have no argument to inspect.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/debugpaths", "FullDebugEnv")},
	Check: func(r *invariants.Run) {
		getenv := invariants.Identity{Pkg: "os", Name: "Getenv"}
		for _, pkg := range r.TypedPackages("internal", "cmd", "pkg", "config") {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				if invariants.Under(f, "internal/debugpaths") {
					continue
				}
				r.RefsTo(f, syntax[i], func(ref invariants.Reference) {
					if ref.Use != invariants.RefCall {
						return
					}
					call := ref.Node.(*ast.CallExpr)
					if len(call.Args) != 1 {
						return
					}
					tv := pkg.Info.Types[call.Args[0]]
					if tv.Value == nil || tv.Value.Kind() != constant.String {
						return
					}
					env := constant.StringVal(tv.Value)
					if env == debugpaths.FullDebugEnv || strings.HasPrefix(env, "LYCAON_") && strings.HasSuffix(env, "_DEBUG") {
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "os.Getenv(%q); read it through debugpaths", env)
					}
				}, getenv)
			}
		}
	},
}}

var overlayDir = []invariants.Invariant{{
	// Protected settings paths share one overlay directory definition.
	Name:    "overlay-dir-name-has-one-definition",
	Claim:   "Protected settings paths share one overlay directory definition.",
	Anchors: []invariants.Anchor{invariants.Func("internal/settingsoverlay", "DirName"), invariants.GoPath("internal/settingsoverlay/basenames.go")},
	Check: func(r *invariants.Run) {
		name := settingsoverlay.DirName()
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config", "test") {
			if f.Rel == "internal/settingsoverlay/basenames.go" {
				continue
			}
			invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				if value == name {
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(lit.Pos())}, "spells the overlay directory %q; use settingsoverlay.DirName()", name)
				}
			})
		}
	},
}}

// guardedMarkers are the host-written literals distinctive enough to scan
// for; the shorter ones reach Den through the same generated module.
var guardedMarkers = []string{hostmarker.VerbatimHeadTail, hostmarker.CompactionBannerOpen, hostmarker.Rejected}

// markerBoundaries precede a marker spelled as text: a quote or a regex
// anchor. An identifier character, space or brace makes it a field name.
const markerBoundaries = "\"`'^"

var frontendText = []invariants.Invariant{{
	Name:    "host-markers-have-one-spelling",
	Claim:   "Host markers have one spelling.",
	Anchors: []invariants.Anchor{invariants.Package("internal/hostmarker")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			if invariants.Under(f, "internal/hostmarker") {
				continue
			}
			for _, marker := range guardedMarkers {
				if spellsMarker(string(f.Bytes()), marker) {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s spells the host marker %q", f.Rel, marker)
				}
			}
		}
	},
}, {
	// Display text is cut by internal/runeclamp, on rune boundaries; a slice
	// with a marker appended can emit invalid UTF-8.
	Name:    "elision-markers-come-from-runeclamp",
	Claim:   "Display text is cut by internal/runeclamp, on rune boundaries; a slice with a marker appended can emit invalid UTF-8.",
	Anchors: []invariants.Anchor{invariants.Func("internal/runeclamp", "Clamp")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			if invariants.Under(f, "internal/runeclamp") {
				continue
			}
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				bin, ok := n.(*ast.BinaryExpr)
				if ok && bin.Op == token.ADD && (isElisionMarker(bin.X) || isElisionMarker(bin.Y)) && (slicesString(bin.X) || slicesString(bin.Y)) {
					r.ReportAt(bin.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(bin.Pos())}, "cuts text by offset and appends an elision marker; use internal/runeclamp")
				}
				return true
			})
		}
	},
}, {
	// The visual store writes under the injected artifacts directory only.
	Name:    "visual-store-has-no-home-paths",
	Claim:   "The visual store writes under the injected artifacts directory only.",
	Anchors: []invariants.Anchor{invariants.Package("internal/visual")},
	Check: func(r *invariants.Run) {
		needles := []string{
			"filepath.Join(home", "filepath.Join(homedir",
			`"/.paintedwolf"`, `'.paintedwolf'`, "~/.paintedwolf",
			`"/.paintedwolf-dev"`, `'.paintedwolf-dev'`, "~/.paintedwolf-dev",
			`"/.lycaon"`, `'.lycaon'`, "~/.lycaon",
			`"/.paintedwolfcode"`, `'.paintedwolfcode'`, "~/.paintedwolfcode",
		}
		userHomeDir := invariants.Identity{Pkg: "os", Name: "UserHomeDir"}
		for _, f := range r.GoFiles(invariants.Production, "internal/visual") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "os.UserHomeDir; inject the artifacts directory")
			}, userHomeDir)
			for _, needle := range needles {
				if strings.Contains(string(f.Bytes()), needle) {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s hardcodes the home path %q; inject the artifacts directory", f.Rel, needle)
				}
			}
		}
	},
}}

func isElisionMarker(expr ast.Expr) bool {
	value, ok := invariants.LiteralString(expr)
	return ok && (value == "…" || value == "...")
}

func slicesString(expr ast.Expr) bool {
	slice, ok := expr.(*ast.SliceExpr)
	return ok && slice.High != nil
}

func spellsMarker(body, marker string) bool {
	for offset := 0; ; {
		idx := strings.Index(body[offset:], marker)
		if idx < 0 {
			return false
		}
		at := offset + idx
		offset = at + 1
		if at == 0 {
			return true
		}
		if strings.ContainsRune(markerBoundaries, rune(body[at-1])) {
			return true
		}
		// A `\n` escape immediately before the marker, inside one literal.
		if at >= 2 && body[at-1] == 'n' && body[at-2] == '\\' {
			return true
		}
	}
}
