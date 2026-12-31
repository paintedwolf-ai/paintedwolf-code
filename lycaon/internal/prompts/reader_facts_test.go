package prompts_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionprofiles "github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func expectedReaderFactKeySet(t *testing.T, eff *extpacks.EffectiveCatalog) (topKeys map[string]bool, nestedKeys map[string]map[string]bool) {
	t.Helper()
	vocab, err := prompts.BuildReaderFactVocabulary(eff)
	testutil.FailErr(t, "BuildReaderFactVocabulary", err)

	topKeys = make(map[string]bool)
	nestedKeys = make(map[string]map[string]bool)

	for _, name := range prompts.DeclaredReaderFactScalarNames() {
		if parts := strings.Split(name, "."); len(parts) == 2 {
			topKeys[parts[0]] = true
			if nestedKeys[parts[0]] == nil {
				nestedKeys[parts[0]] = make(map[string]bool)
			}
			nestedKeys[parts[0]][parts[1]] = true
			continue
		}
		topKeys[name] = true
	}

	for _, fam := range prompts.ReaderFactFamilies() {
		if fam.Nested {
			topKeys[fam.Prefix] = true
			sub := make(map[string]bool)
			switch fam.Over {
			case "tools":
				maps.Copy(sub, vocab.Tools)
			case "receipt_tools":
				maps.Copy(sub, vocab.ReceiptTools)
			case "evidence_kinds":
				maps.Copy(sub, vocab.EvidenceKinds)
			case "command_programs":
				for _, program := range toolcontract.DeclaredCommandPrograms() {
					sub[program] = true
				}
			case "database_tables":
				for _, table := range recordrelations.QueryTables() {
					sub[table.Name] = true
				}
			}
			nestedKeys[fam.Prefix] = sub
			continue
		}
		switch fam.Over {
		case "tools":
			for tool := range vocab.Tools {
				topKeys[fam.Prefix+tool] = true
			}
		case "skills":
			for _, sk := range vocab.SkillKeys {
				topKeys[fam.Prefix+sk] = true
			}
		}
	}
	return topKeys, nestedKeys
}

func assertReaderFactsMatchDeclaredSet(t *testing.T, facts map[string]any, wantTop map[string]bool, wantNested map[string]map[string]bool) {
	t.Helper()
	gotTop := make(map[string]bool, len(facts))
	for k := range facts {
		gotTop[k] = true
	}
	if !reflect.DeepEqual(gotTop, wantTop) {
		var missing, extra []string
		for k := range wantTop {
			if !gotTop[k] {
				missing = append(missing, k)
			}
		}
		for k := range gotTop {
			if !wantTop[k] {
				extra = append(extra, k)
			}
		}
		sort.Strings(missing)
		sort.Strings(extra)
		t.Fatalf("Reader.Facts() top-level key mismatch: missing=%v extra=%v", missing, extra)
	}
	for prefix, wantSub := range wantNested {
		gotSub := make(map[string]bool)
		switch m := facts[prefix].(type) {
		case map[string]bool:
			for k := range m {
				gotSub[k] = true
			}
		case map[string]string:
			for k := range m {
				gotSub[k] = true
			}
		case map[string]any:
			for k := range m {
				gotSub[k] = true
			}
		default:
			t.Fatalf("Reader.Facts()[%q] has unexpected type %T", prefix, facts[prefix])
		}
		if !reflect.DeepEqual(gotSub, wantSub) {
			t.Fatalf("Reader.Facts()[%q] keys = %v, want %v", prefix, gotSub, wantSub)
		}
	}
}

func TestReaderFactsKeysMatchDeclaredCatalogAcrossStateSet(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "CatalogForConsumers", err)
	wantTop, wantNested := expectedReaderFactKeySet(t, eff)

	surfaces, err := surfacecatalog.Load()
	testutil.FailErr(t, "load surfaces", err)
	shipped, err := sandbox.LoadToolProfilesWithCatalog(eff)
	testutil.FailErr(t, "load tool profiles", err)
	agents, err := agentdef.LoadEffectiveWithCatalog(eff)
	testutil.FailErr(t, "load agents", err)
	postures, err := sessionprofiles.LoadPostureRegistry()
	testutil.FailErr(t, "load postures", err)

	for _, id := range api.AllSessionPostureValues() {
		posture, err := postures.Get(id)
		testutil.FailErr(t, "read posture", err)
		profiles := slices.Clone(shipped)
		for i := range profiles {
			profiles[i].CommandEffects &= posture.CommandEffects
		}
		for _, rootCount := range []int{0, 1, 2} {
			for _, surfaceID := range surfaces.SurfaceIDs() {
				plan, err := prompts.CompileSurfacePlan(surfaceID, rootCount)
				testutil.FailErr(t, "compile plan", err)
				reader, err := prompts.NewReader(prompts.HostFacts{
					Profiles:  profiles,
					RootCount: rootCount,
					WebSearch: rootCount%2 == 1,
				}, prompts.TurnProjection{
					ProfileID: prompts.CoordinatorProfileID,
					SurfaceID: surfaceID,
					Plan:      plan,
					Offered:   (plan).ImmediateNames(),
				})
				testutil.FailErr(t, "new coordinator reader", err)
				reader = reader.WithVision(rootCount > 0)
				assertReaderFactsMatchDeclaredSet(t, reader.Facts(), wantTop, wantNested)
			}
			for _, agent := range agents {
				if agent.ID == prompts.CoordinatorProfileID {
					continue
				}
				reader, err := prompts.NewReader(prompts.HostFacts{
					Profiles:  profiles,
					RootCount: rootCount,
					HasGit:    rootCount > 0,
					WebSearch: true,
				}, prompts.TurnProjection{
					ProfileID: agent.ToolProfile,
					Declared:  true,
				})
				testutil.FailErr(t, "new worker reader", err)
				assertReaderFactsMatchDeclaredSet(t, reader.Facts(), wantTop, wantNested)
			}
		}
	}
}

func TestShippedPacksLoadWithCleanTemplateVocabulary(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "CatalogForConsumers", err)
	notes, err := prompts.CheckTemplateVocabulary(eff)
	testutil.FailErr(t, "CheckTemplateVocabulary", err)
	if len(notes) != 0 {
		t.Fatalf("shipped packs produced vocabulary notes: %v", notes)
	}
}

func TestUndeclaredReservedReaderFactFailsStockAndNotesThirdPartyAndOverlays(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "CatalogForConsumers", err)

	stockClone := *eff
	stockClone.Loaded = maps.Clone(eff.Loaded)
	extpackstest.AddMarkdown(&stockClone, "painted-wolf/platform", "shared/partials/synthetic-stock-typo.md", "{% if profile_has_nonexistent_typo_tool %}bad{% endif %}")
	if _, err := prompts.CheckTemplateVocabulary(&stockClone); err == nil {
		t.Fatal("CheckTemplateVocabulary accepted undeclared reader fact in stock unit")
	}

	thirdPartyClone := *eff
	thirdPartyClone.Loaded = maps.Clone(eff.Loaded)
	extpackstest.AddMarkdown(&thirdPartyClone, "acme/custom-pack", "shared/partials/synthetic-third-party-typo.md", "{% if profile_has_nonexistent_typo_tool %}note{% endif %}")
	notes, err := prompts.CheckTemplateVocabulary(&thirdPartyClone)
	testutil.FailErr(t, "CheckTemplateVocabulary third-party", err)
	if len(notes) != 1 || !strings.Contains(notes[0], "profile_has_nonexistent_typo_tool") {
		t.Fatalf("third-party notes = %v, want 1 note naming profile_has_nonexistent_typo_tool", notes)
	}

	overlayDir := t.TempDir()
	partialsDir := filepath.Join(overlayDir, "partials")
	testutil.FailErr(t, "mkdir partials", os.MkdirAll(partialsDir, 0o755))
	testutil.FailErr(t, "write override", os.WriteFile(
		filepath.Join(partialsDir, "custom.md"),
		[]byte("{{ visual_show_nonexistent_flag }}"),
		0o600,
	))
	overlayNotes, err := prompts.CheckOverlayTemplates(eff, overlayDir)
	testutil.FailErr(t, "CheckOverlayTemplates", err)
	if len(overlayNotes) != 1 || !strings.Contains(overlayNotes[0], "visual_show_nonexistent_flag") {
		t.Fatalf("overlay notes = %v, want 1 note naming visual_show_nonexistent_flag", overlayNotes)
	}
}

func TestEveryDeclaredReaderFactScalarIsReadByAtLeastOneShippedTemplate(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "CatalogForConsumers", err)

	index, err := prompts.IndexReaderFactConsumers(eff)
	testutil.FailErr(t, "index stock Reader facts", err)

	var unused []string
	for _, name := range prompts.DeclaredReaderFactScalarNames() {
		if len(index.ConsumersForScalar(name)) == 0 {
			unused = append(unused, name)
		}
	}
	if len(unused) > 0 {
		t.Fatalf("declared scalar reader facts unread by any shipped template or skill: %v", unused)
	}
}

func evalStringConstExpr(expr ast.Expr, consts map[string]string) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		v, err := strconv.Unquote(e.Value)
		if err != nil {
			return "", false
		}
		return v, true
	case *ast.Ident:
		v, ok := consts[e.Name]
		return v, ok
	case *ast.ParenExpr:
		return evalStringConstExpr(e.X, consts)
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		left, okL := evalStringConstExpr(e.X, consts)
		right, okR := evalStringConstExpr(e.Y, consts)
		if !okL || !okR {
			return "", false
		}
		return left + right, true
	default:
		return "", false
	}
}

func collectStringConsts(decls []ast.Decl, into map[string]string) {
	for _, decl := range decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				if val, ok := evalStringConstExpr(vs.Values[i], into); ok {
					into[name.Name] = val
				}
			}
		}
	}
}

func findDeclaredReaderFactAssignments(fset *token.FileSet, rel string, file *ast.File, pkgConsts map[string]string) []string {
	consts := maps.Clone(pkgConsts)
	if consts == nil {
		consts = make(map[string]string)
	}
	// Also gather local string constants declared inside functions.
	ast.Inspect(file, func(n ast.Node) bool {
		gen, ok := n.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			return true
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				if val, ok := evalStringConstExpr(vs.Values[i], consts); ok {
					consts[name.Name] = val
				}
			}
		}
		return true
	})

	var violations []string
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				idx, ok := lhs.(*ast.IndexExpr)
				if !ok {
					continue
				}
				key, ok := evalStringConstExpr(idx.Index, consts)
				if !ok {
					continue
				}
				if prompts.IsDeclaredOrReservedReaderFact(key) {
					pos := fset.Position(idx.Index.Pos())
					violations = append(violations, fmt.Sprintf("%s:%d assigns reader fact %q", rel, pos.Line, key))
				}
			}
		case *ast.CompositeLit:
			_, isMapType := node.Type.(*ast.MapType)
			isNonMapTyped := node.Type != nil && !isMapType
			for _, elt := range node.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				// Typed non-map literals (e.g. structs) use field identifiers as keys, not map keys.
				if isNonMapTyped {
					continue
				}
				key, ok := evalStringConstExpr(kv.Key, consts)
				if !ok {
					continue
				}
				if prompts.IsDeclaredOrReservedReaderFact(key) {
					pos := fset.Position(kv.Key.Pos())
					violations = append(violations, fmt.Sprintf("%s:%d composite literal assigns reader fact %q", rel, pos.Line, key))
				}
			}
		}
		return true
	})
	return violations
}

func TestNoDeclaredReaderFactAssignedOutsideReaderAndGeneratedFile(t *testing.T) {
	root := configlayout.FindModuleRoot()
	fset := token.NewFileSet()
	var violations []string

	type parsedFile struct {
		rel  string
		file *ast.File
	}
	pkgFiles := make(map[string][]parsedFile)

	for _, dir := range []string{"internal", "cmd"} {
		walkRoot := filepath.Join(root, dir)
		err := filepath.Walk(walkRoot, func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil || info.IsDir() {
				return walkErr
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			pkgDir := filepath.Dir(path)
			pkgFiles[pkgDir] = append(pkgFiles[pkgDir], parsedFile{rel: rel, file: file})
			return nil
		})
		testutil.FailErr(t, "walk "+dir, err)
	}

	dirs := make([]string, 0, len(pkgFiles))
	for d := range pkgFiles {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)

	for _, pkgDir := range dirs {
		files := pkgFiles[pkgDir]
		pkgConsts := make(map[string]string)
		for _, pf := range files {
			collectStringConsts(pf.file.Decls, pkgConsts)
		}
		for _, pf := range files {
			if pf.rel == "internal/prompts/reader_facts.generated.go" ||
				strings.HasPrefix(pf.rel, "internal/oar/") ||
				pf.rel == "internal/commandsurface/reject_vars.go" ||
				// States the refused worker's profile, not the reader's.
				pf.rel == "internal/session/workeradmission/ask_mode.go" {
				continue
			}
			violations = append(violations, findDeclaredReaderFactAssignments(fset, pf.rel, pf.file, pkgConsts)...)
		}
	}
	if len(violations) > 0 {
		t.Fatalf("reader facts assigned outside reader.go / reader_facts.generated.go:\n%s", strings.Join(violations, "\n"))
	}
}

func TestFindDeclaredReaderFactAssignmentsCatchesLiteralsAndConstants(t *testing.T) {
	const src = `package sample

const pkgFactKey = "profile_has_command"

type benignStruct struct {
	pkgFactKey string
}

func f(vars map[string]any) {
	const localFactKey = "surface_id"
	vars["root_count"] = 1
	vars[pkgFactKey] = true
	vars[localFactKey] = "implement_investigate"
	vars["profile_"+"has_read"] = true
	_ = map[string]any{
		pkgFactKey:    true,
		"project_dir": "/tmp/repo",
	}
	_ = benignStruct{pkgFactKey: "ok"}
	vars["project_dir"] = "/tmp/repo"
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", src, 0)
	testutil.FailErr(t, "ParseFile", err)
	pkgConsts := make(map[string]string)
	collectStringConsts(file.Decls, pkgConsts)

	got := findDeclaredReaderFactAssignments(fset, "sample.go", file, pkgConsts)
	if len(got) != 5 {
		t.Fatalf("got %d violations (%v), want 5 (literal, pkg const, local const, const concat, map composite const)", len(got), got)
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{
		`assigns reader fact "root_count"`,
		`assigns reader fact "profile_has_command"`,
		`assigns reader fact "surface_id"`,
		`assigns reader fact "profile_has_read"`,
		`composite literal assigns reader fact "profile_has_command"`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing violation %q in:\n%s", want, joined)
		}
	}
}

func TestCheckTemplateVocabularyRejectsCapabilitySetDerivations(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "CatalogForConsumers", err)

	withUnit := func(src string) *extpacks.EffectiveCatalog {
		clone := *eff
		clone.Revision = ""
		clone.Loaded = maps.Clone(eff.Loaded)
		extpackstest.AddMarkdown(&clone, "painted-wolf/platform", "shared/partials/synthetic-set-check.md", src)
		return &clone
	}

	rejected := []struct {
		name string
		src  string
	}{
		{
			name: "boolean and over reader facts",
			src:  `{% set local_verify = profile_has_command and profile_command_external_exec != false %}{% if local_verify %}run{% endif %}`,
		},
		{
			name: "boolean or over skill facts",
			src:  `{% set any_visual_skill = agent_has_skill_mock_before_build or agent_has_skill_verify_visual_change %}{% if any_visual_skill %}ok{% endif %}`,
		},
		{
			name: "boolean negation of reader fact",
			src:  `{% set read_only_branch = not on_worker_branch %}{% if read_only_branch %}ok{% endif %}`,
		},
		{
			name: "equality comparison on reader fact",
			src:  `{% set ask_turn = session_mode == "ask" %}{% if ask_turn %}ask{% endif %}`,
		},
		{
			name: "direct alias of boolean reader fact",
			src:  `{% set git_here = has_git %}{% if git_here %}git{% endif %}`,
		},
		{
			name: "two-hop transitive alias of boolean reader fact",
			src:  `{% set step1 = profile_has_command %}{% set step2 = step1 %}{% if step2 %}cmd{% endif %}`,
		},
		{
			name: "reserved can_ prefix on set target",
			src:  `{% set can_custom_thing = "yes" %}{{ can_custom_thing }}`,
		},
		{
			name: "reserved has_ prefix on set target",
			src:  `{% set has_custom_thing = "yes" %}{{ has_custom_thing }}`,
		},
		{
			name: "declared reader fact name on set target",
			src:  `{% set surface_card_label = "override" %}{{ surface_card_label }}`,
		},
	}
	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if _, err := prompts.CheckTemplateVocabulary(withUnit(tc.src)); err == nil {
				t.Fatalf("expected CheckTemplateVocabulary to reject %q", tc.src)
			}
		})
	}

	allowed := []struct {
		name string
		src  string
	}{
		{
			name: "string display label alias",
			src:  `{% set card_label = surface_card_label %}{{ card_label }}`,
		},
		{
			name: "string cadence alias",
			src:  `{% set cadence = visual_review_cadence %}{{ cadence }}`,
		},
		{
			name: "literal string finish note",
			src:  `{% set finish_note = "complete_leg" %}{{ finish_note }}`,
		},
	}
	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			notes, err := prompts.CheckTemplateVocabulary(withUnit(tc.src))
			testutil.FailErr(t, "CheckTemplateVocabulary", err)
			if len(notes) > 0 {
				t.Fatalf("unexpected vocabulary notes: %v", notes)
			}
		})
	}
}

// A stock Markdown unit under every reader-template kind root has its
// reader-fact references checked.
func TestEveryReaderTemplateRootChecksStockUnits(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "CatalogForConsumers", err)
	checked := 0
	for _, root := range extpacks.UnitKindRoots() {
		if !extpacks.IsReaderTemplateUnit(root + "/probe") {
			continue
		}
		checked++
		t.Run(root, func(t *testing.T) {
			clone := *eff
			clone.Loaded = maps.Clone(eff.Loaded)
			id := root + "/synthetic/stock-typo"
			extpackstest.AddMarkdown(&clone, "painted-wolf/platform", id, "{% if profile_has_nonexistent_typo_tool %}bad{% endif %}")
			if _, err := prompts.CheckTemplateVocabulary(&clone); err == nil {
				t.Fatalf("%s: undeclared reader fact accepted", id)
			}
		})
	}
	if checked == 0 {
		t.Fatal("expected at least one reader-template kind root")
	}
}

func TestReaderFactToolDependenciesCaptureActualContributors(t *testing.T) {
	shipped, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)

	makeReader := func(t *testing.T, offered, denyTools []string) prompts.Reader {
		t.Helper()
		profiles := slices.Clone(shipped)
		for i := range profiles {
			if profiles[i].ID == prompts.CoordinatorProfileID {
				profiles[i].DenyTools = append(slices.Clone(profiles[i].DenyTools), denyTools...)
			}
		}
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  profiles,
			RootCount: 1,
			WebSearch: true,
		}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			Plan:      toolsurface.Compile(offered, nil),
			Offered:   offered,
		})
		testutil.FailErr(t, "new reader", err)
		return reader
	}

	t.Run("survey_repo with denied repo-map policy identity attributes only survey_repo", func(t *testing.T) {
		// repo-map's policy identity in toolcontract/command_reach.go is its
		// linked tool "survey_repo"; denying it excludes the command form while
		// preserving direct survey_repo tool availability when offered.
		reader := makeReader(t, []string{"command", "survey_repo"}, []string{"survey_repo"})
		if reader.CanReachProgram("repo-map") {
			t.Fatal("expected repo-map to be unreachable when survey_repo policy identity is denied")
		}
		if got, _ := reader.Facts()["profile_has_survey_repo"].(bool); !got {
			t.Fatal("profile_has_survey_repo = false, want true")
		}
		got := reader.FactToolDependencies()["profile_has_survey_repo"]
		want := []string{"survey_repo"}
		if !slices.Equal(got, want) {
			t.Fatalf("profile_has_survey_repo contributors = %v, want %v", got, want)
		}
	})

	t.Run("command without survey_repo excludes gated repo-map form", func(t *testing.T) {
		reader := makeReader(t, []string{"command"}, nil)
		if reader.CanReachProgram("repo-map") {
			t.Fatal("expected repo-map to be unreachable without its gating survey_repo tool")
		}
		if got, _ := reader.Facts()["profile_has_survey_repo"].(bool); got {
			t.Fatal("profile_has_survey_repo = true, want false")
		}
		if deps := reader.FactToolDependencies()["profile_has_survey_repo"]; len(deps) != 0 {
			t.Fatalf("profile_has_survey_repo contributors = %v, want empty", deps)
		}
	})

	t.Run("survey_repo with reachable repo-map attributes both contributors", func(t *testing.T) {
		reader := makeReader(t, []string{"command", "survey_repo"}, nil)
		if !reader.CanReachProgram("repo-map") {
			t.Fatal("expected repo-map to be reachable when command and survey_repo are offered")
		}
		if got, _ := reader.Facts()["profile_has_survey_repo"].(bool); !got {
			t.Fatal("profile_has_survey_repo = false, want true")
		}
		got := reader.FactToolDependencies()["profile_has_survey_repo"]
		want := []string{"command", "survey_repo"}
		if !slices.Equal(got, want) {
			t.Fatalf("profile_has_survey_repo contributors = %v, want %v", got, want)
		}
	})

	t.Run("summarize with unreachable command program attributes only summarize", func(t *testing.T) {
		reader := makeReader(t, []string{"command", "summarize"}, []string{"summarize"})
		if reader.CanReachProgram("summarize") {
			t.Fatal("expected summarize command program to be unreachable when denied")
		}
		if got, _ := reader.Facts()["profile_has_summarize"].(bool); !got {
			t.Fatal("profile_has_summarize = false, want true")
		}
		got := reader.FactToolDependencies()["profile_has_summarize"]
		want := []string{"summarize"}
		if !slices.Equal(got, want) {
			t.Fatalf("profile_has_summarize contributors = %v, want %v", got, want)
		}
	})

	t.Run("page controls attribute actual page family members and exclude launcher page_open", func(t *testing.T) {
		withFamily := makeReader(t, []string{"page_open", "page_snapshot", "page_custom_nonfamily"}, nil)
		if got, _ := withFamily.Facts()["profile_has_page_controls"].(bool); !got {
			t.Fatal("profile_has_page_controls = false, want true when page_snapshot is offered")
		}
		got := withFamily.FactToolDependencies()["profile_has_page_controls"]
		want := []string{"page_snapshot"}
		if !slices.Equal(got, want) {
			t.Fatalf("profile_has_page_controls contributors = %v, want %v", got, want)
		}

		launcherAndPrefixOnly := makeReader(t, []string{"page_open", "page_custom_nonfamily"}, nil)
		if got, _ := launcherAndPrefixOnly.Facts()["profile_has_page_controls"].(bool); got {
			t.Fatal("profile_has_page_controls = true, want false when only page_open launcher and non-family page_* tool are offered")
		}
		if deps := launcherAndPrefixOnly.FactToolDependencies()["profile_has_page_controls"]; len(deps) != 0 {
			t.Fatalf("profile_has_page_controls contributors = %v, want empty", deps)
		}
	})
}
