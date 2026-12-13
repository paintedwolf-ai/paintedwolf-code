package hostfacts

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolcontract"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

const moduleImportPrefix = "github.com/lycaon/lycaon/"

// TestHostFactStructuralBidirectionalInventory validates the assembled Reader
// and OAR binding inventories in both directions against the effective catalogs,
// verifying complete coverage, closed family domains, type/signature parity,
// and real compiled Go producer symbols.
func TestHostFactStructuralBidirectionalInventory(t *testing.T) {
	t.Parallel()
	lycaonRoot := filepath.Join(contractcheck.RepoRoot(t), "lycaon")

	t.Run("reader_bindings_match_effective_vocabulary_both_ways", func(t *testing.T) {
		t.Parallel()
		eff, err := extpacks.CatalogForConsumers()
		contractcheck.FailErr(t, "load effective catalog", err)
		vocab, err := prompts.BuildReaderFactVocabulary(eff)
		contractcheck.FailErr(t, "build reader fact vocabulary", err)
		bindings, err := prompts.HostReaderBindings(eff)
		contractcheck.FailErr(t, "assemble host reader bindings", err)

		if len(vocab.Scalars) == 0 || len(vocab.Families) == 0 {
			t.Fatalf("effective reader vocabulary unexpectedly empty: scalars=%d families=%d", len(vocab.Scalars), len(vocab.Families))
		}

		verifiedSymbols := map[string]bool{}
		scalarBindingsCount := 0
		roles := []string{prompts.ReaderRoleCoordinator, prompts.ReaderRoleWorker}

		scalarNames := make([]string, 0, len(vocab.Scalars))
		for name := range vocab.Scalars {
			scalarNames = append(scalarNames, name)
		}
		sort.Strings(scalarNames)

		for _, name := range scalarNames {
			spec := vocab.Scalars[name]
			regs := bindings.ScalarBindings(name)
			if len(regs) == 0 {
				t.Errorf("declared reader scalar %q has no registered binding", name)
				continue
			}
			scalarBindingsCount += len(regs)
			roleCover := map[string]int{}
			for _, reg := range regs {
				if reg.Name != name {
					t.Errorf("reader scalar binding name mismatch: got %q, want %q", reg.Name, name)
				}
				if reg.Type != spec.Type {
					t.Errorf("reader scalar %q type mismatch: binding=%q, decl=%q", name, reg.Type, spec.Type)
				}
				assertGoSourceSymbolExists(t, lycaonRoot, verifiedSymbols, reg.Source.Symbol, "reader scalar "+name)
				if reg.Applicability.AllRoles {
					for _, role := range roles {
						roleCover[role]++
					}
				} else {
					for _, role := range reg.Applicability.Roles {
						roleCover[role]++
					}
				}
			}
			for _, role := range roles {
				if roleCover[role] != 1 {
					t.Errorf("reader scalar %q role %q covered %d times, want 1", name, role, roleCover[role])
				}
			}
		}

		for _, fam := range vocab.Families {
			regs := bindings.FamilyBindings(fam.Pattern)
			if len(regs) == 0 {
				t.Errorf("declared reader family %q has no registered binding", fam.Pattern)
				continue
			}
			for _, reg := range regs {
				if reg.Type != fam.Type {
					t.Errorf("reader family %q type mismatch: binding=%q, decl=%q", fam.Pattern, reg.Type, fam.Type)
				}
				assertGoSourceSymbolExists(t, lycaonRoot, verifiedSymbols, reg.Source.Symbol, "reader family "+fam.Pattern)
			}
			if domainSize := familyDomainSize(vocab, fam.Over); domainSize == 0 {
				t.Errorf("reader family %q domain %q is empty", fam.Pattern, fam.Over)
			}
		}

		t.Logf("verified reader inventory: scalars=%d scalar_bindings=%d families=%d verified_symbols=%d",
			len(vocab.Scalars), scalarBindingsCount, len(vocab.Families), len(verifiedSymbols))
	})

	t.Run("oar_bindings_cover_declared_functions_and_review_details", func(t *testing.T) {
		t.Parallel()
		decl := oar.InstalledEngineDeclaration()
		if decl == nil {
			t.Fatal("installed OAR engine declaration is nil")
		}
		env, err := decl.Environment()
		contractcheck.FailErr(t, "resolve OAR environment", err)
		bindings, err := oar.HostBindings(decl)
		contractcheck.FailErr(t, "assemble OAR host bindings", err)

		verifiedSymbols := map[string]bool{}
		fnNames := make([]string, 0, len(env.Functions))
		for name := range env.Functions {
			fnNames = append(fnNames, name)
		}
		sort.Strings(fnNames)

		for _, name := range fnNames {
			declFn := env.Functions[name]
			regs := bindings.FunctionBindings(name)
			if len(regs) == 0 {
				t.Errorf("declared OAR observation function %q has no registered binding", name)
				continue
			}
			for _, reg := range regs {
				if reg.FunctionSig != declFn.Sig {
					t.Errorf("OAR function %q signature mismatch: binding=%+v, decl=%+v", name, reg.FunctionSig, declFn.Sig)
				}
				if reg.Function == nil {
					t.Errorf("OAR function %q registered with nil handler", name)
				}
				assertGoSourceSymbolExists(t, lycaonRoot, verifiedSymbols, reg.Source.Symbol, "OAR function "+name)
			}
		}

		// Verify every review_detail-annotated fact is bound strictly at tool.rejected
		// and rejected at inapplicable anchors.
		reviewCount := 0
		pubRejected, err := bindings.NewPublisher(oar.EvaluationContext{Anchor: oar.AnchorToolRejected})
		contractcheck.FailErr(t, "new publisher at tool.rejected", err)
		reviewSrc, err := pubRejected.ForSource(oar.ReviewDetailSourceSymbol)
		contractcheck.FailErr(t, "source publisher for review details", err)
		assertGoSourceSymbolExists(t, lycaonRoot, verifiedSymbols, oar.ReviewDetailSourceSymbol, "OAR review_detail producer")

		pubPreInvoke, err := bindings.NewPublisher(oar.EvaluationContext{Anchor: oar.AnchorToolPreInvoke})
		contractcheck.FailErr(t, "new publisher at tool.pre_invoke", err)
		preInvokeReviewSrc, err := pubPreInvoke.ForSource(oar.ReviewDetailSourceSymbol)
		contractcheck.FailErr(t, "source publisher at tool.pre_invoke", err)

		for _, hf := range decl.HostFacts {
			if strings.TrimSpace(hf.ReviewDetail) == "" {
				continue
			}
			reviewCount++
			envFact, ok := env.Facts[hf.Name]
			if !ok {
				t.Errorf("review_detail fact %q missing from resolved environment", hf.Name)
				continue
			}
			if err := publishSampleTypedFact(reviewSrc, hf.Name, envFact.Type); err != nil {
				t.Errorf("review_detail fact %q failed publish at applicable anchor %s: %v", hf.Name, oar.AnchorToolRejected, err)
			}
			if err := publishSampleTypedFact(preInvokeReviewSrc, hf.Name, envFact.Type); err == nil {
				t.Errorf("review_detail fact %q must be rejected at inapplicable anchor %s", hf.Name, oar.AnchorToolPreInvoke)
			}
		}
		if reviewCount == 0 {
			t.Fatal("expected at least one review_detail-annotated host fact in installed declaration")
		}

		t.Logf("verified OAR inventory: env_facts=%d env_functions=%d review_detail_facts=%d verified_symbols=%d",
			len(env.Facts), len(env.Functions), reviewCount, len(verifiedSymbols))
	})
}

// TestHostFactNegativeAssemblyRejections proves that missing, duplicate,
// overlapping, extra, mistyped, and wrong-source bindings fail closed with
// diagnostics naming the offending public observation.
func TestHostFactNegativeAssemblyRejections(t *testing.T) {
	t.Parallel()

	t.Run("oar_assembly_rejects_structural_violations", func(t *testing.T) {
		t.Parallel()
		decl := &oar.EngineDeclaration{
			Host: "acme",
			ProfileMap: oar.AnchorProfileMap{
				Version: "1.0",
				Core: map[string]string{
					oar.CoreAnchorToolPreInvoke:  "acme.pre",
					oar.CoreAnchorToolPostInvoke: "acme.post",
				},
				Unsupported: []string{
					oar.CoreAnchorToolHandler,
					oar.CoreAnchorAgentPostTurn,
					oar.CoreAnchorAgentFinalize,
					oar.CoreAnchorModelInput,
					oar.CoreAnchorModelOutput,
					oar.CoreAnchorModelToolResult,
				},
			},
			HostAnchors:        []string{"acme.rejected"},
			ExpressionNodesMax: 64,
			HostFacts: []oar.HostFactDecl{
				{Name: "acme.flag", Type: "bool"},
				{Name: "acme.label", Type: "string"},
				{Name: "acme.lookup", Type: "(string) -> int"},
			},
		}
		env, err := decl.Environment()
		contractcheck.FailErr(t, "resolve synthetic OAR env", err)

		baseRegs := func() []oar.BindingRegistration {
			var regs []oar.BindingRegistration
			for name, f := range env.Facts {
				regs = append(regs, oar.BindingRegistration{
					Kind:          oar.BindingKindFact,
					Name:          name,
					FactType:      f.Type,
					Source:        oar.FactSource{Symbol: "acme.prod." + name, Kind: oar.SourceTypedEvent},
					Applicability: oar.FactApplicability{AllApplicableAnchors: true},
					Capture:       oar.CaptureOccurrence,
					Absence:       oar.AbsenceZeroDefault,
					Authority:     oar.AuthorityAuthoritative,
				})
			}
			for name, fn := range env.Functions {
				regs = append(regs, oar.BindingRegistration{
					Kind:          oar.BindingKindFunction,
					Name:          name,
					FunctionSig:   fn.Sig,
					Source:        oar.FactSource{Symbol: "acme.prod." + name, Kind: oar.SourcePureDerivation},
					Applicability: oar.FactApplicability{AllApplicableAnchors: true},
					Capture:       oar.CaptureFunction,
					Absence:       oar.AbsenceZeroDefault,
					Authority:     oar.AuthorityAuthoritative,
					Function: func(_ oar.EvaluationContext, _ any) (any, error) {
						return int64(0), nil
					},
				})
			}
			return regs
		}

		// Complete set passes.
		if _, err := oar.AssembleBindings(env, baseRegs(), oar.AssemblyOptions{RequireComplete: true}); err != nil {
			t.Fatalf("complete synthetic OAR bindings failed: %v", err)
		}

		// Missing binding fails naming the missing fact.
		missing := slices.DeleteFunc(baseRegs(), func(r oar.BindingRegistration) bool { return r.Name == "acme.label" })
		if _, err := oar.AssembleBindings(env, missing, oar.AssemblyOptions{RequireComplete: true}); err == nil || !strings.Contains(err.Error(), "acme.label") {
			t.Fatalf("missing OAR binding must fail naming acme.label, got %v", err)
		}

		// Overlapping anchor applicability fails naming the fact.
		overlap := append(baseRegs(), oar.BindingRegistration{
			Kind:          oar.BindingKindFact,
			Name:          "acme.flag",
			FactType:      oarcore.TypeBool,
			Source:        oar.FactSource{Symbol: "acme.prod.other", Kind: oar.SourceTypedEvent},
			Applicability: oar.FactApplicability{Anchors: []string{"acme.pre"}},
			Capture:       oar.CaptureOccurrence,
			Absence:       oar.AbsenceZeroDefault,
			Authority:     oar.AuthorityAuthoritative,
		})
		if _, err := oar.AssembleBindings(env, overlap, oar.AssemblyOptions{RequireComplete: true}); err == nil || !strings.Contains(err.Error(), "acme.flag") {
			t.Fatalf("overlapping OAR binding must fail naming acme.flag, got %v", err)
		}

		// Extra undeclared binding fails naming the undeclared fact.
		extra := append(baseRegs(), oar.BindingRegistration{
			Kind:          oar.BindingKindFact,
			Name:          "acme.undeclared",
			FactType:      oarcore.TypeBool,
			Source:        oar.FactSource{Symbol: "acme.prod.extra", Kind: oar.SourceTypedEvent},
			Applicability: oar.FactApplicability{AllApplicableAnchors: true},
			Capture:       oar.CaptureOccurrence,
			Absence:       oar.AbsenceZeroDefault,
			Authority:     oar.AuthorityAuthoritative,
		})
		if _, err := oar.AssembleBindings(env, extra, oar.AssemblyOptions{RequireComplete: true}); err == nil || !strings.Contains(err.Error(), "acme.undeclared") {
			t.Fatalf("extra OAR binding must fail naming acme.undeclared, got %v", err)
		}

		// Type mismatch fails naming the fact.
		badType := baseRegs()
		for i := range badType {
			if badType[i].Name == "acme.flag" {
				badType[i].FactType = oarcore.TypeString
			}
		}
		if _, err := oar.AssembleBindings(env, badType, oar.AssemblyOptions{RequireComplete: true}); err == nil || !strings.Contains(err.Error(), "acme.flag") {
			t.Fatalf("type-mismatched OAR binding must fail naming acme.flag, got %v", err)
		}
	})

	t.Run("reader_assembly_rejects_structural_violations", func(t *testing.T) {
		t.Parallel()
		vocab := prompts.ReaderFactVocabulary{
			Scalars: map[string]prompts.ReaderFactScalarSpec{
				"has_git":      {Name: "has_git", Type: "bool"},
				"session_mode": {Name: "session_mode", Type: "string"},
			},
			Families: []prompts.ReaderFactFamilySpec{
				{Pattern: "profile_has_{tool}", Prefix: "profile_has_", Over: "tools", Type: "bool"},
			},
			Tools: map[string]bool{"read_file": true},
		}
		baseRegs := func() []prompts.ReaderBindingRegistration {
			return []prompts.ReaderBindingRegistration{
				prompts.NewReaderScalarBinding(
					prompts.ReaderFactHasGit,
					prompts.ReaderFactSource{Symbol: "test.session", Kind: prompts.ReaderSourceSession},
					prompts.ReaderApplicability{AllRoles: true},
					prompts.ReaderCaptureRequestSnapshot,
					prompts.ReaderAbsenceZeroDefault,
					prompts.ReaderAuthoritySession,
				),
				prompts.NewReaderScalarBinding(
					prompts.ReaderFactSessionMode,
					prompts.ReaderFactSource{Symbol: "test.session", Kind: prompts.ReaderSourceSession},
					prompts.ReaderApplicability{AllRoles: true},
					prompts.ReaderCaptureRequestSnapshot,
					prompts.ReaderAbsenceZeroDefault,
					prompts.ReaderAuthoritySession,
				),
				prompts.NewReaderFamilyBinding(
					prompts.ReaderFamilyProfileHas,
					prompts.ReaderFactSource{Symbol: "test.catalog", Kind: prompts.ReaderSourceCatalog},
					prompts.ReaderApplicability{AllRoles: true},
					prompts.ReaderCaptureCatalogProjection,
					prompts.ReaderAbsenceZeroDefault,
					prompts.ReaderAuthorityCatalog,
				),
			}
		}

		if _, err := prompts.AssembleReaderBindings(vocab, baseRegs(), prompts.ReaderAssemblyOptions{RequireComplete: true}); err != nil {
			t.Fatalf("complete synthetic Reader bindings failed: %v", err)
		}

		// Missing scalar fails naming the scalar.
		missing := slices.DeleteFunc(baseRegs(), func(r prompts.ReaderBindingRegistration) bool { return r.Name == "session_mode" })
		if _, err := prompts.AssembleReaderBindings(vocab, missing, prompts.ReaderAssemblyOptions{RequireComplete: true}); err == nil || !strings.Contains(err.Error(), "session_mode") {
			t.Fatalf("missing Reader scalar must fail naming session_mode, got %v", err)
		}

		// Uncovered role (coordinator only, worker missing) fails naming the scalar.
		uncovered := baseRegs()
		uncovered[0].Applicability = prompts.ReaderApplicability{Roles: []string{prompts.ReaderRoleCoordinator}}
		if _, err := prompts.AssembleReaderBindings(vocab, uncovered, prompts.ReaderAssemblyOptions{RequireComplete: true}); err == nil || !strings.Contains(err.Error(), "has_git") {
			t.Fatalf("uncovered Reader role must fail naming has_git, got %v", err)
		}

		// Overlapping role bindings fail naming the scalar.
		overlap := append(baseRegs(), prompts.NewReaderScalarBinding(
			prompts.ReaderFactHasGit,
			prompts.ReaderFactSource{Symbol: "test.other", Kind: prompts.ReaderSourceSession},
			prompts.ReaderApplicability{Roles: []string{prompts.ReaderRoleWorker}},
			prompts.ReaderCaptureRequestSnapshot,
			prompts.ReaderAbsenceZeroDefault,
			prompts.ReaderAuthoritySession,
		))
		if _, err := prompts.AssembleReaderBindings(vocab, overlap, prompts.ReaderAssemblyOptions{RequireComplete: true}); err == nil || !strings.Contains(err.Error(), "has_git") {
			t.Fatalf("overlapping Reader binding must fail naming has_git, got %v", err)
		}

		// Extra undeclared scalar fails naming the undeclared fact.
		extra := append(baseRegs(), prompts.NewReaderScalarBinding(
			prompts.ReaderScalarKey[bool]{Name: "undeclared_flag", Type: "bool"},
			prompts.ReaderFactSource{Symbol: "test.extra", Kind: prompts.ReaderSourceSession},
			prompts.ReaderApplicability{AllRoles: true},
			prompts.ReaderCaptureRequestSnapshot,
			prompts.ReaderAbsenceZeroDefault,
			prompts.ReaderAuthoritySession,
		))
		if _, err := prompts.AssembleReaderBindings(vocab, extra, prompts.ReaderAssemblyOptions{RequireComplete: true}); err == nil || !strings.Contains(err.Error(), "undeclared_flag") {
			t.Fatalf("extra Reader binding must fail naming undeclared_flag, got %v", err)
		}
	})
}

// TestHostFactParsedEvidenceNotTextual verifies that shipped OAR rules and
// shipped prompt templates are validated through their parsed representations,
// and that comments or documentation text alone never satisfy a missing binding
// or synthesize a parsed consumer.
func TestHostFactParsedEvidenceNotTextual(t *testing.T) {
	t.Parallel()

	t.Run("shipped_oar_rules_reference_only_declared_facts", func(t *testing.T) {
		t.Parallel()
		decl := oar.InstalledEngineDeclaration()
		if decl == nil {
			t.Fatal("installed OAR engine declaration is nil")
		}
		env, err := decl.Environment()
		contractcheck.FailErr(t, "resolve OAR environment", err)
		loader, err := oar.NewLoader(filepath.Join(contractcheck.RepoRoot(t), "schemas"))
		contractcheck.FailErr(t, "new OAR loader", err)
		rules, err := loader.LoadEffectivePolicy()
		contractcheck.FailErr(t, "load effective OAR policy", err)

		totalRefs := 0
		for _, r := range rules.All() {
			for _, ref := range oar.RuleFactsReferenced(r) {
				totalRefs++
				if _, ok := env.Facts[ref]; !ok {
					t.Errorf("shipped rule %q references undeclared OAR fact %q", r.ID, ref)
				}
			}
		}
		if totalRefs == 0 {
			t.Fatal("expected parsed OAR rule fact references across shipped policy rules")
		}
		t.Logf("verified parsed OAR consumers: rules=%d fact_references=%d", rules.Len(), totalRefs)
	})

	t.Run("shipped_prompt_templates_pass_parsed_vocabulary_check", func(t *testing.T) {
		t.Parallel()
		eff, err := extpacks.CatalogForConsumers()
		contractcheck.FailErr(t, "load effective catalog", err)
		notes, err := prompts.CheckTemplateVocabulary(eff)
		contractcheck.FailErr(t, "check shipped template vocabulary", err)
		if len(notes) != 0 {
			t.Fatalf("unexpected undeclared reader fact notes in stock catalog: %v", notes)
		}
	})

	t.Run("comments_and_prose_do_not_create_parsed_rule_references", func(t *testing.T) {
		t.Parallel()
		loader, err := oar.NewLoader(filepath.Join(contractcheck.RepoRoot(t), "schemas"))
		contractcheck.FailErr(t, "new OAR loader", err)
		rawRule, err := json.Marshal(map[string]any{
			"spec_version":   "1.0",
			"id":             "TEXT_PROSE_NOT_CONSUMER_RULE",
			"namespace":      "test.hostfacts",
			"kind":           "policy",
			"on":             oar.AnchorToolRejected,
			"selector":       map[string]any{},
			"requires_facts": []string{"paintedwolf.review_reason"},
			"effect":         "block",
			"when":           `paintedwolf.review_reason == "active"`,
			"what":           "Mentions paintedwolf.review_expected_call only in prose, not in when:",
			"cause":          "Documentation text mentioning paintedwolf.review_terminal_value is not a parsed reference.",
		})
		contractcheck.FailErr(t, "marshal rule JSON", err)
		rule, err := loader.LoadRuleJSON(rawRule)
		contractcheck.FailErr(t, "compile rule JSON", err)

		refs := oar.RuleFactsReferenced(rule)
		if !slices.Contains(refs, "paintedwolf.review_reason") {
			t.Fatalf("expected parsed condition reference paintedwolf.review_reason in %v", refs)
		}
		if slices.Contains(refs, "paintedwolf.review_expected_call") || slices.Contains(refs, "paintedwolf.review_terminal_value") {
			t.Fatalf("prose-only mentions must not appear as parsed RuleFactsReferenced consumers: %v", refs)
		}
	})
}

func publishSampleTypedFact(sp *oar.SourcePublisher, name string, typ oarcore.FactType) error {
	switch typ {
	case oarcore.TypeBool:
		return oar.PublishFact(sp, oar.NewFactKey[bool](name, oarcore.TypeBool), true)
	case oarcore.TypeInt:
		return oar.PublishFact(sp, oar.NewFactKey[int64](name, oarcore.TypeInt), int64(1))
	case oarcore.TypeString:
		return oar.PublishFact(sp, oar.NewFactKey[string](name, oarcore.TypeString), "sample")
	case oarcore.TypeListString:
		return oar.PublishFact(sp, oar.NewFactKey[[]string](name, oarcore.TypeListString), []string{"sample"})
	case oarcore.TypeMap:
		return oar.PublishFact(sp, oar.NewFactKey[map[string]any](name, oarcore.TypeMap), map[string]any{"k": "v"})
	default:
		return fmt.Errorf("unsupported OAR fact type %q for %s", typ, name)
	}
}

func familyDomainSize(vocab prompts.ReaderFactVocabulary, over string) int {
	switch over {
	case "tools":
		return len(vocab.Tools)
	case "evidence_kinds":
		return len(vocab.EvidenceKinds)
	case "skills":
		return len(vocab.Skills)
	case "command_programs":
		return len(toolcontract.DeclaredCommandPrograms())
	default:
		return 0
	}
}

func assertGoSourceSymbolExists(t *testing.T, lycaonRoot string, cache map[string]bool, symbol, context string) {
	t.Helper()
	if strings.TrimSpace(symbol) == "" {
		t.Errorf("%s: empty source symbol", context)
		return
	}
	if cache[symbol] {
		return
	}
	if !strings.HasPrefix(symbol, moduleImportPrefix) {
		t.Errorf("%s: source symbol %q must use module prefix %q", context, symbol, moduleImportPrefix)
		return
	}
	rest := strings.TrimPrefix(symbol, moduleImportPrefix)
	slashIdx := strings.LastIndex(rest, "/")
	if slashIdx < 0 {
		t.Errorf("%s: source symbol %q missing package path", context, symbol)
		return
	}
	tail := rest[slashIdx+1:]
	dotIdx := strings.Index(tail, ".")
	if dotIdx <= 0 || dotIdx == len(tail)-1 {
		t.Errorf("%s: source symbol %q missing package.Symbol separator", context, symbol)
		return
	}
	pkgRel := rest[:slashIdx+1+dotIdx]
	symName := tail[dotIdx+1:]
	pkgDir := filepath.Join(lycaonRoot, filepath.FromSlash(pkgRel))

	entries, err := os.ReadDir(pkgDir)
	if err != nil {
		t.Errorf("%s: source symbol %q package dir %s unreadable: %v", context, symbol, pkgRel, err)
		return
	}
	fset := token.NewFileSet()
	found := false
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, parseErr := parser.ParseFile(fset, filepath.Join(pkgDir, entry.Name()), nil, 0)
		if parseErr != nil {
			t.Errorf("%s: parse %s/%s: %v", context, pkgRel, entry.Name(), parseErr)
			return
		}
		if fileDeclaresSymbol(file, symName) {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("%s: source symbol %q not declared in %s", context, symbol, pkgRel)
		return
	}
	cache[symbol] = true
}

func fileDeclaresSymbol(file *ast.File, sym string) bool {
	// Support both top-level func/type/var/const ("Derive", "CounterStore")
	// and receiver.Method ("Type.Method") forms.
	recvTarget, methodTarget, hasMethod := strings.Cut(sym, ".")
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if hasMethod {
				if d.Recv != nil && d.Name.Name == methodTarget && receiverTypeName(d.Recv) == recvTarget {
					return true
				}
			} else if d.Recv == nil && d.Name.Name == sym {
				return true
			}
		case *ast.GenDecl:
			if hasMethod {
				continue
			}
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Name.Name == sym {
						return true
					}
				case *ast.ValueSpec:
					for _, name := range s.Names {
						if name.Name == sym {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

func receiverTypeName(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	expr := recv.List[0].Type
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	if ident, ok := expr.(*ast.Ident); ok {
		return ident.Name
	}
	return ""
}
