package prompts

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/promptunit"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolscope"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// HostFacts are the session facts every Reader for one session shares.
type HostFacts struct {
	// Catalog is the session's captured effective catalog; nil falls back to
	// the current active consumer catalog.
	Catalog     *extpacks.EffectiveCatalog
	SessionMode string
	// Profiles are the session's catalog profiles constrained by its posture.
	Profiles []sandbox.ToolProfile
	Schemas  *toolschema.Config
	// HasGit covers the primary root or the worker branch; HasAnyGitRoot any root.
	RootCount             int
	HasGit                bool
	HasAnyGitRoot         bool
	OnWorkerBranch        bool
	PythonSession         toolcontract.PythonSession
	WebSearch             bool
	ReviewsConfinedWrites bool
	PythonServices        toolcontract.PythonServices
	CommandExternalHidden bool
	SessionScratchDir     string
	// SpawnAllowlist is the declared dispatch roster; the reader applies the
	// turn's lane, mode, root and web-search exclusions.
	SpawnAllowlist []string
	// DeniedRecordKinds holds record kinds denied by policy rules for this session.
	DeniedRecordKinds map[recordrelations.Kind]bool
	// RecordServices names the bound services that apply record writes. A
	// relation whose service is not among them is read-only.
	RecordServices []string
}

// TurnProjection is the tool projection one model request carries.
type TurnProjection struct {
	ProfileID string
	SurfaceID string
	Plan      toolsurface.Plan
	// Offered names the tools on the request; only plan-immediate names count.
	Offered []string
	// ProjectedSchemas are the request's argument schemas, offered and deferred.
	ProjectedSchemas map[string]map[string]any
	// Declared projects the profile's or surface's declared tools for a render
	// without a model request: NewReader compiles the plan from the host's
	// profiles and root count, promotes Offered, and nil Offered offers the
	// plan's immediate tools.
	Declared bool
}

// Reader is an immutable projection of a prompt reader's tool reach and facts.
type Reader struct {
	host        HostFacts
	turn        TurnProjection
	bindings    *ReaderBindingSet
	role        string
	profileID   string
	surfaceID   string
	offered     []string
	requestable []string
	effects     toolcontract.CommandEffects
	recordReach recordrelations.Reach
	held        map[string]bool
	reachable   map[string]bool
	mints       map[string]bool
	selection   promptunit.Selection
	facts       map[string]any
	factTools   map[string][]string
	schemas     map[string]map[string]any
	fingerprint string
}

// NewReader derives a Reader from a session's host facts and one request's
// tool projection.
func NewReader(host HostFacts, turn TurnProjection) (Reader, error) {
	if len(host.Profiles) == 0 {
		return Reader{}, fmt.Errorf("reader requires tool profiles")
	}
	profileID := strings.TrimSpace(turn.ProfileID)
	var profile sandbox.ToolProfile
	for _, p := range host.Profiles {
		if p.ID == profileID {
			profile = p
			break
		}
	}
	if profile.ID == "" {
		return Reader{}, fmt.Errorf("tool profile %q not found", profileID)
	}
	surfaceID := strings.TrimSpace(turn.SurfaceID)
	if surfaceID != "" {
		cat, err := surfacecatalog.Load()
		if err != nil {
			return Reader{}, err
		}
		if _, err := cat.Surface(surfaceID); err != nil {
			return Reader{}, err
		}
	}
	plan, offeredNames, err := resolveTurnPlan(profile, surfaceID, host.RootCount, turn)
	if err != nil {
		return Reader{}, err
	}

	sessionMode, err := readerSessionMode(host.SessionMode)
	if err != nil {
		return Reader{}, err
	}
	host.SessionMode = string(sessionMode)
	resolved := turn
	resolved.ProfileID, resolved.SurfaceID, resolved.Plan, resolved.Offered = profileID, surfaceID, plan, offeredNames

	hostKind := promptunit.HostWorker
	if profileID == CoordinatorProfileID || surfaceID != "" {
		hostKind = promptunit.HostCoordinator
	}
	effects, err := surfacecatalog.AdmittedCommandEffects(host.Profiles, profileID, surfaceID)
	if err != nil {
		return Reader{}, err
	}
	offered, requestable := projectReach(plan, offeredNames, host, profile)
	commandOnFloor := plan.Immediate("command") && slices.Contains(offered, "command")
	if hostKind == promptunit.HostWorker {
		commandOnFloor = slices.Contains(offered, "command") && !profile.ToolDeferred("command")
	}

	// A requestable tool is not held until it loads: copy that names it would
	// name a tool the request does not offer.
	held := readerProfileHeldSet(profile, toolNameSet(offered), effects, host.CommandExternalHidden)
	reachable := held
	if len(requestable) > 0 {
		reachable = readerProfileHeldSet(profile, toolNameSet(slices.Concat(offered, requestable)), effects, host.CommandExternalHidden)
	}
	mode := surfacecatalog.ExecutionMode(surfaceID)
	facts, factTools, effectiveSchemas, readerBindings, err := buildReaderFacts(host, resolved, profile, mode, offered, requestable, commandOnFloor, effects)
	if err != nil {
		return Reader{}, err
	}
	role := ReaderRoleWorker
	if hostKind == promptunit.HostCoordinator {
		role = ReaderRoleCoordinator
	}

	recordReach := sandbox.ProfileReach(profile, nil, host.DeniedRecordKinds, nil,
		recordrelations.Topology{IsWorker: hostKind == promptunit.HostWorker})

	retained := resolved
	retained.ProjectedSchemas = nil
	return Reader{
		host:        host,
		turn:        retained,
		bindings:    readerBindings,
		role:        role,
		profileID:   profileID,
		surfaceID:   surfaceID,
		offered:     offered,
		requestable: requestable,
		effects:     effects,
		recordReach: recordReach,
		held:        held,
		reachable:   reachable,
		mints:       evidenceMints(held),
		selection: promptunit.Selection{
			Host: hostKind,
			Mode: mode,
			Held: held,
		},
		facts:       facts,
		factTools:   factTools,
		schemas:     effectiveSchemas,
		fingerprint: computeReaderFingerprint(hostKind, profile, mode, offered, requestable, commandOnFloor, effects, recordReach, effectiveSchemas, host, resolved),
	}, nil
}

// Restricted derives the Reader of a request that offers only names from r's
// immediate tools, with r's host facts and nothing requestable.
func (r Reader) Restricted(names []string) (Reader, error) {
	if !r.Valid() {
		return Reader{}, fmt.Errorf("restrict an unconstructed reader")
	}
	kept := make([]string, 0, len(names))
	for _, name := range names {
		if r.turn.Plan.Immediate(name) {
			kept = append(kept, name)
		}
	}
	turn := r.turn
	turn.Plan = toolsurface.Compile(kept, nil)
	turn.Offered = kept
	turn.Declared = false
	turn.ProjectedSchemas = make(map[string]map[string]any, len(kept))
	for _, name := range kept {
		if schema, ok := r.schemas[name]; ok {
			turn.ProjectedSchemas[name] = schema
		}
	}
	return NewReader(r.host, turn)
}

// WithoutOfferedTool derives the Reader of the same turn projection with name
// omitted from the offered tool set, keeping the rest of the plan and host
// facts intact.
func (r Reader) WithoutOfferedTool(name string) (Reader, error) {
	if !r.Valid() {
		return Reader{}, fmt.Errorf("remove tool from an unconstructed reader")
	}
	name = strings.TrimSpace(name)
	kept := make([]string, 0, len(r.offered))
	for _, offered := range r.offered {
		if offered != name {
			kept = append(kept, offered)
		}
	}
	turn := r.turn
	turn.Offered = kept
	turn.Declared = false
	turn.ProjectedSchemas = make(map[string]map[string]any, len(kept))
	for _, offered := range kept {
		if schema, ok := r.schemas[offered]; ok {
			turn.ProjectedSchemas[offered] = schema
		}
	}
	derived, err := NewReader(r.host, turn)
	if err != nil {
		return Reader{}, err
	}
	if caps, ok := r.facts["caps"].(map[string]any); ok {
		if vision, ok := caps["vision"].(bool); ok && vision {
			derived = derived.WithVision(true)
		}
	}
	return derived, nil
}

func resolveTurnPlan(profile sandbox.ToolProfile, surfaceID string, rootCount int, turn TurnProjection) (toolsurface.Plan, []string, error) {
	if !turn.Declared {
		if !turn.Plan.Compiled() {
			return toolsurface.Plan{}, nil, fmt.Errorf("reader for %q requires the request's compiled tool plan", profile.ID)
		}
		return turn.Plan, turn.Offered, nil
	}
	var plan toolsurface.Plan
	if surfaceID != "" {
		compiled, err := CompileSurfacePlan(surfaceID, rootCount)
		if err != nil {
			return toolsurface.Plan{}, nil, err
		}
		plan = compiled
	} else {
		var immediate, deferred []string
		for _, name := range visibleToolNames(profile, nil) {
			switch {
			case !profile.ToolAllowed(name):
			case profile.ToolDeferred(name):
				deferred = append(deferred, name)
			default:
				immediate = append(immediate, name)
			}
		}
		plan = toolsurface.Compile(immediate, deferred)
	}
	if turn.Offered == nil {
		return plan, plan.ImmediateNames(), nil
	}
	return plan.Promote(turn.Offered...), turn.Offered, nil
}

// projectReach offers the request's plan-immediate names and makes the plan's
// remaining deferred names requestable, without tools the profile does not
// allow (a surface may list one), research tools when web search is off, or
// catalog tools Ask mode refuses.
func projectReach(plan toolsurface.Plan, names []string, host HostFacts, profile sandbox.ToolProfile) (offered, requestable []string) {
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] || !plan.Immediate(name) {
			continue
		}
		seen[name] = true
		offered = append(offered, name)
	}
	for _, name := range plan.DeferredNames() {
		if seen[name] || !profile.ToolAllowed(name) {
			continue
		}
		if host.SessionMode == string(api.SessionModeAsk) {
			if contract, ok := toolcontract.Lookup(name); ok && !contract.AskAllowed {
				continue
			}
		}
		requestable = append(requestable, name)
	}
	if !host.WebSearch {
		offered = withoutResearchTools(offered)
		requestable = withoutResearchTools(requestable)
	}
	sort.Strings(offered)
	sort.Strings(requestable)
	return offered, requestable
}

// readerSessionMode resolves the session mode a reader renders under. Unset is
// agent, the mode a session has until it declares the ask ceiling; a value
// outside the session-mode vocabulary is refused.
func readerSessionMode(raw string) (api.SessionMode, error) {
	mode := api.SessionMode(strings.TrimSpace(raw))
	if mode == "" {
		return api.SessionModeAgent, nil
	}
	if !slices.Contains(api.AllSessionModeValues(), mode) {
		return "", fmt.Errorf("reader: unknown session mode %q", raw)
	}
	return mode, nil
}

func readerProfileHeldSet(
	profile sandbox.ToolProfile,
	tools map[string]bool,
	effects toolcontract.CommandEffects,
	externalHidden bool,
) map[string]bool {
	held := make(map[string]bool, len(tools)+4)
	for name, ok := range tools {
		if ok {
			held[name] = true
		}
	}
	for mark, ok := range toolcontract.ReachMarks(held["command"], effects) {
		if ok {
			held[mark] = true
		}
	}
	if externalHidden {
		delete(held, toolcontract.ReachCommandExternalExecSelector)
	}
	if len(profile.DenyTools) > 0 {
		for mark, ok := range toolcontract.DeniedCommandMarks(held, effects, profile.ToolDenied) {
			if ok {
				held[mark] = true
			}
		}
	}
	return held
}

// Valid reports whether r was constructed by NewReader.
func (r Reader) Valid() bool { return r.profileID != "" }

// WithVision returns a copy of r with the model vision capability fact set.
func (r Reader) WithVision(vision bool) Reader {
	r.facts = maps.Clone(r.facts)
	if r.bindings != nil {
		if err := publishReaderVision(r.bindings, r.role, vision, r.facts); err != nil {
			panic(err)
		}
	}
	if vision {
		r.fingerprint += ":v1"
	} else {
		r.fingerprint += ":v0"
	}
	return r
}

// WithWorkspaceRoots returns a copy of r carrying the given workspace_roots
// rows in its fact map.
func (r Reader) WithWorkspaceRoots(rows []map[string]any) Reader {
	r.facts = maps.Clone(r.facts)
	r.facts["workspace_roots"] = rows
	return r
}

// ProfileID returns the reader's tool profile ID.
func (r Reader) ProfileID() string { return r.profileID }

// SurfaceID returns the coordinator surface ID, or "" for worker readers.
func (r Reader) SurfaceID() string { return r.surfaceID }

// RootCount returns the project root count.
func (r Reader) RootCount() int {
	rc, _ := ReaderFactRootCount.Read(r.facts)
	return rc
}

// WebSearch reports whether web search and fetch are enabled.
func (r Reader) WebSearch() bool {
	ws, _ := ReaderFactWebSearchEnabled.Read(r.facts)
	return ws
}

// Offered returns the sorted tools offered on this request.
func (r Reader) Offered() []string { return slices.Clone(r.offered) }

// Requestable returns the sorted tools the reader can load on this turn.
func (r Reader) Requestable() []string { return slices.Clone(r.requestable) }

// Effects returns the command effects admitted for this reader.
func (r Reader) Effects() toolcontract.CommandEffects { return r.effects }

// Held returns the tool and command reach set currently held by this reader.
func (r Reader) Held() map[string]bool { return maps.Clone(r.held) }

// Reachable returns the tool and command reach set covering both held and
// requestable tools once loaded.
func (r Reader) Reachable() map[string]bool { return maps.Clone(r.reachable) }

// CanReadRecordRelation reports whether r can read the named typed record
// relation via sqlite3 under its record-kind and command-scope reach.
func (r Reader) CanReadRecordRelation(name recordrelations.Name) bool {
	if !r.Valid() || !r.CanReachProgram("sqlite3") {
		return false
	}
	rel, ok := recordrelations.Lookup(string(name))
	if !ok {
		return false
	}
	allowed, _ := r.recordReach.CanReadObject(string(name), rel.Database == recordrelations.RootDatabase)
	return allowed
}

// CanWriteRecordRelation reports whether r can run a statement of that form
// which names columns on the record relation. Whose rows it may change is
// decided when it runs.
func (r Reader) CanWriteRecordRelation(name recordrelations.Name, form recordrelations.WriteFormKind, columns ...string) bool {
	if !r.CanReadRecordRelation(name) {
		return false
	}
	mode := recordrelations.WriteModeNormal
	if r.host.SessionMode == string(api.SessionModeAsk) {
		mode = recordrelations.WriteModeAsk
	}
	rel, _ := recordrelations.Lookup(string(name))
	return r.recordReach.MayState(rel, form, columns, mode, func(service string) bool {
		return slices.Contains(r.host.RecordServices, service)
	})
}

// CanReachProgram reports whether r can execute name as a command program.
func (r Reader) CanReachProgram(name string) bool {
	return toolcontract.CommandLanguageReachable(name, r.held)
}

// Mints returns the evidence-kind reach map for this reader.
func (r Reader) Mints() map[string]bool { return maps.Clone(r.mints) }

// Selection returns the promptunit.Selection for this reader.
func (r Reader) Selection() promptunit.Selection {
	return promptunit.Selection{
		Host: r.selection.Host,
		Mode: r.selection.Mode,
		Held: maps.Clone(r.selection.Held),
	}
}

// Facts returns a copy of the template variable map describing this reader.
func (r Reader) Facts() map[string]any { return maps.Clone(r.facts) }

// FactToolDependencies returns a copy of the typed fact-to-offered-tool
// dependencies recorded by the reader's fact producers.
func (r Reader) FactToolDependencies() map[string][]string {
	if len(r.factTools) == 0 {
		return nil
	}
	out := make(map[string][]string, len(r.factTools))
	for key, tools := range r.factTools {
		out[key] = slices.Clone(tools)
	}
	return out
}

// Fingerprint returns a stable digest of the reader's inputs and derived reach.
func (r Reader) Fingerprint() string { return r.fingerprint }

// ProjectedSchema returns the argument schema the request carries for an
// offered tool.
func (r Reader) ProjectedSchema(name string) map[string]any { return r.schemas[name] }

func computeReaderFingerprint(
	hostKind promptunit.Host,
	profile sandbox.ToolProfile,
	mode string,
	offered, requestable []string,
	commandOnFloor bool,
	effects toolcontract.CommandEffects,
	recordReach recordrelations.Reach,
	effectiveSchemas map[string]map[string]any,
	host HostFacts,
	turn TurnProjection,
) string {
	payload, err := json.Marshal(struct {
		Host                   promptunit.Host
		ProfileID              string
		SurfaceID              string
		Mode                   string
		SessionMode            string
		Offered                []string
		Requestable            []string
		DenyTools              []string
		RecordKinds            map[recordrelations.Kind]bool
		RecordWriteKinds       map[recordrelations.Kind]bool
		AllowedRecordWrites    map[string]bool
		DeniedRecordWrites     map[string]bool
		DeniedRecordKinds      map[recordrelations.Kind]bool
		RecordServices         []string
		WaitConditions         []string
		ExplicitProjected      bool
		ProjectedSchemasDigest map[string]string
		CommandOnFloor         bool
		Effects                uint8
		RootCount              int
		HasGit                 bool
		HasAnyGitRoot          bool
		OnWorkerBranch         bool
		PythonSession          toolcontract.PythonSession
		WebSearch              bool
		PythonServices         toolcontract.PythonServices
		SpawnAllowlist         []string
		ReviewsConfinedWrites  bool
		CommandExternalHidden  bool
		SessionScratchDir      string
	}{
		Host:                   hostKind,
		ProfileID:              turn.ProfileID,
		SurfaceID:              turn.SurfaceID,
		Mode:                   mode,
		SessionMode:            host.SessionMode,
		Offered:                offered,
		Requestable:            requestable,
		DenyTools:              normalizedSortedStrings(profile.DenyTools),
		RecordKinds:            recordReach.Kinds,
		RecordWriteKinds:       recordReach.WriteKinds,
		AllowedRecordWrites:    recordReach.AllowedWriteOperations,
		DeniedRecordWrites:     recordReach.DeniedWriteOperations,
		DeniedRecordKinds:      recordReach.DeniedKinds,
		RecordServices:         normalizedSortedStrings(host.RecordServices),
		WaitConditions:         normalizedSortedStrings(profile.WaitConditions),
		ExplicitProjected:      turn.ProjectedSchemas != nil,
		ProjectedSchemasDigest: projectedSchemasDigest(offered, effectiveSchemas),
		CommandOnFloor:         commandOnFloor,
		Effects:                uint8(effects),
		RootCount:              host.RootCount,
		HasGit:                 host.HasGit,
		HasAnyGitRoot:          host.HasGit || host.HasAnyGitRoot,
		OnWorkerBranch:         host.OnWorkerBranch,
		PythonSession:          host.PythonSession,
		WebSearch:              host.WebSearch,
		PythonServices:         host.PythonServices,
		SpawnAllowlist:         normalizedSortedStrings(host.SpawnAllowlist),
		ReviewsConfinedWrites:  host.ReviewsConfinedWrites,
		CommandExternalHidden:  host.CommandExternalHidden,
		SessionScratchDir:      strings.TrimSpace(host.SessionScratchDir),
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(payload)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func projectedSchemasDigest(offered []string, effective map[string]map[string]any) map[string]string {
	if len(effective) == 0 {
		return nil
	}
	out := make(map[string]string, len(offered))
	for _, name := range offered {
		if schema, ok := effective[name]; ok && schema != nil {
			raw, err := json.Marshal(schema)
			if err != nil {
				continue
			}
			sum := sha256.Sum256(raw)
			out[name] = base64.RawURLEncoding.EncodeToString(sum[:])
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizedSortedStrings(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// CompileSurfacePlan resolves a coordinator surface's floor as immediate and
// loadable tools as deferred at rootCount.
func CompileSurfacePlan(surfaceID string, rootCount int) (toolsurface.Plan, error) {
	cat, err := surfacecatalog.Load()
	if err != nil {
		return toolsurface.Plan{}, err
	}
	row, err := cat.Surface(surfaceID)
	if err != nil {
		return toolsurface.Plan{}, err
	}
	floor, err := filterToolsForRootCount(row.FloorTools(), rootCount)
	if err != nil {
		return toolsurface.Plan{}, err
	}
	loadable, err := filterToolsForRootCount(row.LoadableTools(), rootCount)
	if err != nil {
		return toolsurface.Plan{}, err
	}
	return toolsurface.Compile(floor, loadable), nil
}

func filterToolsForRootCount(tools []string, rootCount int) ([]string, error) {
	if rootCount != 0 {
		return slices.Clone(tools), nil
	}
	if _, err := toolscope.NoFolderAllowlist(); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(tools))
	for _, name := range tools {
		if toolscope.AllowedWithNoFolder(name) {
			out = append(out, name)
		}
	}
	return out, nil
}
