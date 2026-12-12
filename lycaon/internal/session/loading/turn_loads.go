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
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/promptunit"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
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

func (m *Service) Decider() decide.Decider {
	if m == nil || m.decider == nil {
		return decide.Absent{}
	}
	return m.decider
}

// Decision is what one turn's load decision established.
type Decision struct {
	host       promptunit.Host
	state      turnload.State
	storedUser string
	floor      []string
	loadable   []string
	decision   turnload.Decision
	ranking    turnload.Ranking
	skill      *skills.Skill
	skillScore float64
	preload    *turnload.SkillPreload
	catalog    turnload.Catalog
	revision   string
	started    time.Time
	opening    turnload.TurnOpening
}

// ToolIdentity returns the catalog binding identity for a tool. Native tools
// use an empty identity; MCP tools bind to their provider source ID.
func ToolIdentity(meta tools.ToolMeta) string {
	if !meta.IsMCP() {
		return ""
	}
	if id := strings.TrimSpace(meta.SourceID); id != "" {
		return tools.ToolSourceMCP + ":" + id
	}
	return tools.ToolSourceMCP
}

// turnToolSets lists what a turn offers on every call and what it could load,
// with policy-filtered authorized names, catalog identities, and cards for the
// loadable part.
func (m *Service) turnToolSets(ctx context.Context, sess *api.Session, profileID, surfaceID string, rootCount int) (surf turnload.Surface, cards []turnload.ToolCard) {
	if m == nil || m.policy == nil {
		return turnload.Surface{}, nil
	}
	policy := m.policy()
	if policy == nil {
		return turnload.Surface{}, nil
	}
	listCtx := ctx
	if guard.IsCoordinatorProfile(profileID) && surfaceID != "" {
		listCtx = toolpolicy.WithCoordinatorSurface(ctx, surfaceID)
	}
	metas := policy.ListForPrompt(listCtx, sess, profileID)
	webEnabled := m.webSearchEnabled == nil || m.webSearchEnabled()
	byName := make(map[string]tools.ToolMeta, len(metas))
	identities := make(map[string]string, len(metas))
	authorized := make([]string, 0, len(metas))
	for _, meta := range metas {
		if !webEnabled && (meta.Name == webresearch.SearchToolName || meta.Name == webresearch.FetchURLToolName) {
			continue
		}
		byName[meta.Name] = meta
		authorized = append(authorized, meta.Name)
		if id := ToolIdentity(meta); id != "" {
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
		return surf, cards
	}
	profile := surface.TurnProfile{SurfaceID: surfaceID}
	if sess != nil {
		profile.SessionMode = sess.Mode
	}
	plan, err := surface.CompileToolPlan(profile, rootCount)
	if err != nil {
		return turnload.Surface{}, nil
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
	return surf, cards
}

// Begin runs the turn decision once per human request, or per worker
// leg's brief, when the governing workflow run declares turn decisions, and
// records it on the ledger. A host turn decides only for a request that has
// no decision yet; otherwise it keeps the request's loads. openingMessageID
// names the user message that opened the turn; a continuation passes none and
// the turn keeps the newest user message.
func (m *Service) Begin(
	ctx context.Context, sess *api.Session, sessionID string, in promptinput.Input, history []api.Message, surfaceID, profileID, openingMessageID string,
) *Decision {
	if m == nil || m.Ledger == nil || sess == nil || ctx.Err() != nil {
		return nil
	}
	rootCount := m.Workspace.RootCount(ctx, sess)
	surf, cards := m.turnToolSets(ctx, sess, profileID, surfaceID, rootCount)
	var availability turnload.RankingFailure
	if !m.Decider().Available() {
		availability = turnload.RankingUnavailable
	}
	request, err := m.ResolvedRequest(ctx, sess)
	if err != nil {
		// The turn still decides for its own instruction or the history's newest one.
		turnLoadLog.Warn("workflow request unreadable", "session_id", sessionID, "error", err)
	}
	openingMessageID, text, ok := m.Request(ctx, in, history, openingMessageID, request)
	if !ok {
		opening, _ := RequestOpening(history, request)
		m.reconcileVisibility(ctx, sess, opening, surfaceID, surf, availability)
		return nil
	}
	if sess.IsWorkerChild() {
		text, ok = m.WorkerRequest(sess, in.WorkerJobID, openingMessageID, history)
		if !ok {
			m.beginUndecidedTurn(ctx, sess, history, surfaceID, profileID, openingMessageID)
			m.Ledger.ExposeCatalog(sessionID, availability)
			return nil
		}
	}
	catalog, err := turnload.LoadCatalog()
	if err != nil {
		m.Ledger.ReconcileCatalog(sessionID, surf, turnload.RankingUnavailable)
		turnLoadLog.Warn("decision catalog unavailable", "error", err)
		return nil
	}
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		m.Ledger.ReconcileCatalog(sessionID, surf, turnload.RankingUnavailable)
		turnLoadLog.Warn("extension catalog unavailable", "error", err)
		return nil
	}
	host := promptunit.HostWorker
	if guard.IsCoordinatorProfile(profileID) {
		host = promptunit.HostCoordinator
	}
	decision := &Decision{host: host, catalog: catalog, revision: eff.Revision, started: time.Now()}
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
		Loaded:          neededForTurn(m.Ledger.Needed(sessionID), history, epoch),
	}
	decision.storedUser = decision.state.User
	if m.screenText != nil {
		decision.storedUser = turnload.BoundUser(m.screenText(ctx, sessionID, text), catalog.State.UserTextChars)
	}
	finishDeciding := m.beginDeciding(ctx, sess, sessionID, api.TurnLoadTriggerTurn, "")
	m.decideTurn(ctx, sess, profileID, text, decision, candidates)
	finishDeciding()
	_, found := m.RecordedStanding(ctx, sessionID)
	decision.opening = turnload.TurnOpening{
		OpeningMessageID: openingMessageID,
		Request:          decision.state.User,
		Immediate:        surf.Immediate,
		Loadable:         surf.Loadable,
		Authorized:       surf.Authorized,
		Identities:       surf.Identities,
		Boundary:         m.Boundary(ctx, sess, found),
		HistoryEpoch:     epoch,
	}
	m.Ledger.BeginTurn(sessionID, decision.opening, decision.decision)
	m.Ledger.ExposeCatalog(sessionID, decision.ranking.Failure)
	return decision
}

// decideTurn asks the engine for the turn's tools and then its skill. One
// priority hold spans both calls so no generation step runs between them.
func (m *Service) decideTurn(ctx context.Context, sess *api.Session, profileID, text string, decision *Decision, candidates []turnload.Candidate) {
	d := m.Decider()
	release := d.HoldPriority(ctx)
	defer release()
	decision.decision = turnload.Decide(ctx, d, decision.catalog.Turn, decision.state, candidates)
	m.selectSkillPreload(ctx, sess, profileID, text, decision)
}

// NewestUserMessageID is the id of the last message a person wrote.
func NewestUserMessageID(history []api.Message) string {
	msg, _ := NewestUserInstruction(history)
	return strings.TrimSpace(msg.ID)
}

func nameSet(names []string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			out[name] = true
		}
	}
	return out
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
