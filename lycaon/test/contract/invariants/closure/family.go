// Package closure holds the invariants that close a host registry over its
// producers and readers: what the catalog declares is produced, read and
// present on disk, and nothing outside it is named.
package closure

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/paintedwolf-ai/snib"
)

// Family is the closure rule table.
var Family = invariants.Family{Name: "closure", Invariants: slices.Concat(planWalkRules, []invariants.Invariant{
	{Name: "unsettled-worker-wakes-reach-waits", Claim: "Worker wakes identify unsettled jobs and reach subscribed waits.", Anchors: []invariants.Anchor{invariants.Func("internal/coordinator/loopwake", "Nudges.Nudge")}, Check: unsettledWorkerWakesReachWaits},
	{Name: "worker-facts-have-one-reader", Claim: "Operations and waits derive worker facts through the same reader.", Anchors: []invariants.Anchor{invariants.Decl("internal/workerstate", "Facts"), invariants.Func("internal/session/workeroutcomes", "StateReader.Observe")}, Check: workerFactsHaveOneReader},
	{Name: "capture-scripts-name-only-catalog-files", Claim: "Capture scripts use the debug catalog names so redirects reach the intended files.", Anchors: []invariants.Anchor{invariants.Func("internal/debugpaths", "Files")}, Check: captureScriptsNameOnlyCatalogFiles},
	{Name: "evidence-producers-match-fingerprint-arms", Claim: "Every evidence producer has a matching fingerprint branch so its records can be identified.", Anchors: []invariants.Anchor{invariants.Func("internal/evidence", "buildEvidenceRecord")}, Check: evidenceProducersMatchFingerprintArms},
	{Name: "every-tool-says-what-its-result-proves", Claim: "Every tool a model can call declares the evidence kind of its results or why they prove nothing, so no result is left without a handle unnoticed.", Anchors: []invariants.Anchor{invariants.Dir("lycaon/" + toolSchemas)}, Check: everyToolSaysWhatItsResultProves},
	{Name: "briefing-settings-are-read", Claim: "Production code reads each file briefing setting so configured limits take effect.", Anchors: []invariants.Anchor{invariants.Decl("internal/filebriefing", "Config")}, Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "Version", Reason: "the schema version the loader checks"},
	}, Check: briefingSettingsAreRead},
	{Name: "event-topics-have-publish-sites", Claim: "Every event topic has a production publisher so subscribers do not wait for an impossible event.", Anchors: []invariants.Anchor{invariants.Decl("pkg/api", "EventTopic")}, Check: eventTopicsHavePublishSites},
	{Name: "revisioned-event-topics-never-regress", Claim: "Each event with a revision publishes it under the key its subscribers use.", Anchors: []invariants.Anchor{
		invariants.Decl("pkg/api", "EventTopic"),
		invariants.File("docs/openapi/vocab/EventTopic.yaml"),
		invariants.Decl("internal/events", "PublishKey"),
	}, Check: revisionedEventTopicsNeverRegress},
	{Name: "scanner-assets-live-where-the-host-reads-them", Claim: "Runtime scanner assets stay outside guidance packs so the host can find them after installation.", Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/runtime/scanners")}, Check: scannerAssetsLiveWhereTheHostReadsThem},
	{Name: "harness-scripts-read-typed-closeout-observations", Claim: "Harness scripts read closeout observations from the typed pending field, so they do not depend on the text of a prompt.", Anchors: []invariants.Anchor{invariants.Decl("internal/api", "harnessPendingDTO"), invariants.Dir("scripts")}, Check: harnessScriptsReadTypedCloseoutObservations},
	{Name: "rules-name-paths-that-exist", Claim: "Every repository path that a rule names exists, so moving code cannot silently switch a rule off.", Anchors: []invariants.Anchor{invariants.Dir("lycaon/" + rulesDir)}, Exempt: sampleProjectPaths, Check: rulesNamePathsThatExist},
})}

var scriptWord = regexp.MustCompile(`[A-Za-z0-9._/-]+`)

// The capture scripts cannot import the Go catalog, so each capture file and
// redirect variable they name must be one internal/debugpaths declares.
func captureScriptsNameOnlyCatalogFiles(r *invariants.Run) {
	names, envs := map[string]bool{}, map[string]bool{}
	for _, f := range debugpaths.Files() {
		names[f.Name] = true
		if f.FileEnv != "" {
			envs[f.FileEnv] = true
		}
	}
	for _, rel := range []string{"scripts/debug-session.sh", "scripts/debug-capture.sh"} {
		text := r.Text(rel)
		for _, span := range scriptWord.FindAllStringIndex(text, -1) {
			word := text[span[0]:span[1]]
			site := invariants.TextSite(rel, text, span[0], word)
			base := word[strings.LastIndexByte(word, '/')+1:]
			switch {
			case (strings.HasSuffix(word, ".jsonl") || strings.HasSuffix(word, ".log")) && !names[base]:
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s writes %s, which the debug path catalog does not declare", rel, word)
			case strings.HasPrefix(word, "LYCAON_") && strings.HasSuffix(word, "_FILE") && !envs[word]:
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s exports %s, which the debug path catalog does not declare", rel, word)
			}
		}
	}
}

// Each evidence-producing tool the binding declares has an arm in the
// fingerprint indexer's switch on toolName, and each arm a declared tool.
func evidenceProducersMatchFingerprintArms(r *invariants.Run) {
	tools := invariants.YAML(r, "lycaon/config/"+config.EvidenceKinds.String()).Child(r, "tools")
	var producers, arms []snib.Item
	r.Expect(len(tools.Keys(r)), "tool declarations")
	for i := 0; i < len(tools.Node.Content); i += 2 {
		key, entry := tools.Node.Content[i], tools.Node.Content[i+1]
		var tool struct {
			Produces *struct {
				Kind string `yaml:"kind"`
			} `yaml:"produces_evidence"`
		}
		r.Must(entry.Decode(&tool))
		if tool.Produces == nil {
			continue
		}
		if strings.TrimSpace(tool.Produces.Kind) == "" {
			r.Fatalf("%s:%d missing evidence kind for %s", tools.File, key.Line, key.Value)
		}
		name := strings.ToLower(strings.TrimSpace(key.Value))
		producers = append(producers, snib.InputItem(snib.InputSite{File: tools.File, Line: key.Line, Key: name}))
	}
	file, fn := r.FuncNamed("internal/evidence", "buildEvidenceRecord")
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		sw, ok := n.(*ast.SwitchStmt)
		if !ok {
			return true
		}
		if id, ok := sw.Tag.(*ast.Ident); !ok || id.Name != "toolName" {
			return true
		}
		for _, stmt := range sw.Body.List {
			for _, expr := range stmt.(*ast.CaseClause).List {
				name, status := r.StringValue(file, expr, snib.ReportUse("a fingerprint arm needs a constant tool name"))
				if status == snib.StringConstant {
					arms = append(arms, snib.GoItem(name, expr.Pos()))
				}
			}
		}
		return false
	})
	r.Expect(len(arms), "toolName arms in buildEvidenceRecord")
	r.ExactCoverage("agree_1", snib.Side{Name: "evidence producers", Items: producers}, snib.Side{Name: "fingerprint arms", Items: arms})
}

const toolSchemas = "config/" + string(config.ToolSchemasDir)

// The schema directory is the list of tools a model can call. The loader
// refuses an entry with neither a kind nor a reason. Whether a reason is a good
// one is not seen here.
func everyToolSaysWhatItsResultProves(r *invariants.Run) {
	tools := invariants.YAML(r, "lycaon/config/"+config.EvidenceKinds.String()).Child(r, "tools")
	declared, silent := map[string]bool{}, map[string]int{}
	for i := 0; i < len(tools.Node.Content); i += 2 {
		key := tools.Node.Content[i]
		declared[key.Value] = true
		var tool struct {
			Without string `yaml:"without_evidence"`
		}
		r.Must(tools.Node.Content[i+1].Decode(&tool))
		if tool.Without != "" {
			silent[key.Value] = key.Line
		}
	}
	schemas := r.Glob("lycaon/" + toolSchemas + "/*.yaml")
	r.Expect(len(schemas), "tool schemas")
	for _, schema := range schemas {
		name := strings.TrimSuffix(path.Base(schema), ".yaml")
		delete(silent, name)
		if !declared[name] {
			r.ReportInput(snib.InputSite{File: schema, Line: 1, Key: name}, invariants.ID{Call: "check", Finding: "violation", Key: name}, "evidence-kinds.yaml does not say what a result of %s proves", name)
		}
	}
	for name, line := range silent {
		r.ReportInput(snib.InputSite{File: tools.File, Line: line, Key: name}, invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s is no tool a model can call", name)
	}
}

// Every file-briefing.yaml leaf is read by production code outside its loader.
func briefingSettingsAreRead(r *invariants.Run) {
	settings := r.TypedPackage("internal/filebriefing").Types.Scope().Lookup("Config")
	leaves := map[*types.Var]bool{}
	collectSettings(settings.Type(), leaves)
	r.Expect(len(leaves), "file briefing settings")
	for _, pkg := range r.TypedPackages("internal") {
		for _, file := range pkg.Files {
			if file.Rel == "internal/filebriefing/config.go" {
				continue
			}
			writes := map[ast.Expr]bool{}
			ast.Inspect(file.Syntax(), func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.AssignStmt:
					if node.Tok == token.ASSIGN {
						for _, lhs := range node.Lhs {
							writes[ast.Unparen(lhs)] = true
						}
					}
				case *ast.SelectorExpr:
					if sel := pkg.Info.Selections[node]; sel != nil && sel.Kind() == types.FieldVal && !writes[node] {
						field, _ := sel.Obj().(*types.Var)
						if _, ok := leaves[field]; ok {
							leaves[field] = true
						}
					}
				}
				return true
			})
		}
	}
	var missing []*types.Var
	for field, read := range leaves {
		if !read {
			missing = append(missing, field)
		}
	}
	slices.SortFunc(missing, func(a, b *types.Var) int { return int(a.Pos() - b.Pos()) })
	for _, field := range missing {
		r.ReportAt(field.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: field.Name()}, "file briefing setting %s is defined but never read", field.Name())
	}
}

// Track declarations, since different branches can have the same field name.
func collectSettings(typ types.Type, leaves map[*types.Var]bool) {
	st, ok := typ.Underlying().(*types.Struct)
	if !ok {
		return
	}
	for i := range st.NumFields() {
		field := st.Field(i)
		if tag, _, _ := strings.Cut(reflect.StructTag(st.Tag(i)).Get("yaml"), ","); tag == "" || tag == "-" {
			continue
		}
		if _, nested := field.Type().Underlying().(*types.Struct); nested {
			collectSettings(field.Type(), leaves)
		} else {
			leaves[field] = false
		}
	}
}

// publishMethods take the topic as an argument: the event hub's Publish and
// the durable outbox's enqueues.
var publishMethods = []string{"Publish", "Enqueue", "EnqueueTx"}

// Every declared event topic is passed to a publish or enqueue call in
// production code.
func eventTopicsHavePublishSites(r *invariants.Run) {
	published := map[string]bool{}
	for _, pkg := range r.TypedPackages("internal") {
		for _, file := range pkg.Syntax() {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || !slices.Contains(publishMethods, sel.Sel.Name) {
					return true
				}
				// A topic passed as payload or to an unrelated variadic logger
				// is not a publication. Match the typed topic parameter.
				sig, ok := pkg.Info.TypeOf(call.Fun).(*types.Signature)
				if !ok {
					return true
				}
				for i, arg := range call.Args {
					if i >= sig.Params().Len() || !isEventTopic(sig.Params().At(i).Type()) {
						continue
					}
					if tv, ok := pkg.Info.Types[arg]; ok && tv.Value != nil && isEventTopic(tv.Type) {
						published[constant.StringVal(tv.Value)] = true
					}
				}
				return true
			})
		}
	}
	scope := r.TypedPackage("pkg/api").Types.Scope()
	count := 0
	for _, name := range scope.Names() {
		c, ok := scope.Lookup(name).(*types.Const)
		if !ok || !isEventTopic(c.Type()) {
			continue
		}
		count++
		topic := constant.StringVal(c.Val())
		if !published[topic] {
			r.ReportAt(c.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: topic}, "event topic %s has no publish or enqueue call in internal/", topic)
		}
	}
	r.Expect(count, "declared event topics")
}

func isEventTopic(typ types.Type) bool {
	named, ok := typ.(*types.Named)
	return ok && named.Obj().Name() == "EventTopic" && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "github.com/lycaon/lycaon/pkg/api"
}

var (
	scriptConfigPath = regexp.MustCompile(`config/(?:runtime|packs|scanners)/[A-Za-z0-9._/-]+`)
	goScannerAsset   = regexp.MustCompile(`"((?:[A-Za-z0-9._/-]*/)?(?:bundled-manifest|opengrep-gates|gates|runner|scan-hints|suppressions|rules-provenance|scanners)\.yaml)"`)
)

// Scanner engines and their assets live under config/runtime/scanners; packs
// carry scan guidance only, and every path a script or Go file names exists.
func scannerAssetsLiveWhereTheHostReadsThem(r *invariants.Run) {
	exists := func(rel string) bool { _, err := os.Stat(r.Path(rel)); return err == nil }
	for _, f := range r.Tree("lycaon/config/packs/painted-wolf", ".yaml") {
		if at := strings.Index(f.Text(), "requires_scanners:"); strings.HasSuffix(f.Rel, "extension.yaml") && at >= 0 {
			r.ReportInput(invariants.TextSite("lycaon/config/packs/painted-wolf/"+f.Rel, f.Text(), at, "requires_scanners"), invariants.ID{Call: "check", Finding: "violation", Key: "requires_scanners"}, "stock pack %s ships requires_scanners", f.Rel)
		}
	}
	for _, e := range r.Entries("lycaon/config/packs") {
		rel := strings.TrimPrefix(e.Rel, "lycaon/config/packs/")
		parts := strings.Split(rel, "/")
		switch {
		case e.Mode.IsDir() && strings.HasSuffix(rel, "/scanners/engines"):
			r.ReportInput(snib.InputSite{File: e.Rel, Key: rel}, invariants.ID{Call: "check", Finding: "violation", Key: rel}, "packs may not ship engines: %s", e.Rel)
		case !e.Mode.IsDir() && len(parts) == 3 && parts[2] == "scanners.yaml":
			r.ReportInput(snib.InputSite{File: e.Rel, Key: rel}, invariants.ID{Call: "check", Finding: "violation", Key: rel}, "packs may not ship a root scanners.yaml: %s", e.Rel)
		}
	}
	for _, rel := range []string{"scanners.yaml", "bundled-manifest.yaml", "opengrep-gates.yaml", "rules-provenance.yaml", "rules/lycaon", "rules/vendor"} {
		if !exists("lycaon/config/runtime/scanners/" + rel) {
			r.ReportInput(snib.InputSite{File: "lycaon/config/runtime/scanners/" + rel, Key: rel}, invariants.ID{Call: "check", Finding: "violation", Key: rel}, "stock scanner asset lycaon/config/runtime/scanners/%s is missing", rel)
		}
	}
	for _, script := range r.Glob("scripts/*.sh") {
		text := r.Text(script)
		for _, span := range scriptConfigPath.FindAllStringIndex(text, -1) {
			match := text[span[0]:span[1]]
			if rel := "lycaon/" + strings.TrimSuffix(match, "/"); !exists(rel) {
				r.ReportInput(invariants.TextSite(script, text, span[0], match), invariants.ID{Call: "check", Finding: "violation", Key: match}, "%s names %s, which does not exist", script, rel)
			}
		}
	}
	scanners := "lycaon/" + config.ConfigDirName + "/" + config.ScannersDir.String()
	for _, f := range r.GoFiles(invariants.AnyGo, "internal", "cmd", "pkg", "config", "test") {
		if strings.Contains(f.Rel, "/testdata/") || strings.Contains(f.Rel, "/rules/") {
			continue
		}
		text := string(f.Bytes())
		for _, m := range goScannerAsset.FindAllStringSubmatchIndex(text, -1) {
			ref := text[m[2]:m[3]]
			trimmed := ref
			if i := strings.Index(ref, "scanners/"); i >= 0 {
				trimmed = ref[i+len("scanners/"):]
			} else if strings.Contains(ref, "/") {
				continue
			}
			if !exists(scanners + "/" + trimmed) {
				r.ReportInput(invariants.TextSite("lycaon/"+f.Rel, text, m[2], ref), invariants.ID{Call: "check", Finding: "violation", Key: ref}, "%s names scanner asset %s, which is not under %s", f.Rel, ref, scanners)
			}
		}
	}
}

// Worker operations and coordinator waits must not reconstruct different facts.
func workerFactsHaveOneReader(r *invariants.Run) {
	facts := r.TypedPackage("internal/workerstate").Types.Scope().Lookup("Facts").Type()
	owned := 0
	for _, pkg := range r.TypedPackages("internal") {
		for _, file := range pkg.Files {
			ast.Inspect(file.Syntax(), func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || !types.Identical(pkg.Info.TypeOf(lit), facts) {
					return true
				}
				if fn := file.EnclosingFunc(lit.Pos()); file.Dir == "internal/session/workeroutcomes" && fn != nil && invariants.FuncName(fn) == "StateReader.Observe" {
					owned++
				} else {
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: file.Site(lit.Pos())}, "derive worker facts through workeroutcomes.StateReader.Observe")
				}
				return true
			})
		}
	}
	r.Expect(owned, "worker facts built by StateReader.Observe")
}

// Worker anchors sent through Nudge carry an unsettled job. A
// settled one wakes the session through its owed result.
func unsettledWorkerWakesReachWaits(r *invariants.Run) {
	catalog, err := anchorcatalog.Load(r.Path("lycaon/" + config.ConfigDirName + "/" + config.AnchorCatalog.String()))
	r.Must(err)
	nudges := r.TypedPackage("internal/coordinator/loopwake").Types.Scope().Lookup("Nudges")
	nudge, _, _ := types.LookupFieldOrMethod(nudges.Type(), true, nil, "Nudge")
	sent := 0
	for _, pkg := range r.TypedPackages("internal") {
		for _, file := range pkg.Files {
			ast.Inspect(file.Syntax(), func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
				if !ok || pkg.Info.Selections[sel] == nil || pkg.Info.Selections[sel].Obj() != nudge {
					return true
				}
				at := 2
				if pkg.Info.Selections[sel].Kind() == types.MethodExpr {
					at++
				}
				if len(call.Args) <= at {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: file.Site(call.Pos())}, "cannot identify the wake in a tuple")
					return true
				}
				wake := call.Args[at]
				value := pkg.Info.Types[wake].Value
				if value == nil || value.Kind() != constant.String {
					r.ReportAt(wake.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: file.Site(wake.Pos())}, "cannot check a dynamic wake against the anchor catalog")
					return true
				}
				id := constant.StringVal(value)
				if strings.HasPrefix(id, "worker.") {
					sent++
					effects := catalog.LoopWakes[id]
					if !effects[anchorcatalog.LoopWakeRunningWorker] || !effects[anchorcatalog.LoopWakeBreaksSleep] {
						r.ReportAt(wake.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: file.Site(wake.Pos())}, "%s must identify the unsettled job and wake a subscribed wait", id)
					}
				}
				return true
			})
		}
	}
	r.Expect(sent, "worker anchors sent before settlement")
}
