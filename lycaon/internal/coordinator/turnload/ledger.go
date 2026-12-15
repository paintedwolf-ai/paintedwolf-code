package turnload

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/pkg/api"
)

// Source says why a tool stands loaded.
type Source string

const (
	// SourcePredicted came from a turn decision.
	SourcePredicted Source = "predicted"
	// SourceRequested came from request_tools.
	SourceRequested Source = "requested"
	// SourceFallback exposes a permitted tool when selection cannot run.
	SourceFallback Source = "fallback"
	// SourceCompanion loaded with another member of its catalog family.
	SourceCompanion Source = "companion"
)

// Load is one tool in a chat's standing set and why it is there.
type Load struct {
	Tool   string  `json:"tool"`
	Source Source  `json:"source"`
	P      float64 `json:"p,omitempty"`
	// Need is the request_tools text that loaded the tool.
	Need string `json:"need,omitempty"`
	// With identifies the family member that caused this load.
	With string `json:"with,omitempty"`
	// Turn is the message that opened the turn the tool joined on.
	Turn string `json:"turn,omitempty"`
	// Identity binds the load to its catalog origin (empty for native tools,
	// "mcp:<source_id>" for MCP tools) so collisions cannot inherit activation.
	Identity string `json:"identity,omitempty"`
}

// Standing is the durable state of a chat's standing surface: the tools the
// host offers beyond the floor, the instruction units it leaves out, and the
// history epoch the current turn opened on. Every receipt carries it, so a
// restart restores the surface the provider last cached.
type Standing struct {
	FullCatalog bool          `json:"full_catalog,omitempty"`
	Skill       *SkillPreload `json:"skill,omitempty"`
	// Pointer is the skill the turn was told about in one line.
	Pointer *SkillRank `json:"pointer,omitempty"`
	// ToolEvent is the loadable tool whose first call already asked for a
	// skill this turn; a turn asks once.
	ToolEvent string `json:"tool_event,omitempty"`
	Tools     []Load `json:"tools"`
	// HistoryEpoch identifies the compaction view the turn's history read.
	HistoryEpoch string `json:"history_epoch,omitempty"`
}

type sessionLoads struct {
	fullCatalog bool
	preload     *SkillPreload
	pointer     *SkillRank
	// request is the current turn's request in its author's words, which a
	// tool event ranks skills against; empty after a restart.
	request string
	// toolEvent names the loadable tool that claimed this turn's skill read.
	toolEvent    string
	restored     bool
	surfaceKnown bool
	immediate    map[string]bool
	loadable     map[string]bool
	authorized   map[string]bool
	identities   map[string]string
	// standing is the durable set of loaded tools across turns and surfaces,
	// including requested tools temporarily on a floor or hidden by a surface.
	standing map[string]Load
	// requested and used are what the chat has shown it needs; the engine
	// reads them as state.
	requested map[string]string
	used      map[string]bool
	epoch     string
	// openingMessageID is the user message that opened the current turn, so
	// every receipt the turn writes names the turn it belongs to.
	openingMessageID string
	// kind is the current turn's decided kind, empty when undecided.
	kind string
	// Decision 003 per-turn warm-standing counters and deferral state.
	turnWarm             bool
	speculativeDecisions int
	explicitExpansions   int
	mandatoryWithdrawals int
	deferredSpeculative  map[string]float64
	changeLog            []StandingChangeEvent
}

const maxStandingChangeEvents = 64

func (s *sessionLoads) appendChange(ev StandingChangeEvent) {
	ev.Tools = append([]string(nil), ev.Tools...)
	s.changeLog = append(s.changeLog, ev)
	if len(s.changeLog) > maxStandingChangeEvents {
		s.changeLog = append([]StandingChangeEvent(nil), s.changeLog[len(s.changeLog)-maxStandingChangeEvents:]...)
	}
}

// WithdrawalReason classifies why a standing tool was mandatorily withdrawn.
type WithdrawalReason string

const (
	WithdrawalUnavailability   WithdrawalReason = "unavailability"
	WithdrawalPolicyRevocation WithdrawalReason = "policy_revocation"
)

// StandingChangeKind names why the standing surface changed or deferred a change.
type StandingChangeKind string

const (
	StandingChangeTurnOpenSpeculative StandingChangeKind = "turn_open_speculative"
	StandingChangeSpeculativeDeferred StandingChangeKind = "speculative_deferred"
	StandingChangeExplicitRequest     StandingChangeKind = "explicit_request_tools"
	StandingChangeMandatoryWithdrawal StandingChangeKind = "mandatory_withdrawal"
	StandingChangeFailover            StandingChangeKind = "route_failover"
)

// StandingChangeEvent records one typed standing-surface decision or withdrawal.
type StandingChangeEvent struct {
	Kind   StandingChangeKind `json:"kind"`
	Turn   string             `json:"turn,omitempty"`
	Tools  []string           `json:"tools,omitempty"`
	Reason string             `json:"reason,omitempty"`
}

// TurnStandingCounters reports independent per-turn counts for Decision 003.
type TurnStandingCounters struct {
	SpeculativeDecisions int
	DeferredSpeculative  int
	ExplicitExpansions   int
	MandatoryWithdrawals int
}

// Ledger holds every session's standing surface: the schema activation store
// request_tools writes and the prompt loop reads. The surface is part of the
// cached prefix, so tools leave only at a cold boundary.
type Ledger struct {
	mu       sync.RWMutex
	sessions map[string]*sessionLoads
}

// NewLedger returns an empty ledger.
func NewLedger() *Ledger {
	return &Ledger{sessions: make(map[string]*sessionLoads)}
}

func (l *Ledger) session(id string) *sessionLoads {
	id = strings.TrimSpace(id)
	s := l.sessions[id]
	if s == nil {
		s = &sessionLoads{
			immediate:  map[string]bool{},
			loadable:   map[string]bool{},
			authorized: map[string]bool{},
			identities: map[string]string{},
			standing:   map[string]Load{},
			requested:  map[string]string{},
			used:       map[string]bool{},
		}
		l.sessions[id] = s
	}
	return s
}

// Active returns the standing tools currently active beyond the turn's floor.
// Standing requests that are temporarily immediate on the current floor or
// temporarily absent from the presentation surface remain in Standing but are
// not returned as active deferred promotions. A restored session confers no
// active authority until a fresh turn opening or catalog reconciliation runs.
func (l *Ledger) Active(sessionID string) map[string]bool {
	if l == nil {
		return nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	s := l.sessions[strings.TrimSpace(sessionID)]
	if s == nil || len(s.standing) == 0 || (s.restored && !s.surfaceKnown) {
		return nil
	}
	out := make(map[string]bool, len(s.standing))
	for name, load := range s.standing {
		if s.surfaceKnown {
			if !s.loadable[name] || !s.authorized[name] || !identityMatches(load, s.identities[name]) {
				continue
			}
		}
		out[name] = true
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Activate records tools request_tools loaded for need; they stand while
// authorized with matching catalog identity.
func (l *Ledger) Activate(sessionID string, names []string, need string) {
	if l == nil || strings.TrimSpace(sessionID) == "" || len(names) == 0 {
		return
	}
	need = strings.TrimSpace(need)
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.session(sessionID)
	var added []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			if s.surfaceKnown && !s.loadable[name] {
				continue
			}
			s.requested[name] = need
			id := strings.TrimSpace(s.identities[name])
			if cur, standing := s.standing[name]; !standing || cur.Source != SourceRequested || cur.Identity != id {
				s.standing[name] = Load{Tool: name, Source: SourceRequested, Need: need, Turn: s.openingMessageID, Identity: id}
				added = append(added, name)
			}
		}
	}
	if len(added) > 0 {
		sort.Strings(added)
		s.explicitExpansions++
		s.appendChange(StandingChangeEvent{
			Kind:   StandingChangeExplicitRequest,
			Turn:   s.openingMessageID,
			Tools:  added,
			Reason: "request_tools",
		})
	}
}

// Use records a tool the chat called.
func (l *Ledger) Use(sessionID, name string) {
	if l == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(name) == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.session(sessionID).used[strings.TrimSpace(name)] = true
}

// Needed lists the tools the chat requested or called, sorted.
func (l *Ledger) Needed(sessionID string) []string {
	if l == nil {
		return nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	s := l.sessions[strings.TrimSpace(sessionID)]
	if s == nil {
		return nil
	}
	seen := make(map[string]bool, len(s.requested)+len(s.used))
	for name := range s.requested {
		seen[name] = true
	}
	for name := range s.used {
		seen[name] = true
	}
	return sortedKeys(seen)
}

// TurnOpening is what the host established before a turn's decision is
// applied.
type TurnOpening struct {
	// OpeningMessageID is the user message that opened the turn.
	OpeningMessageID string
	// Request is the turn's request in its author's words, bounded as the
	// engine reads it.
	Request string
	// Immediate names the policy-filtered tools on this turn's floor.
	Immediate []string
	// Loadable names the policy-filtered tools the turn could load beyond its floor.
	Loadable []string
	// Authorized names every tool currently permitted by session policy.
	// When empty, Immediate union Loadable is treated as authorized.
	Authorized []string
	// Identities maps tool names to their current catalog binding identity.
	Identities map[string]string
	Boundary   Boundary
	// HistoryEpoch identifies the compaction view the turn's history reads.
	HistoryEpoch string
}

// Surface returns the turn's compiled visibility sets.
func (o TurnOpening) Surface() Surface {
	return Surface{
		Immediate:  o.Immediate,
		Loadable:   o.Loadable,
		Authorized: o.Authorized,
		Identities: o.Identities,
	}
}

// open resets the per-turn state every kind of turn shares.
func (s *sessionLoads) open(opening TurnOpening) {
	s.openingMessageID = strings.TrimSpace(opening.OpeningMessageID)
	s.request = strings.TrimSpace(opening.Request)
	s.applySurface(opening.Surface())
	s.epoch = opening.HistoryEpoch
	s.preload = nil
	s.pointer = nil
	s.toolEvent = ""
	s.turnWarm = !opening.Boundary.Cold()
	s.speculativeDecisions = 0
	s.explicitExpansions = 0
	s.mandatoryWithdrawals = 0
}

// BeginTurn applies a turn decision to the standing surface. Tools the chat
// requested stay while authorized with matching identity, even when temporarily
// immediate on the floor or hidden by a presentation surface. Cold, the
// decision replaces predicted tools. Warm, its predictions join the standing
// tools. Abstained, the tools stay.
func (l *Ledger) BeginTurn(sessionID string, opening TurnOpening, decision Decision) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.session(sessionID)
	s.open(opening)
	cold := opening.Boundary.Cold()
	if cold && !decision.Abstained {
		s.fullCatalog = false
	}
	standing := make(map[string]Load, len(s.standing)+len(decision.Tools))
	for name, load := range s.standing {
		if s.retainLoad(name, load, !cold || decision.Abstained) {
			standing[name] = load
		}
	}
	var addedSpec []string
	for tool, p := range decision.Tools {
		if !s.loadable[tool] || !s.authorized[tool] {
			continue
		}
		if _, kept := standing[tool]; !kept {
			standing[tool] = Load{Tool: tool, Source: SourcePredicted, P: p, Turn: s.openingMessageID, Identity: s.identities[tool]}
			addedSpec = append(addedSpec, tool)
		}
	}
	// At turn open, resolve any speculative additions deferred from the prior warm turn.
	if !cold && len(s.deferredSpeculative) > 0 {
		for tool, p := range s.deferredSpeculative {
			if !s.loadable[tool] {
				continue
			}
			if _, kept := standing[tool]; !kept {
				standing[tool] = Load{Tool: tool, Source: SourcePredicted, P: p, Turn: s.openingMessageID, Identity: s.identities[tool]}
				addedSpec = append(addedSpec, tool)
			}
		}
	}
	s.deferredSpeculative = nil
	if len(addedSpec) > 0 {
		sort.Strings(addedSpec)
		s.speculativeDecisions = 1
		s.appendChange(StandingChangeEvent{
			Kind:  StandingChangeTurnOpenSpeculative,
			Turn:  s.openingMessageID,
			Tools: addedSpec,
		})
	} else if !decision.Abstained && len(decision.Tools) > 0 {
		s.speculativeDecisions = 1
	}
	if opening.Boundary.Reason == ColdModelChanged {
		s.appendChange(StandingChangeEvent{
			Kind:   StandingChangeFailover,
			Turn:   s.openingMessageID,
			Reason: string(ColdModelChanged),
		})
	}
	completeFamilies(standing, s.loadable, s.identities, s.openingMessageID)
	s.standing = standing
	s.kind = decision.Kind
	if decision.Failure.RequiresFullCatalog() || s.fullCatalog {
		s.exposeCatalog()
	}
}

// BeginUndecidedTurn opens a turn whose workflow takes no turn decisions. The
// tools the chat requested stay while authorized with matching identity;
// predicted tools leave only at cold boundaries.
func (l *Ledger) BeginUndecidedTurn(sessionID string, opening TurnOpening) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.session(sessionID)
	s.open(opening)
	standing := make(map[string]Load, len(s.standing))
	for name, load := range s.standing {
		if s.retainLoad(name, load, !opening.Boundary.Cold()) {
			standing[name] = load
		}
	}
	completeFamilies(standing, s.loadable, s.identities, s.openingMessageID)
	s.standing = standing
	s.kind = ""
	if s.fullCatalog {
		s.exposeCatalog()
	}
}

// ClaimToolEvent gives one loadable tool's first call the turn's skill read.
// It returns the turn's request when the tool could load on this turn, no
// tool has claimed the turn yet, and no skill is already read; the claim
// holds for the rest of the turn whatever the ranking then decides.
func (l *Ledger) ClaimToolEvent(sessionID, tool string) (request string, ok bool) {
	if l == nil {
		return "", false
	}
	tool = strings.TrimSpace(tool)
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.sessions[strings.TrimSpace(sessionID)]
	if s == nil || tool == "" || s.request == "" || s.toolEvent != "" || s.preload != nil || !s.loadable[tool] {
		return "", false
	}
	s.toolEvent = tool
	return s.request, true
}

// SetPointer records the skill the turn is told about in one line.
func (l *Ledger) SetPointer(sessionID string, pointer *SkillRank) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.session(sessionID).pointer = clonePointer(pointer)
}

// Pointer returns the skill the turn is told about in one line, if any.
func (l *Ledger) Pointer(sessionID string) *SkillRank {
	if l == nil {
		return nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	if s := l.sessions[strings.TrimSpace(sessionID)]; s != nil {
		return clonePointer(s.pointer)
	}
	return nil
}

func clonePointer(p *SkillRank) *SkillRank {
	if p == nil {
		return nil
	}
	copy := *p
	return &copy
}

// TurnMessageID returns the user message that opened the session's current
// turn, or empty before any turn began.
func (l *Ledger) TurnMessageID(sessionID string) string {
	if l == nil {
		return ""
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	if s := l.sessions[strings.TrimSpace(sessionID)]; s != nil {
		return s.openingMessageID
	}
	return ""
}

// TurnKind returns the kind decided for the session's current turn, or empty
// when the turn took no decision or the decision fell below its floor.
func (l *Ledger) TurnKind(sessionID string) string {
	if l == nil {
		return ""
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	if s := l.sessions[strings.TrimSpace(sessionID)]; s != nil {
		return s.kind
	}
	return ""
}

// Loadable reports whether the current turn could load tool beyond its floor.
func (l *Ledger) Loadable(sessionID, tool string) bool {
	if l == nil {
		return false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	s := l.sessions[strings.TrimSpace(sessionID)]
	return s != nil && s.loadable[strings.TrimSpace(tool)]
}

// Standing returns the session's standing surface.
func (l *Ledger) Standing(sessionID string) Standing {
	if l == nil {
		return Standing{}
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	s := l.sessions[strings.TrimSpace(sessionID)]
	if s == nil {
		return Standing{}
	}
	return s.standingRecord()
}

func (s *sessionLoads) standingRecord() Standing {
	tools := make([]Load, 0, len(s.standing))
	for _, load := range s.standing {
		tools = append(tools, load)
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Tool < tools[j].Tool })
	return Standing{FullCatalog: s.fullCatalog, Tools: tools, HistoryEpoch: s.epoch, Skill: clonePreload(s.preload), Pointer: clonePointer(s.pointer), ToolEvent: s.toolEvent}
}

func sortedKeys[V any](set map[string]V) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// Forget drops a session's loads.
func (l *Ledger) Forget(sessionID string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.sessions, strings.TrimSpace(sessionID))
}

// Restore rebuilds a session from its latest receipt's standing surface and
// from what history shows the chat needed. Compacted history is only a
// suffix, so the receipt carries the surface itself.
func (l *Ledger) Restore(sessionID string, recorded Standing, history []api.Message) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	requested, used := replayLoads(history)
	standing := make(map[string]Load, len(recorded.Tools))
	for _, load := range recorded.Tools {
		name := strings.TrimSpace(load.Tool)
		if name == "" || (load.Source != SourcePredicted && load.Source != SourceRequested && load.Source != SourceCompanion && load.Source != SourceFallback) {
			continue
		}
		load.Tool = name
		standing[name] = load
		if load.Source == SourceRequested {
			if _, ok := requested[name]; !ok {
				requested[name] = load.Need
			}
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.session(sessionID)
	s.restored = true
	s.surfaceKnown = false
	s.immediate = map[string]bool{}
	s.loadable = map[string]bool{}
	s.authorized = map[string]bool{}
	s.identities = map[string]string{}
	s.standing = standing
	s.fullCatalog = recorded.FullCatalog
	s.epoch = recorded.HistoryEpoch
	s.preload = clonePreload(recorded.Skill)
	s.pointer = clonePointer(recorded.Pointer)
	s.toolEvent = recorded.ToolEvent
	s.requested = requested
	s.used = used
}

// RequestToolsResult is the request_tools payload the ledger replays.
type RequestToolsResult struct {
	FullCatalog   bool       `json:"full_catalog,omitempty"`
	Need          string     `json:"need"`
	Discovery     *Discovery `json:"discovery,omitempty"`
	Loaded        []string   `json:"loaded"`
	AlreadyLoaded []string   `json:"already_loaded,omitempty"`
	// Nearest names the loaded tools that were the closest matches rather
	// than confident ones; their descriptions decide whether they fit.
	Nearest []string `json:"nearest,omitempty"`
	Note    string   `json:"note,omitempty"`
}

func replayLoads(history []api.Message) (requested map[string]string, used map[string]bool) {
	requested = map[string]string{}
	used = map[string]bool{}
	calls := make(map[string]string)
	for _, message := range history {
		if message.Role == api.MessageRoleAssistant {
			for _, call := range message.ToolCalls {
				calls[call.ID] = message.ID
			}
			continue
		}
		result := message.ToolResult
		if message.Role != api.MessageRoleTool || result == nil || result.Outcome != api.ToolResultOutcomeCompleted {
			continue
		}
		if result.ToolCallID == "" || calls[result.ToolCallID] == "" || calls[result.ToolCallID] != result.AssistantMessageID {
			continue
		}
		if result.Tool != "request_tools" {
			if name := strings.TrimSpace(result.Tool); name != "" {
				used[name] = true
			}
			continue
		}
		receipt := result.Invocation
		if receipt == nil || receipt.Tool != "request_tools" || receipt.Owner != "tool_surface" || receipt.Status != api.InvocationStatusCompleted || !receipt.Invoked {
			continue
		}
		var payload RequestToolsResult
		if json.Unmarshal([]byte(result.Content), &payload) != nil {
			continue
		}
		for _, name := range append(payload.Loaded, payload.AlreadyLoaded...) {
			if name = strings.TrimSpace(name); name != "" {
				requested[name] = strings.TrimSpace(payload.Need)
			}
		}
	}
	return requested, used
}

// AddSpeculative proposes mid-turn speculative tool additions (Decision 003).
// Within a warm turn that has already taken its turn-open speculative decision,
// additions are deferred until the next turn open or cold boundary so the
// standing tool surface stays stable mid-turn.
func (l *Ledger) AddSpeculative(sessionID string, tools map[string]float64) (applied []string, deferred []string) {
	if l == nil || strings.TrimSpace(sessionID) == "" || len(tools) == 0 {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.session(sessionID)
	if s.turnWarm {
		if s.deferredSpeculative == nil {
			s.deferredSpeculative = make(map[string]float64, len(tools))
		}
		for name, p := range tools {
			name = strings.TrimSpace(name)
			if name == "" || !s.loadable[name] {
				continue
			}
			if _, already := s.standing[name]; already {
				continue
			}
			s.deferredSpeculative[name] = p
			deferred = append(deferred, name)
		}
		if len(deferred) > 0 {
			sort.Strings(deferred)
			s.appendChange(StandingChangeEvent{
				Kind:  StandingChangeSpeculativeDeferred,
				Turn:  s.openingMessageID,
				Tools: deferred,
			})
		}
		return nil, append([]string(nil), deferred...)
	}
	for name, p := range tools {
		name = strings.TrimSpace(name)
		if name == "" || !s.loadable[name] {
			continue
		}
		if _, already := s.standing[name]; !already {
			s.standing[name] = Load{Tool: name, Source: SourcePredicted, P: p, Turn: s.openingMessageID, Identity: s.identities[name]}
			applied = append(applied, name)
		}
	}
	if len(applied) > 0 {
		sort.Strings(applied)
		s.speculativeDecisions++
		completeFamilies(s.standing, s.loadable, s.identities, s.openingMessageID)
		s.appendChange(StandingChangeEvent{
			Kind:  StandingChangeTurnOpenSpeculative,
			Turn:  s.openingMessageID,
			Tools: applied,
		})
	}
	return append([]string(nil), applied...), nil
}

// Withdraw immediately removes mandatorily unavailable or policy-revoked tools
// from the standing and loadable sets (Decision 003). Withdrawals take effect
// on the next dispatch even when multiple withdrawals occur in the same warm
// turn, and are counted independently of speculative decisions.
func (l *Ledger) Withdraw(sessionID string, names []string, reason WithdrawalReason) []string {
	if l == nil || strings.TrimSpace(sessionID) == "" || len(names) == 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.session(sessionID)
	s.surfaceKnown = true
	var removed []string
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		delete(s.loadable, name)
		delete(s.authorized, name)
		delete(s.deferredSpeculative, name)
		delete(s.requested, name)
		if _, had := s.standing[name]; had {
			delete(s.standing, name)
			removed = append(removed, name)
		}
	}
	if len(removed) > 0 {
		sort.Strings(removed)
		s.mandatoryWithdrawals++
		s.appendChange(StandingChangeEvent{
			Kind:   StandingChangeMandatoryWithdrawal,
			Turn:   s.openingMessageID,
			Tools:  removed,
			Reason: string(reason),
		})
	}
	return append([]string(nil), removed...)
}

// FailoverModel records a mid-turn provider or model failover (Decision 003).
// Failover opens a cold cache boundary mid-turn without blocking the switch,
// promotes any deferred speculative additions that remain loadable, and records
// a typed StandingChangeFailover event.
func (l *Ledger) FailoverModel(sessionID, fromProvider, fromModel, toProvider, toModel string) []string {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.session(sessionID)
	s.turnWarm = false
	var promoted []string
	if len(s.deferredSpeculative) > 0 {
		for tool, p := range s.deferredSpeculative {
			if s.surfaceKnown && !s.loadable[tool] {
				continue
			}
			if _, already := s.standing[tool]; !already {
				s.standing[tool] = Load{Tool: tool, Source: SourcePredicted, P: p, Turn: s.openingMessageID, Identity: s.identities[tool]}
				promoted = append(promoted, tool)
			}
		}
		s.deferredSpeculative = nil
	}
	if len(promoted) > 0 {
		sort.Strings(promoted)
		s.speculativeDecisions++
		completeFamilies(s.standing, s.loadable, s.identities, s.openingMessageID)
	}
	s.appendChange(StandingChangeEvent{
		Kind:   StandingChangeFailover,
		Turn:   s.openingMessageID,
		Tools:  promoted,
		Reason: string(ColdModelChanged),
	})
	return append([]string(nil), promoted...)
}

// TurnCounters returns independent Decision 003 counts for the current turn.
func (l *Ledger) TurnCounters(sessionID string) TurnStandingCounters {
	if l == nil {
		return TurnStandingCounters{}
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	s := l.sessions[strings.TrimSpace(sessionID)]
	if s == nil {
		return TurnStandingCounters{}
	}
	return TurnStandingCounters{
		SpeculativeDecisions: s.speculativeDecisions,
		DeferredSpeculative:  len(s.deferredSpeculative),
		ExplicitExpansions:   s.explicitExpansions,
		MandatoryWithdrawals: s.mandatoryWithdrawals,
	}
}

// DeferredSpeculative returns sorted tool names deferred from warm turns.
func (l *Ledger) DeferredSpeculative(sessionID string) []string {
	if l == nil {
		return nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	s := l.sessions[strings.TrimSpace(sessionID)]
	if s == nil || len(s.deferredSpeculative) == 0 {
		return nil
	}
	return sortedKeys(s.deferredSpeculative)
}

// ChangeEvents returns a deep-cloned copy of the bounded typed standing-surface
// change events so callers cannot alias internal slices.
func (l *Ledger) ChangeEvents(sessionID string) []StandingChangeEvent {
	if l == nil {
		return nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	s := l.sessions[strings.TrimSpace(sessionID)]
	if s == nil || len(s.changeLog) == 0 {
		return nil
	}
	out := make([]StandingChangeEvent, len(s.changeLog))
	for i, ev := range s.changeLog {
		ev.Tools = append([]string(nil), ev.Tools...)
		out[i] = ev
	}
	return out
}
