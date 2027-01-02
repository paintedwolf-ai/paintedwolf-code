//go:build !race

package promptrender

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// The render sweeps share a single matrix. A checkout overlay changes
// skill bodies and kick envelopes, so those cases use its own renders.
type renderSuite struct {
	stock   *Stock
	summary *CartesianSummary
	corpus  *invariants.Corpus
	overlay []SkillRender
}

func TestStockPromptRenders(t *testing.T) {
	t.Parallel()
	corpus, err := invariants.Shared()
	requireRender(t, err)
	s, err := LoadStock(t.Context())
	requireRender(t, err)
	s.Site = corpus.Path("lycaon/" + protectedpath.PromptFilesDirName)
	summary, err := RunCartesianMatrix(t.Context(), s)
	requireRender(t, err)
	suite := renderSuite{stock: s, summary: summary, corpus: corpus}
	if hasSiteOverlayFiles(s.Site) {
		suite.overlay, err = RenderStockSkills(s)
		requireRender(t, err)
	}
	for _, tc := range []struct {
		name  string
		check func(*testing.T)
	}{
		{"agent-personas-render", suite.agentPersonasRender},
		{"agent-templates-render", suite.agentTemplatesRender},
		{"coordinator-kicks-render-non-empty", suite.coordinatorKicksRenderNonEmpty},
		{"read-only-profiles-never-name-mutation-subcommands", suite.readOnlyProfilesNeverNameMutations},
		{"skills-fit-their-budgets", suite.skillsFitTheirBudgets},
		{"skill-prose-stays-intact", suite.skillProseStaysIntact},
		{"coordinator-kicks-name-only-offered-tools", suite.coordinatorKicksNameOnlyOffered},
		{"phase-kicks-name-only-their-surface-tools", suite.phaseKicksNameOnlyTheirSurface},
		{"worker-kicks-name-only-offered-tools", suite.workerKicksNameOnlyOffered},
		{"worker-personas-name-only-offered-tools", suite.workerPersonasNameOnlyOffered},
		{"skills-name-only-offered-tools", suite.skillsNameOnlyOffered},
		{"reject-copy-names-only-schema-fields", suite.rejectCopyNamesOnlySchemaFields},
		{"phase-exits-are-callable-on-their-surface", suite.phaseExitsAreCallable},
		{"host-state-matrix-names-only-offered", suite.checkHostStateMatrix},
		{"record-changes-are-offered", func(t *testing.T) { requireCases(t, int(recordChanges.Load()), "offered record changes") }},
		{"python-routing-follows-projected-authority", suite.checkPythonRouting},
		{"stock-templates-and-oar-have-no-dead-or-vacuous-branches", suite.checkNoDeadOrVacuousBranches},
		{"taught-calls-are-those-of-the-matrix", suite.checkTaughtCalls},
		{"stock-skills-delivered-under-stock-profiles", suite.checkStockSkillsDelivered},
		{"coordinating-read-only-never-names-mutations-or-false-return", suite.checkCoordinatingReadOnlyInvariant},
		{"citation-refusals-deliver-named-blocks-and-recovery", suite.checkCitationRefusalRecovery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.check(t)
		})
	}
}

func requireRender(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("render stock prompts: %v", err)
	}
}

func requireCases(t *testing.T, count int, label string) {
	t.Helper()
	if count == 0 {
		t.Fatalf("no %s", label)
	}
}

func (r *renderSuite) skillTexts() []SkillText {
	if hasSiteOverlayFiles(r.stock.Site) {
		return skillTexts(r.overlay)
	}
	return r.summary.SkillTexts
}

// checkTaughtCalls compares the sweep the execution tests use with the stock
// matrix, so a program, call or claim taught in any cell is executed.
func (r *renderSuite) checkTaughtCalls(t *testing.T) {
	matrix, err := cachedStockCartesianMatrix()
	requireRender(t, err)
	taught, err := cachedTaughtCalls()
	requireRender(t, err)
	if taught.PythonCells != matrix.PythonCells || !maps.Equal(taught.PythonPrograms, matrix.PythonPrograms) {
		t.Errorf("Python programs: %d cells %v, matrix %d cells %v", taught.PythonCells, taught.PythonPrograms, matrix.PythonCells, matrix.PythonPrograms)
	}
	if !maps.Equal(taught.TemporaryStorageClaims, matrix.TemporaryStorageClaims) {
		t.Errorf("temporary-folder claims: %v, matrix %v", taught.TemporaryStorageClaims, matrix.TemporaryStorageClaims)
	}
	if taught.DatabaseRedirectCells != matrix.DatabaseRedirectCells || taught.DatabaseRedirectNoCalls != matrix.DatabaseRedirectNoCalls ||
		!maps.Equal(taught.DatabaseRedirectCalls, matrix.DatabaseRedirectCalls) {
		t.Errorf("database redirects: %d cells, %d without a call, %d calls; matrix %d, %d, %d",
			taught.DatabaseRedirectCells, taught.DatabaseRedirectNoCalls, len(taught.DatabaseRedirectCalls),
			matrix.DatabaseRedirectCells, matrix.DatabaseRedirectNoCalls, len(matrix.DatabaseRedirectCalls))
	}
}

func (r *renderSuite) checkPythonRouting(t *testing.T) {
	for _, v := range r.summary.PythonRoutingViolations {
		t.Error(v)
	}
}

// checkCitationRefusalRecovery exercises policyfacts.FinishBlock and
// policyfeedback.RenderResult for INVEST citation refusals so applicable
// coordinator cells yield the named block and structured recovery calls.
func (r *renderSuite) checkCitationRefusalRecovery(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	states, err := hoststate.CoordinatorStates(t.Context())
	requireRender(t, err)
	idx := slices.IndexFunc(states, func(st hoststate.CoordinatorState) bool {
		return !st.Excluded && st.Overlay.ID == "stock" && st.SessionMode == api.SessionModeAgent &&
			st.Posture == api.SessionPostureBuild && st.TurnProfile.SurfaceID == "implement_investigate"
	})
	if idx < 0 {
		t.Fatal("no stock Agent coordinator state on implement_investigate")
	}
	auth, err := hoststate.FreezeTurnAuthority(t.Context(), states[idx])
	requireRender(t, err)
	// Recovery calls are chosen from the tools the turn's request offers.
	ctx := toolreach.WithRequest(t.Context(), auth.Reach)
	h, err := oarproducers.NewHarness(r.stock.Catalog, r.stock.Schemas, r.stock.Engine())
	requireRender(t, err)
	sess := &api.Session{
		ID:      "sess-citation-contract",
		Posture: api.SessionPostureBuild,
		Mode:    api.SessionModeAgent,
	}
	reject, blocked := h.Policy.FinishBlock(ctx, sess, func(gc *oar.GuardContext) error {
		gc.Session.Surface = "implement_investigate"
		gc.Grounding.CitationUnverifiable = true
		gc.PutRejectData(policycode.InvestCitationUnverifiable.String(), guidance.OffenderHintData([]string{"README.md:9"}))
		return nil
	})
	if !blocked || reject == nil {
		t.Fatalf("FinishBlock for applicable INVEST citation refusal: blocked=%v reject=%v, want blocked non-nil refusal", blocked, reject)
	}
	if reject.Code() != policycode.InvestCitationUnverifiable {
		t.Fatalf("FinishBlock refusal code = %q, want %q", reject.Code(), policycode.InvestCitationUnverifiable)
	}
	obs := oarproducers.ObserveDeliveredRefusal(reject)
	if len(obs.NextCalls) == 0 {
		t.Fatalf("FinishBlock refusal for %s delivered no structured next_calls", policycode.InvestCitationUnverifiable)
	}
	// Controlled non-INVEST / clean turn must not emit the INVEST citation block.
	cleanReject, cleanBlocked := h.Policy.FinishBlock(ctx, sess, func(gc *oar.GuardContext) error {
		gc.Session.Surface = "implement_investigate"
		return nil
	})
	if cleanBlocked && cleanReject != nil && cleanReject.Code() == policycode.InvestCitationUnverifiable {
		t.Fatalf("clean turn unexpectedly emitted %s: %+v", policycode.InvestCitationUnverifiable, cleanReject)
	}
}

// Every agent the persona contract declares renders its persona.
func (r *renderSuite) agentPersonasRender(t *testing.T) {
	contract, err := prompts.LoadPersonaContractWithCatalog(r.stock.Catalog)
	requireRender(t, err)
	requireCases(t, len(contract.Agents), "persona contract agents")
	engine := PersonaEngine()
	for _, id := range sortedKeys(contract.Agents) {
		reader, err := prompts.DeclaredReader(r.stock.Catalog, id)
		requireRender(t, err)
		if _, err := prompts.RenderPersona(context.Background(), engine, id, reader, nil); err != nil {
			t.Errorf("agent %s: %v", id, err)
		}
	}
}

// Every bundled agent's system prompt template renders, and the gate agents
// it references exist.
func (r *renderSuite) agentTemplatesRender(t *testing.T) {
	reg := orchestration.NewMemoryAgentRegistry()
	requireRender(t, orchestration.LoadRequiredAgentRegistry(context.Background(), reg))
	if err := orchestration.ValidateGateAgents(reg); err != nil {
		t.Errorf("gate agent references: %v", err)
	}
	contract, err := prompts.LoadPersonaContractWithCatalog(r.stock.Catalog)
	requireRender(t, err)
	engine := PersonaEngine()
	for _, profile := range reg.List() {
		if profile.SystemPromptTemplate == "" {
			continue
		}
		if contract.IsWorkerAgent(profile.ID) {
			reader, err := prompts.DeclaredReader(r.stock.Catalog, profile.ID)
			requireRender(t, err)
			if _, err := prompts.RenderPersona(context.Background(), engine, profile.ID, reader, nil); err != nil {
				t.Errorf("agent %s persona: %v", profile.ID, err)
			}
			continue
		}
		if _, err := engine.Render(context.Background(), profile.SystemPromptTemplate, nil); err != nil {
			t.Errorf("agent %s template %s: %v", profile.ID, profile.SystemPromptTemplate, err)
		}
	}
}

// Every coordinator kick renders non-empty prose, with every event field set
// and with none.
func (r *renderSuite) coordinatorKicksRenderNonEmpty(t *testing.T) {
	ids, err := KickTemplateIDs(r.stock.Catalog)
	requireRender(t, err)
	reader, err := CoordinatorReader(r.stock, "implement_investigate", 1)
	requireRender(t, err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	full, minimal := KickFixture(), map[string]any{}
	requireRender(t, prompts.MergeCoordinatorKickVarsForTools(full, reader))
	requireRender(t, prompts.MergeCoordinatorKickVarsForTools(minimal, reader))
	checked := 0
	for _, id := range ids {
		if !strings.HasPrefix(id, "coordinator-") {
			continue
		}
		checked++
		for label, data := range map[string]map[string]any{"every field": full, "no event fields": minimal} {
			out, err := engine.RenderKick(context.Background(), reader, id, data)
			switch {
			case err != nil:
				t.Errorf("%s with %s: %v", id, label, err)
			case strings.TrimSpace(out) == "":
				t.Errorf("%s renders empty with %s", id, label)
			}
		}
	}
	requireCases(t, checked, "coordinator kick templates")
}

// A persona or worker kick read on a read-only command profile never names a
// command form that mutates files.
func (r *renderSuite) readOnlyProfilesNeverNameMutations(t *testing.T) {
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	requireRender(t, err)
	readonly := map[string]sandbox.ToolProfile{}
	for _, p := range r.stock.Profiles {
		if p.Tools["command"] && p.CommandEffects != 0 && !p.CommandEffects.Allows(mutation) {
			readonly[p.ID] = p
		}
	}
	requireCases(t, len(readonly), "read-only command profiles")
	agents, err := agentdef.LoadEffectiveWithCatalog(r.stock.Catalog)
	requireRender(t, err)
	engine := PersonaEngine()
	personas := 0
	for _, agent := range agents {
		if _, ok := readonly[agent.ToolProfile]; !ok || agent.ID == "coordinator" {
			continue
		}
		personas++
		reader, err := prompts.DeclaredReader(r.stock.Catalog, agent.ID)
		requireRender(t, err)
		text, err := prompts.RenderPersona(context.Background(), engine, agent.ID, reader, nil)
		requireRender(t, err)
		reportMention(t, fmt.Sprintf("persona %s on read-only profile %s", agent.ID, agent.ToolProfile), text)
	}
	requireCases(t, personas, "personas on read-only command profiles")
	ids, err := KickTemplateIDs(r.stock.Catalog)
	requireRender(t, err)
	kicks := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	for _, id := range ids {
		if !strings.HasPrefix(id, "worker-") {
			continue
		}
		for _, pid := range sortedKeys(readonly) {
			profile := readonly[pid]
			if !slices.Contains(profile.RecordWriteOperations, "deliveries.insert") {
				continue
			}
			var reachable []string
			for name, enabled := range profile.Tools {
				if enabled {
					reachable = append(reachable, name)
				}
			}
			reader, err := prompts.NewReader(prompts.HostFacts{
				Profiles:    []sandbox.ToolProfile{profile},
				RootCount:   1,
				WebSearch:   true,
				SessionMode: "agent",
			}, prompts.TurnProjection{
				ProfileID: pid,
				Plan:      toolsurface.Compile(reachable, nil),
				Offered:   reachable,
			})
			requireRender(t, err)
			text, err := kicks.RenderKick(context.Background(), reader, id, KickFixture())
			requireRender(t, err)
			reportMention(t, fmt.Sprintf("kick %s on read-only profile %s", id, pid), text)
		}
	}
}

func reportMention(t *testing.T, label, text string) {
	loc := mutationMention.FindStringIndex(text)
	if loc == nil {
		return
	}
	line := 1 + strings.Count(text[:loc[0]], "\n")
	shown, _, _ := strings.Cut(text[loc[0]:], "\n")
	t.Errorf("%s names a mutating command at line %d: %q", label, line, shown)
}

// Every rendered skill text fits its byte budget and is never empty: a guard
// that hides everything leaves the reader nothing, and a body that only fits
// unrendered still rides every model call of the turn over budget.
func (r *renderSuite) skillsFitTheirBudgets(t *testing.T) {
	renders := r.skillTexts()
	requireCases(t, len(renders), "stock skill renders")
	for _, sr := range renders {
		for _, part := range sr.Parts {
			budget, kind := skills.BundledBodyBudget, "body"
			if part.Resource {
				budget, kind = skills.BundledResourceBudget, "resource "+part.Label
			}
			if len(part.Text) > budget {
				t.Errorf("skill %s %s as read by %s renders %d bytes, over the %d-byte budget", sr.Skill.Name, kind, sr.Reader, len(part.Text), budget)
			}
			if strings.TrimSpace(part.Text) == "" {
				t.Errorf("skill %s %s as read by %s renders empty", sr.Skill.Name, kind, sr.Reader)
			}
		}
	}
}

// Template conditionals never hollow out a numbered step, leave an empty
// backtick span, put space before punctuation, or blank a table cell on any
// reader state.
func (r *renderSuite) skillProseStaysIntact(t *testing.T) {
	renders := r.skillTexts()
	requireCases(t, len(renders), "stock skill renders")
	for _, sr := range renders {
		for _, part := range sr.Parts {
			for _, drift := range ProseDrift(part.Text) {
				t.Errorf("skill %s %s as read by %s: %s", sr.Skill.Name, part.Label, sr.Reader, drift)
			}
		}
	}
}

// coordinatorKicksNameOnlyOffered verifies every non-phase coordinator kick
// across the coordinator host states and anchor envelopes.
func (r *renderSuite) coordinatorKicksNameOnlyOffered(t *testing.T) {
	if r.reportMatrixKicks(t, kickFamilyCoordinator, "coordinator kick renders") {
		return
	}
	checkCoordinatorKicks(t, r.stock, holdCoordinatorRecipients(t), func(v string) { t.Error(v) })
}

// holdCoordinatorRecipients is every distinct coordinator recipient, held until
// the test and its subtests end. They do not depend on the templates, so
// parallel sweeps share one set.
func holdCoordinatorRecipients(t *testing.T) []*coordinatorRecipient {
	t.Helper()
	t.Cleanup(holdRecipients())
	reps, err := cachedCoordinatorReps()
	requireRender(t, err)
	return newCoordinatorRecipients(context.Background(), reps)
}

func checkCoordinatorKicks(t *testing.T, s *Stock, recipients []*coordinatorRecipient, report func(string)) {
	t.Helper()
	anchorReg, err := anchor.LoadRegistryFromConfigRoot()
	requireRender(t, err)
	sweep := newKickSweep(s, anchorReg, hoststate.NewRenderCache(), report)
	sweep.envelopes = canonicalKickEnvelope
	requireRender(t, sweep.coordinatorKicks(context.Background(), anchorReg, informKickIDs(anchorReg, "coordinator-", "session-agent-enabled"), recipients))
	requireCases(t, sweep.rendered, "coordinator kick renders")
}

// reportMatrixKicks reports a kick family from the host-state matrix, which
// sweeps the same recipients with the canonical fixture among its envelopes.
// It applies to the stock templates; a checkout's prompt overlay changes the
// renders, so it sweeps afresh.
func (r *renderSuite) reportMatrixKicks(t *testing.T, family, label string) bool {
	if hasSiteOverlayFiles(r.stock.Site) {
		return false
	}
	fam := r.summary.Kicks[family]
	if fam == nil {
		t.Errorf("host-state matrix swept no %s kicks", family)
		return true
	}
	requireCases(t, fam.Rendered, label)
	for _, v := range fam.Violations {
		t.Error(v)
	}
	return true
}

// phaseKicksNameOnlyTheirSurface verifies workflow-event kicks across the
// coordinator host states bound to each phase.
func (r *renderSuite) phaseKicksNameOnlyTheirSurface(t *testing.T) {
	if r.reportMatrixKicks(t, kickFamilyPhase, "phase kick renders") {
		return
	}
	defer holdRecipients()()
	reg, err := workflowdef.RegistryFromDirs("")
	requireRender(t, err)
	anchorReg, err := anchor.LoadRegistryFromConfigRoot()
	requireRender(t, err)
	pairs, err := cachedCoordinatorPairs()
	requireRender(t, err)
	sweep := newKickSweep(r.stock, anchorReg, hoststate.NewRenderCache(), func(v string) { t.Error(v) })
	requireRender(t, sweep.phaseKicks(context.Background(), reg, anchorReg, pairs))
	requireCases(t, sweep.rendered, "phase kick renders")
}

// workerKicksNameOnlyOffered verifies worker kicks across the worker host
// states and anchor envelopes, including the follow-up leg on worker-closeout.
func (r *renderSuite) workerKicksNameOnlyOffered(t *testing.T) {
	if r.reportMatrixKicks(t, kickFamilyWorker, "worker kick renders") {
		return
	}
	defer holdRecipients()()
	reps, err := cachedWorkerReps()
	requireRender(t, err)
	anchorReg, err := anchor.LoadRegistryFromConfigRoot()
	requireRender(t, err)
	sweep := newKickSweep(r.stock, anchorReg, hoststate.NewRenderCache(), func(v string) { t.Error(v) })
	sweep.envelopes = canonicalKickEnvelope
	requireRender(t, sweep.workerKicks(context.Background(), anchorReg, informKickIDs(anchorReg, "worker-"), reps))
	requireCases(t, sweep.rendered, "worker kick renders")
}

// workerPersonasNameOnlyOffered verifies every worker persona across hoststate.WorkerStates.
func (r *renderSuite) workerPersonasNameOnlyOffered(t *testing.T) {
	ctx := context.Background()
	s := r.stock
	if !hasSiteOverlayFiles(s.Site) {
		// The host-state matrix renders every worker's plain persona.
		plain := r.summary.PlainPersonas
		requireCases(t, plain.Rendered, "worker persona renders")
		for _, v := range plain.Violations {
			t.Error(v)
		}
		return
	}
	defer holdRecipients()()
	cache := hoststate.NewRenderCache()
	workerPairs, err := cachedWorkerPairs()
	requireRender(t, err)

	checked := 0
	for _, wp := range workerPairs {
		ws, auth := wp.ws, wp.auth
		if ws.ParentSessionMode == api.SessionModeAsk && ws.MutationCapable {
			continue
		}
		wSkills, sErr := overlaySkills(s, ws.Overlay)
		requireRender(t, sErr)
		occ := workerPersonaOccurrence(auth.Reader, wSkills)
		fullVars, err := prompts.Vars(auth.Reader, stripReaderFactKeys(occ))
		requireRender(t, err)
		rKey := renderCacheKeyForVars("persona:"+ws.AgentID+":"+s.Site, engineRev(s, ws.Overlay), nil, fullVars)
		text, _, rErr := cache.RenderOrReuse(rKey, func() (string, error) {
			return prompts.RenderPersona(ctx, engineForOverlay(s, ws.Overlay), ws.AgentID, auth.Reader, occ)
		})
		requireRender(t, rErr)
		checked++
		label := fmt.Sprintf("persona %s (%s)", ws.AgentID, ws.ID)
		checkClaimsCached(cache, rKey, auth.Digest, func(v string) { t.Error(v) }, func() []string {
			return checkClaimsOnce(s, label, text, auth, ws.ParentSessionMode, ws.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, true)
		})
	}
	requireCases(t, checked, "worker persona renders")
}

// skillsNameOnlyOffered verifies every rendered stock skill across CoordinatorStates
// and WorkerStates through EvaluateClaimBlock and closed backtick vocabulary.
func (r *renderSuite) skillsNameOnlyOffered(t *testing.T) {
	s := r.stock
	if !hasSiteOverlayFiles(s.Site) {
		// The host-state matrix checks the claims of every stock skill render.
		claims := r.summary.SkillClaims
		requireCases(t, claims.Rendered, "stock skill renders")
		for _, v := range claims.Violations {
			t.Error(v)
		}
		return
	}
	renders := r.overlay
	requireCases(t, len(renders), "stock skill renders")
	cache := hoststate.NewRenderCache()
	for _, sr := range renders {
		texts := make([]string, len(sr.Parts))
		for i, part := range sr.Parts {
			texts[i] = part.Text
		}
		joined := strings.Join(texts, "\n")
		label := fmt.Sprintf("skill %s as read by %s", sr.Skill.Name, sr.Reader)
		rKey := hoststate.RenderCacheKey("skillcheck:"+sr.Skill.Name, s.Catalog.Revision, nil, map[string]any{"body": joined})
		checkClaimsCached(cache, rKey, sr.Authority.Digest, func(v string) { t.Error(v) }, func() []string {
			return checkClaimsOnce(s, label, joined, *sr.Authority, "", "", toolvocabtest.SubjectSelfNow(), nil, nil, nil, false)
		})
	}
}

// rejectCopyNamesOnlySchemaFields checks the argument claims rejection copy
// makes, which come only from call expressions and tool.path spans.
func (r *renderSuite) rejectCopyNamesOnlySchemaFields(t *testing.T) {
	s := r.stock
	schemaOf := func(tool string) (map[string]any, bool) {
		meta, ok := s.Schemas.ToolMeta(tool)
		return meta.ArgsSchema, ok
	}
	cfg := invariants.HintConfig(r.corpus)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(s.Engine()))
	formatter := guidance.NewStaticRejectFormatter(cfg)
	checked := 0
	for _, code := range sortedKeys(cfg.HintCodes) {
		entry := cfg.HintCodes[code]
		for _, tool := range entry.Tools {
			tool = strings.TrimSpace(tool)
			if _, ok := schemaOf(tool); !ok {
				continue
			}
			checked++
			texts := []string{entry.What, entry.Cause, entry.Why, entry.Fix, entry.Instead}
			for i, sc := range entry.Scenarios {
				vars := guidance.ScenarioVars(entry, sc)
				vars["tool"] = tool
				rendered, err := formatter.Format(t.Context(), code, vars)
				if err != nil {
					t.Errorf("%s scenario %d for %s failed to format: %v", code, i, tool, err)
					continue
				}
				texts = append(texts, rendered)
			}
			for _, claim := range toolvocabtest.UnacceptedArgs(s.Names, strings.Join(texts, "\n"), schemaOf) {
				t.Errorf("%s rendered for %s gives %s argument `%s`, which %s does not accept", code, tool, claim.Tool, claim.Arg, claim.Tool)
			}
		}
	}
	requireCases(t, checked, "rejection cards with a tool selector")
}

func (r *renderSuite) phaseExitsAreCallable(t *testing.T) {
	s := r.stock
	reg, err := workflowdef.RegistryFromDirs("")
	requireRender(t, err)
	plans, err := surface.CompileToolPlans(1)
	requireRender(t, err)
	coordinator := slices.IndexFunc(s.Profiles, func(p sandbox.ToolProfile) bool { return p.ID == prompts.CoordinatorProfileID })
	if coordinator < 0 {
		t.Fatalf("the coordinator tool profile is not declared")
	}
	grants := s.Profiles[coordinator].Tools
	engine := s.Engine()
	checked := 0
	for _, key := range sortedKeys(reg.All()) {
		m := reg.All()[key]
		for _, phase := range m.PhaseDefs {
			id := strings.TrimSpace(phase.CoordinatorSurface)
			if id == "" {
				binding, err := workflowdef.ResolveSurfaceBinding(m, phase.ID, m.ID)
				requireRender(t, err)
				id = strings.TrimSpace(binding.CoordinatorSurface)
			}
			plan, ok := plans[id]
			if !ok {
				continue
			}
			checked++
			wire := plan.AddressableNames()
			label := fmt.Sprintf("%s phase %s on %s", key, phase.ID, id)
			for _, channel := range phaseExitChannels(m, phase) {
				if !slices.Contains(wire, channel.tool) {
					t.Errorf("%s needs %s (%s), which that surface does not offer", label, channel.tool, channel.why)
				}
			}
			vars := inject.ActiveWorkflowInjectToMap(inject.ActiveWorkflowInjectData{
				WorkflowID: "invariants", CurrentPhase: "p",
				PhaseExit: workflowpresentation.ProjectPhaseExit(m, phase, nil, nil).InjectView(),
				Phases:    []inject.ActiveWorkflowPhaseView{{ID: "p", IsCurrent: true}},
			}, nil, nil)
			text, err := engine.Render(context.Background(), "guidance/active-workflow.md", vars)
			requireRender(t, err)
			seen := map[string]bool{}
			for _, name := range toolvocab.ToolsIn(s.Names, text) {
				if seen[name] || !grants[name] || slices.Contains(wire, name) {
					continue
				}
				seen[name] = true
				t.Errorf("%s exit copy names `%s`, which that surface does not offer", label, name)
			}
		}
	}
	requireCases(t, checked, "workflow phases bound to a surface")
}

func (r *renderSuite) checkHostStateMatrix(t *testing.T) {
	sum := r.summary
	requireCases(t, sum.CoordinatorPromptCount, "coordinator standing prompt renders")
	requireCases(t, sum.CoordinatorProcCount, "coordinator tool procedure renders")
	requireCases(t, sum.WorkerArtifactCount, "worker persona and inject renders")
	requireCases(t, sum.SkillAudit.AdmittedChecks, "admitted skill checks")
	requireCases(t, sum.SkillAudit.ExcludedChecks, "excluded skill checks")
	requireCases(t, sum.KickAndNudgeCount, "kick and nudge renders")
	requireCases(t, sum.InjectAndGuidanceCount, "inject and guidance renders")
	requireCases(t, sum.ToolDescriptionCount, "projected tool description checks")
	requireCases(t, sum.OARRuleEvalCount, "OAR next-steps rule evaluations")
	if !sum.FolderlessParkVerified {
		t.Errorf("0-root WorkflowWorkersInFlight -> implement_park cell was not verified")
	}
	for _, v := range sum.Violations {
		t.Error(v)
	}
}

func (r *renderSuite) checkNoDeadOrVacuousBranches(t *testing.T) {
	sum := r.summary
	requireCases(t, len(sum.Coverage.DiscoveredTemplates), "discovered stock templates")
	requireCases(t, len(sum.Coverage.DiscoveredRules), "discovered OAR next-steps rules")
	requireCases(t, len(sum.Coverage.TemplateBranches), "discovered template branches")
	requireCases(t, len(sum.Coverage.RuleBranches), "discovered OAR rule branches")
	if err := sum.Coverage.Validate(); err != nil {
		t.Errorf("%v", err)
	}
	missing, selected, err := missingSelectedTemplates(r.stock)
	requireRender(t, err)
	requireCases(t, selected, "templates selected by surface, mode and run-state selectors")
	for _, ref := range missing {
		t.Errorf("selected template %s is not shipped", ref)
	}
}

func (r *renderSuite) checkStockSkillsDelivered(t *testing.T) {
	audit := r.summary.SkillAudit
	requireCases(t, len(audit.AllStockSkillNames), "stock skills")
	requireCases(t, len(audit.StockDeliveredSkills), "stock skills delivered under stock profiles")
	requireCases(t, len(audit.StockImplementSkills), "stock skills delivered under stock implement profile")
	requireCases(t, len(audit.DeferredCommandImplementSkills), "stock skills delivered under deferred-command implement profile")
	for _, name := range audit.AllStockSkillNames {
		if !audit.StockDeliveredSkills[name] {
			t.Errorf("stock skill %q was not delivered under any stock profile", name)
		}
	}
	for _, name := range sortedKeys(audit.StockImplementSkills) {
		if !audit.DeferredCommandImplementSkills[name] {
			t.Errorf("stock skill %q delivered under stock implement profile was hidden when command is deferred", name)
		}
	}
}

// checkCoordinatingReadOnlyInvariant checks that:
//  1. In every state where CoordinatorState.CoordinatingReadOnly() holds, no
//     rendered coordinator prompt, kick, inject or rejection names a
//     file-mutating or executing call as available.
//  2. In every state where CoordinatorState.DirectWorkReturns is false, no
//     render carries the return clause (verified by reading the gating
//     template variable direct_work_returns from the render inputs).
func (r *renderSuite) checkCoordinatingReadOnlyInvariant(t *testing.T) {
	sum := r.summary
	for _, v := range sum.CoordinatingReadOnlyViolations {
		t.Error(v)
	}
}
