package loading

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/promptunit"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/webresearch"
	"github.com/lycaon/lycaon/pkg/api"
)

var turnLoadLog = observability.LazyComponent("turn_load")

// SetLedger installs the ledger of loaded schemas shared with request_tools.
func (m *Service) SetLedger(ledger *turnload.Ledger) {
	if m != nil {
		m.Ledger = ledger
	}
}

// SetDecider installs the local decision model.
func (m *Service) SetDecider(d decide.Decider) {
	if m != nil {
		m.decider = d
	}
}

// LoadedTools returns the tools loaded beyond the surface floor for a session.
func (m *Service) LoadedTools(sessionID string) map[string]bool {
	if m == nil {
		return nil
	}
	return m.Ledger.Active(sessionID)
}

// RequiredLoadedTools returns the non-optional loaded tools (plus their
// loadable family companions) for a request-local budget projection without
// mutating durable standing state.
func (m *Service) RequiredLoadedTools(sessionID string) map[string]bool {
	if m == nil {
		return nil
	}
	return m.Ledger.RequiredActive(sessionID)
}

// JoinControls adds live resources' controls to those the chat was offered.
func (m *Service) JoinControls(sessionID string, live []string) []string {
	var ledger *turnload.Ledger
	if m != nil {
		ledger = m.Ledger
	}
	return ledger.JoinControls(sessionID, live)
}

// OfferOrder preserves the relative order of surviving tools a session offers
// across floor/joined membership changes.
func (m *Service) OfferOrder(sessionID string, present []string) []string {
	var ledger *turnload.Ledger
	if m != nil {
		ledger = m.Ledger
	}
	return ledger.OfferOrder(sessionID, present)
}

// RecordOffered stores the tools of a request as the session's offer order.
func (m *Service) RecordOffered(sessionID string, offered []string) {
	if m != nil {
		m.Ledger.RecordOffered(sessionID, offered)
	}
}

// StandingActivations returns the loads whose tools still stand, with what
// decided each.
func (m *Service) StandingActivations(sessionID string) []modelcall.StandingActivation {
	if m == nil {
		return nil
	}
	records := m.Ledger.StandingActivations(sessionID)
	if len(records) == 0 {
		return nil
	}
	out := make([]modelcall.StandingActivation, len(records))
	for i, rec := range records {
		authority := modelcall.StandingAuthorityTurnLoad
		if rec.Requested {
			authority = modelcall.StandingAuthorityRequestTools
		}
		out[i] = modelcall.StandingActivation{ID: rec.ID, Authority: authority, Tools: rec.Tools}
	}
	return out
}

func (m *Service) Decider() decide.Decider {
	if m == nil || m.decider == nil {
		return decide.Absent{}
	}
	return m.decider
}

// Decision is what one turn's load decision established.
type Decision struct {
	workerHost *prompts.HostFacts
	host       promptunit.Host
	state      turnload.State
	storedUser string
	floor      []string
	loadable   []string
	decision   turnload.Decision
	ranking    turnload.Ranking
	reader     prompts.Reader
	skill      *skills.Skill
	skillScore float64
	preload    *turnload.SkillPreload
	catalog    turnload.Catalog
	revision   string
	started    time.Time
	opening    turnload.TurnOpening
	hasOpening bool
}

// Reader returns the turn reader built for this decision, if any.
func (d *Decision) Reader() prompts.Reader {
	if d == nil {
		return prompts.Reader{}
	}
	return d.reader
}

// turnToolSets lists what a turn offers on every call and what it could load,
// with policy-filtered authorized names, catalog identities, and cards for the
// loadable part.
func (m *Service) turnToolSets(ctx context.Context, sess *api.Session, profileID, surfaceID string, rootCount int) (surf turnload.Surface, cards []turnload.ToolCard, err error) {
	if m == nil || m.policy == nil {
		return turnload.Surface{}, nil, nil
	}
	policy := m.policy()
	if policy == nil {
		return turnload.Surface{}, nil, nil
	}
	listCtx := ctx
	if guard.IsCoordinatorProfile(profileID) && surfaceID != "" {
		listCtx = toolpolicy.WithCoordinatorSurface(ctx, surfaceID)
	}
	metas, err := policy.ListForPrompt(listCtx, sess, profileID)
	if err != nil {
		return turnload.Surface{}, nil, err
	}
	webEnabled := m.webSearchEnabled == nil || m.webSearchEnabled()
	byName := make(map[string]tools.ToolMeta, len(metas))
	identities := make(map[string]string, len(metas))
	authorized := make([]string, 0, len(metas))
	for _, meta := range metas {
		if !webEnabled && (meta.Name == webresearch.SearchToolName || meta.Name == webresearch.FetchURLToolName) {
			continue
		}
		id, known := meta.BindingIdentity()
		if !known {
			continue
		}
		byName[meta.Name] = meta
		authorized = append(authorized, meta.Name)
		if id != "" {
			identities[meta.Name] = id
		}
	}
	surf.Authorized = authorized
	surf.Identities = identities
	card := func(name string) turnload.ToolCard {
		return turnload.ToolCard{Name: name, Description: byName[name].Description}
	}
	if !guard.IsCoordinatorProfile(profileID) {
		for _, meta := range metas {
			if _, permitted := byName[meta.Name]; !permitted {
				continue
			}
			if meta.Deferred {
				surf.Loadable = append(surf.Loadable, meta.Name)
				cards = append(cards, card(meta.Name))
			} else {
				surf.Immediate = append(surf.Immediate, meta.Name)
			}
		}
		return surf, cards, nil
	}
	profile := surface.TurnProfile{SurfaceID: surfaceID}
	if sess != nil {
		profile.SessionMode = sess.Mode
	}
	plan, err := surface.CompileToolPlan(profile, rootCount)
	if err != nil {
		return turnload.Surface{}, nil, err
	}
	for _, name := range plan.ImmediateNames() {
		if _, permitted := byName[name]; !permitted {
			continue
		}
		surf.Immediate = append(surf.Immediate, name)
	}
	for _, name := range plan.DeferredNames() {
		if _, permitted := byName[name]; !permitted {
			continue
		}
		surf.Loadable = append(surf.Loadable, name)
		cards = append(cards, card(name))
	}
	if plan.Immediate("request_tools") {
		for _, meta := range metas {
			if _, permitted := byName[meta.Name]; !permitted || !meta.IsMCP() {
				continue
			}
			if meta.AlwaysLoad {
				surf.Immediate = append(surf.Immediate, meta.Name)
			} else {
				surf.Loadable = append(surf.Loadable, meta.Name)
				cards = append(cards, card(meta.Name))
			}
		}
	}
	return surf, cards, nil
}

// Begin ranks tools for a new opening and reconciles visibility on replay.
func (m *Service) Begin(
	ctx context.Context, sess *api.Session, in promptinput.Input, source, history []api.Message, surfaceID, profileID, openingMessageID string,
) (*Decision, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m == nil || m.Ledger == nil || sess == nil {
		return nil, nil
	}
	var workerHost *prompts.HostFacts
	if sess.IsWorkerChild() && m.hostFacts != nil {
		facts, err := m.hostFacts(ctx, sess, profileID)
		if err != nil {
			return nil, err
		}
		workerHost = &facts
		ctx = toolpolicy.WithPythonSource(ctx, facts.PythonSession.Source)
	}
	sessionID := sess.ID
	rootCount, err := m.Workspace.RootCount(ctx, sess)
	if err != nil {
		return nil, err
	}
	surf, cards, err := m.turnToolSets(ctx, sess, profileID, surfaceID, rootCount)
	if err != nil {
		return nil, err
	}
	var availability turnload.RankingFailure
	if !m.Decider().Available() {
		availability = turnload.RankingUnavailable
	}
	request, err := m.ResolvedRequest(ctx, sess)
	if err != nil {
		turnLoadLog.Warn("workflow request unreadable", "session_id", sessionID, "error", err)
		// Without a run binding, only the newly admitted input can identify its turn.
		source = nil
		request = workflowfacts.ResolvedWorkflowRequest{}
	}
	if sess.IsWorkerChild() && in.WorkerJobID == "" && openingMessageID == "" {
		// A reused child cannot infer its job from the previous assignment.
		source = nil
	}
	openingMessageID, text, ok := m.Request(ctx, in, source, openingMessageID, request)
	if !ok {
		m.reconcileVisibility(ctx, sess, openingMessageID, surfaceID, surf, availability)
		return nil, nil
	}
	if sess.IsWorkerChild() {
		text, ok, err = m.WorkerRequest(ctx, sess, in.WorkerJobID, openingMessageID, source)
		if err != nil {
			return nil, err
		}
		if !ok {
			m.beginUndecidedTurn(ctx, sess, surf, openingMessageID)
			m.Ledger.ExposeCatalog(sessionID, availability)
			return nil, nil
		}
	}
	catalog, err := turnload.LoadCatalog()
	if err != nil {
		m.Ledger.ReconcileCatalog(sessionID, openingMessageID, surf, turnload.RankingUnavailable)
		turnLoadLog.Warn("decision catalog unavailable", "error", err)
		return nil, nil
	}
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		m.Ledger.ReconcileCatalog(sessionID, openingMessageID, surf, turnload.RankingUnavailable)
		turnLoadLog.Warn("extension catalog unavailable", "error", err)
		return nil, nil
	}
	host := promptunit.HostWorker
	if guard.IsCoordinatorProfile(profileID) {
		host = promptunit.HostCoordinator
	}
	decision := &Decision{workerHost: workerHost, host: host, catalog: catalog, revision: eff.Revision, started: time.Now()}
	decision.floor = surf.Immediate
	decision.loadable = surf.Loadable
	candidates := turnload.ToolCandidates(cards)
	stateSurface := surfaceID
	if host == promptunit.HostWorker {
		stateSurface = profileID
	}
	epoch := m.HistoryEpoch(ctx, sess)
	decision.state = turnload.State{
		Host:            string(host),
		User:            turnload.BoundUser(text, catalog.State.UserTextChars),
		RootCount:       rootCount,
		Posture:         string(sess.Posture),
		WorkersInFlight: m.implement(ctx, sess).WorkersInFlight,
		Surface:         stateSurface,
		RecentTools:     recentToolNames(history, catalog.State.RecentTools),
		Attachments:     attachmentKinds(in),
		Loaded:          m.Ledger.Needed(sessionID),
	}
	decision.storedUser = decision.state.User
	if m.screenText != nil {
		decision.storedUser = turnload.BoundUser(m.screenText(ctx, sessionID, text), catalog.State.UserTextChars)
	}
	decidedBefore := m.DecidedBefore(ctx, sessionID)
	decision.opening = turnload.TurnOpening{
		OpeningMessageID: openingMessageID,
		Request:          decision.state.User,
		Immediate:        surf.Immediate,
		Loadable:         surf.Loadable,
		Authorized:       surf.Authorized,
		Identities:       surf.Identities,
		Boundary:         m.Boundary(ctx, sess, decidedBefore),
		HistoryEpoch:     epoch,
	}
	decision.hasOpening = true
	finishDeciding := m.beginDeciding(ctx, sess, sessionID, api.TurnLoadTriggerTurn, "")
	m.decideTurn(ctx, sess, profileID, text, decision, candidates)
	finishDeciding()
	m.Ledger.ExposeCatalog(sessionID, decision.ranking.Failure)
	return decision, nil
}

// decideTurn asks the engine for the turn's tools and then its skill. One
// priority hold spans both calls so no generation step runs between them.
func (m *Service) decideTurn(ctx context.Context, sess *api.Session, profileID, text string, decision *Decision, candidates []turnload.Candidate) {
	d := m.Decider()
	release := d.HoldPriority(ctx)
	defer release()
	decision.decision = turnload.Decide(ctx, d, decision.catalog.Turn, decision.state, candidates)
	if m.Ledger != nil && sess != nil && decision.hasOpening {
		m.Ledger.BeginTurn(sess.ID, decision.opening, decision.decision)
	}
	m.selectSkillPreload(ctx, sess, profileID, text, decision)
}

// Finish writes the turn's receipt.
func (m *Service) Finish(ctx context.Context, sess *api.Session, sessionID string, tctx tools.ToolContext, decision *Decision) {
	if m == nil || decision == nil {
		return
	}
	m.renderSkillPreload(ctx, sessionID, tctx, decision)
	receipt := decision.receipt()
	m.recordTurnLoad(ctx, sess, sessionID, receipt)
	attrs := []any{
		"session_id", sessionID,
		"host", decision.host,
		"surface", decision.state.Surface,
		"tools", decision.decision.ToolIDs(),
		"cache", decision.opening.Boundary.Cache,
		"cold_reason", decision.opening.Boundary.Reason,
		"kind", decision.decision.Kind,
		"abstained", decision.decision.Abstained,
		"elapsed_ms", receipt.ElapsedMs,
	}
	if decision.ranking.Failure != "" {
		attrs = append(attrs, "skill_ranking_failure", decision.ranking.Failure)
	}
	turnLoadLog.Info("turn load decided", attrs...)
}

// receipt is the turn's record: the state the engine read, what it answered,
// and the candidates the turn offered it, so a later label reads against the
// options the host actually had.
func (d *Decision) receipt() store.TurnLoadReceipt {
	state := d.state
	state.User = d.storedUser
	receipt := store.TurnLoadReceipt{
		Trigger:         store.TurnLoadTriggerTurn,
		SurfaceID:       d.state.Surface,
		Engine:          transcript.EngineLabel(d.decision.Engine, d.ranking.Engine),
		CatalogRevision: d.revision,
		StateJSON:       marshalJSON(state),
		Decisions: marshalJSON(map[string]any{
			"turn": d.decision, "skills": d.ranking, "preloaded_skill": preloadIdentity(d.preload), "floor": d.floor, "boundary": d.opening.Boundary,
			"candidates": map[string][]string{"loadable": append([]string{}, d.loadable...)},
		}),
		ElapsedMs: time.Since(d.started).Milliseconds(),
		Abstained: d.decision.Abstained && d.ranking.Engine.Name == "",
		Reason:    d.decision.Reason,
	}
	if !receipt.Abstained {
		receipt.Reason = ""
	}
	return receipt
}

// LatestDecision returns the session's latest turn-load receipt; found is
// false before the chat's first receipt.
func (m *Service) LatestDecision(ctx context.Context, sessionID string) (store.TurnLoadReceipt, bool, error) {
	if m == nil || (m.sessionStore == nil || m.compactionStore == nil || m.turnStore == nil) {
		return store.TurnLoadReceipt{}, false, nil
	}
	return m.turnStore.LatestTurnLoadReceipt(ctx, sessionID)
}

// DecidedBefore reports whether the chat recorded a turn decision; receipts
// that only record visibility changes do not count.
func (m *Service) DecidedBefore(ctx context.Context, sessionID string) bool {
	if m == nil || (m.sessionStore == nil || m.compactionStore == nil || m.turnStore == nil) {
		return false
	}
	decided, err := m.turnStore.HasTurnDecision(ctx, sessionID)
	if err != nil {
		turnLoadLog.Warn("turn decisions unreadable", "session_id", sessionID, "error", err)
		return false
	}
	return decided
}

// RecordedStanding returns the standing surface the session's latest
// receipt recorded; found is false before the chat's first receipt.
func (m *Service) RecordedStanding(ctx context.Context, sessionID string) (turnload.Standing, bool) {
	if m == nil || (m.sessionStore == nil || m.compactionStore == nil || m.turnStore == nil) {
		return turnload.Standing{}, false
	}
	receipt, ok, err := m.turnStore.LatestTurnLoadReceipt(ctx, sessionID)
	if err != nil {
		turnLoadLog.Warn("recorded standing surface unreadable", "session_id", sessionID, "error", err)
		return turnload.Standing{}, false
	}
	if !ok {
		return turnload.Standing{}, false
	}
	var standing turnload.Standing
	if json.Unmarshal([]byte(receipt.Standing), &standing) != nil {
		return turnload.Standing{}, true
	}
	return standing, true
}

// FullCatalog is the session visibility state shared by prompt assembly.
func (m *Service) FullCatalog(sessionID string) bool {
	return m != nil && m.Ledger.FullCatalog(sessionID)
}
