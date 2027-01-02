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
	WorkerLeg             bool
	PythonSession         toolcontract.PythonSession
	WebSearch             bool
	ReviewsConfinedWrites bool
	PythonServices        toolcontract.PythonServices
	CommandExternalHidden bool
	ClosedPersonalPlaces  []string
	SessionScratchDir     string
	// SpawnAllowlist is the declared dispatch roster; the reader applies the
	// turn's mode, root and web-search exclusions.
	SpawnAllowlist []string
	// RecordsUnreadable reports a failed read of the session database.
	RecordsUnreadable bool
	// ReviewAssignments are the reviews a worker holds. They decide whether it
	// can have rows of the relations about them.
	ReviewAssignments map[string]bool
	// RecordsDatabase is the quoted command word for the session records.
	RecordsDatabase string
	// FolderDatabase reports that a folder's database can be listed. A folder
	// that is missing or needs approval has none.
	FolderDatabase bool
	// FolderDatabases are the quoted command words for each attached folder's
	// database (e.g. `"$db/<folder>.db"`).
	FolderDatabases []string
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
	// profiles and root count, promotes Offered, nil Offered offers the plan's
	// immediate tools, and the records take the word of an unrenamed namespace.
	Declared bool
	// earlierKinds are kinds of results that earlier requests of this turn could
	// bring: a request that offers fewer tools can still cite them.
	earlierKinds map[string]bool
}

// Reader is an immutable projection of a prompt reader's tool reach and facts.
// A render reads only its view, and bindings that follow from the view's
// catalog and host.
type Reader struct {
	origin      readerOrigin
	bindings    *ReaderBindingSet
	role        string
	view        readerView
	fingerprint string
}

// readerOrigin is what a reader was built from. It serves only to derive other
// readers: the fingerprint does not cover it.
type readerOrigin struct {
	host HostFacts
	turn TurnProjection
}

// readerView is everything a render can learn from a reader. Its fields are
// exported so that the fingerprint covers each of them.
type readerView struct {
	// Catalog is the revision whose vocabulary the bindings carry.
	Catalog     string
	ProfileID   string
	SurfaceID   string
	Host        promptunit.Host
	Mode        string
	Offered     []string
	Requestable []string
	Effects     toolcontract.CommandEffects
	// ReadableTables are the tables the reader can query with sqlite3.
	ReadableTables []string
	// RecordOperations are the record changes the reader can ask for.
	RecordOperations []string
	// RecordReach and RecordServices decide which record statements it can run.
	RecordReach     recordrelations.Reach
	RecordServices  []string
	RecordsDatabase string
	// RecordsUnreadable reports records withheld because of a failed read.
	RecordsUnreadable bool
	// PythonRuntime reports a Python runtime that can open the databases.
	PythonRuntime bool
	Held          map[string]bool
	Reachable     map[string]bool
	Mints         map[string]bool
	Facts         map[string]any
	FactTools     map[string][]string
	Schemas       readerSchemas
}

// readerSchemas are a request's argument schemas by tool. Copies of a reader
// share them, so the fingerprint takes their digest instead of encoding them
// again for each copy.
type readerSchemas struct {
	byTool map[string]map[string]any
	digest string
}

func newReaderSchemas(byTool map[string]map[string]any) (readerSchemas, error) {
	payload, err := json.Marshal(byTool)
	if err != nil {
		return readerSchemas{}, fmt.Errorf("digest argument schemas: %w", err)
	}
	sum := sha256.Sum256(payload)
	return readerSchemas{byTool: byTool, digest: base64.RawURLEncoding.EncodeToString(sum[:])}, nil
}

func (s readerSchemas) MarshalJSON() ([]byte, error) { return json.Marshal(s.digest) }

func (v readerView) fingerprint() (string, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("fingerprint reader %q: %w", v.ProfileID, err)
	}
	sum := sha256.Sum256(payload)
	return base64.RawURLEncoding.EncodeToString(sum[:]), nil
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
	if host.Catalog == nil {
		if host.Catalog, err = extpacks.CatalogForConsumers(); err != nil {
			return Reader{}, fmt.Errorf("reader catalog: %w", err)
		}
	}
	if turn.Declared && !host.RecordsUnreadable && host.RecordsDatabase == "" {
		host.RecordsDatabase = recordrelations.QuotedOperand(recordrelations.DefaultNamespace, recordrelations.RecordsName)
	}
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
	if profile.CommandScope == recordrelations.CommandScopeRecords {
		readOnly, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
		if err != nil {
			return Reader{}, err
		}
		effects = effects.RestrictClasses(readOnly)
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
	loadNativeToolFamilies()
	command := commandEffectFlags(held["command"], effects)
	catalogSchemas, effectiveSchemas := resolveReaderToolSchemas(host, resolved, profile, offered, host.Catalog, command.externalExec)
	role := ReaderRoleWorker
	if hostKind == promptunit.HostCoordinator {
		role = ReaderRoleCoordinator
	}

	retained := resolved
	retained.ProjectedSchemas = nil
	schemas, err := newReaderSchemas(effectiveSchemas)
	if err != nil {
		return Reader{}, err
	}
	view := readerView{
		Catalog:           catalogRevisionKey(host.Catalog),
		ProfileID:         profileID,
		SurfaceID:         surfaceID,
		Host:              hostKind,
		Mode:              mode,
		Offered:           offered,
		Requestable:       requestable,
		Effects:           effects,
		RecordsDatabase:   host.RecordsDatabase,
		RecordsUnreadable: host.RecordsUnreadable,
		RecordServices:    nil, // only for a reader that queries databases
		PythonRuntime:     host.PythonServices.Runtime,
		Held:              held,
		Reachable:         reachable,
		Schemas:           schemas,
	}
	if view.queriesDatabases() {
		view.RecordReach = sandbox.ProfileReach(profile, nil,
			recordrelations.Topology{IsWorker: hostKind == promptunit.HostWorker, ReviewAssignments: host.ReviewAssignments})
		view.RecordServices = slices.Sorted(slices.Values(host.RecordServices))
		if host.RecordsDatabase != "" {
			view.RecordOperations = view.RecordReach.Operations(recordWriteMode(host), func(service string) bool {
				return slices.Contains(view.RecordServices, service)
			})
		}
		view.ReadableTables = readableTables(view.RecordReach, map[recordrelations.Database]bool{
			recordrelations.RootDatabase:    host.FolderDatabase,
			recordrelations.RecordsDatabase: host.RecordsDatabase != "",
		})
	}
	view.Mints = evidenceMints(held, view.ReadableTables)
	maps.Copy(view.Mints, turn.earlierKinds)
	facts, factTools, readerBindings, err := buildReaderFacts(host, resolved, profile, view, commandOnFloor, command, catalogSchemas)
	if err != nil {
		return Reader{}, err
	}
	view.Facts, view.FactTools = facts, factTools
	fingerprint, err := view.fingerprint()
	if err != nil {
		return Reader{}, err
	}
	return Reader{
		origin:      readerOrigin{host: host, turn: retained},
		bindings:    readerBindings,
		role:        role,
		view:        view,
		fingerprint: fingerprint,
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
		if r.origin.turn.Plan.Immediate(name) {
			kept = append(kept, name)
		}
	}
	turn := r.origin.turn
	turn.Plan = toolsurface.Compile(kept, nil)
	turn.Offered = kept
	turn.earlierKinds = maps.Clone(r.view.Mints)
	maps.DeleteFunc(turn.earlierKinds, func(_ string, held bool) bool { return !held })
	turn.Declared = false
	turn.ProjectedSchemas = make(map[string]map[string]any, len(kept))
	for _, name := range kept {
		if schema, ok := r.view.Schemas.byTool[name]; ok {
			turn.ProjectedSchemas[name] = schema
		}
	}
	return NewReader(r.origin.host, turn)
}

// WithoutOfferedTool derives the Reader of the same turn projection with name
// omitted from the offered tool set, keeping the rest of the plan and host
// facts intact.
func (r Reader) WithoutOfferedTool(name string) (Reader, error) {
	if !r.Valid() {
		return Reader{}, fmt.Errorf("remove tool from an unconstructed reader")
	}
	name = strings.TrimSpace(name)
	kept := make([]string, 0, len(r.view.Offered))
	for _, offered := range r.view.Offered {
		if offered != name {
			kept = append(kept, offered)
		}
	}
	turn := r.origin.turn
	turn.Offered = kept
	turn.Declared = false
	turn.ProjectedSchemas = make(map[string]map[string]any, len(kept))
	for _, offered := range kept {
		if schema, ok := r.view.Schemas.byTool[offered]; ok {
			turn.ProjectedSchemas[offered] = schema
		}
	}
	derived, err := NewReader(r.origin.host, turn)
	if err != nil {
		return Reader{}, err
	}
	if caps, ok := r.view.Facts["caps"].(map[string]any); ok {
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

// readerSessionMode resolves the session mode a reader renders under. Missing
// or unknown values are refused at the source rather than defaulted.
func readerSessionMode(raw string) (api.SessionMode, error) {
	mode := api.SessionMode(strings.TrimSpace(raw))
	if mode == "" {
		return "", fmt.Errorf("reader: session mode required")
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
	if profile.CommandScope == recordrelations.CommandScopeRecords {
		maps.Copy(held, toolcontract.NarrowedCommandMarks(held["command"], func(form string) bool {
			_, ok := recordrelations.LookupRecordsCommandForm(form)
			return ok
		}))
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
func (r Reader) Valid() bool { return r.view.ProfileID != "" }

// WithVision returns a copy of r with the model vision capability fact set.
func (r Reader) WithVision(vision bool) Reader {
	facts := maps.Clone(r.view.Facts)
	if r.bindings != nil {
		if err := publishReaderVision(r.bindings, r.role, vision, facts); err != nil {
			panic(err)
		}
	}
	return r.withFacts(facts)
}

// WithWorkspaceRoots returns a copy of r carrying the given workspace_roots
// rows in its fact map.
func (r Reader) WithWorkspaceRoots(rows []map[string]any) Reader {
	facts := maps.Clone(r.view.Facts)
	facts["workspace_roots"] = rows
	return r.withFacts(facts)
}

func (r Reader) withFacts(facts map[string]any) Reader {
	r.view.Facts = facts
	fingerprint, err := r.view.fingerprint()
	if err != nil {
		panic(err)
	}
	r.fingerprint = fingerprint
	return r
}

// ProfileID returns the reader's tool profile ID.
func (r Reader) ProfileID() string { return r.view.ProfileID }

// SurfaceID returns the coordinator surface ID, or "" for worker readers.
func (r Reader) SurfaceID() string { return r.view.SurfaceID }

// RootCount returns the project root count.
func (r Reader) RootCount() int {
	rc, _ := ReaderFactRootCount.Read(r.view.Facts)
	return rc
}

// WebSearch reports whether web search and fetch are enabled.
func (r Reader) WebSearch() bool {
	ws, _ := ReaderFactWebSearchEnabled.Read(r.view.Facts)
	return ws
}

// AskMode reports whether the session only answers questions.
func (r Reader) AskMode() bool {
	mode, _ := ReaderFactSessionMode.Read(r.view.Facts)
	return mode == string(api.SessionModeAsk)
}

// Offered returns the sorted tools offered on this request.
func (r Reader) Offered() []string { return slices.Clone(r.view.Offered) }

// Requestable returns the sorted tools the reader can load on this turn.
func (r Reader) Requestable() []string { return slices.Clone(r.view.Requestable) }

// Effects returns the command effects admitted for this reader.
func (r Reader) Effects() toolcontract.CommandEffects { return r.view.Effects }

// Held returns the tool and command reach set currently held by this reader.
func (r Reader) Held() map[string]bool { return maps.Clone(r.view.Held) }

// Reachable returns the tool and command reach set covering both held and
// requestable tools once loaded.
func (r Reader) Reachable() map[string]bool { return maps.Clone(r.view.Reachable) }

// CanQueryTable reports whether r can query the named table with sqlite3, in
// the session records or in the database of an attached folder.
func (r Reader) CanQueryTable(name string) bool {
	return slices.Contains(r.view.ReadableTables, name)
}

// readableTables lists the tables that reach admits in the databases that the
// session has.
func readableTables(reach recordrelations.Reach, present map[recordrelations.Database]bool) []string {
	var out []string
	for _, t := range recordrelations.QueryTables() {
		if !present[t.Database] {
			continue
		}
		if allowed, _ := reach.CanReadObject(t.Name, t.Database == recordrelations.RootDatabase); allowed {
			out = append(out, t.Name)
		}
	}
	return out
}

// CanRequestHostResources reports whether a projected tool accepts host
// resources.
func (r Reader) CanRequestHostResources() bool {
	tools, _ := r.view.Facts[ReaderFactRunnerHostResourcesTools.Name].([]string)
	return len(tools) > 0
}

// CanWriteRecordRelation reports whether r can run a statement of that form
// which names columns on the record relation. Whose rows it may change is
// decided when it runs.
func (r Reader) CanWriteRecordRelation(name recordrelations.Name, form recordrelations.WriteFormKind, columns ...string) bool {
	if !r.CanQueryTable(string(name)) {
		return false
	}
	mode := recordWriteMode(r.origin.host)
	rel, _ := recordrelations.Lookup(string(name))
	return r.view.RecordReach.MayState(rel, form, columns, mode, func(service string) bool {
		return slices.Contains(r.view.RecordServices, service)
	})
}

// CanChangeRecord reports whether the reader can ask for the record change that
// the operation id names.
func (r Reader) CanChangeRecord(id string) bool {
	return slices.Contains(r.view.RecordOperations, id)
}

// RecordAdmission returns the record reach and turn write policy that this
// reader's statements meet.
func (r Reader) RecordAdmission() (recordrelations.Reach, recordrelations.WriteMode, func(string) bool) {
	services := r.view.RecordServices
	return r.view.RecordReach, recordWriteMode(r.origin.host), func(service string) bool {
		return slices.Contains(services, service)
	}
}

func recordWriteMode(host HostFacts) recordrelations.WriteMode {
	return recordrelations.WriteModeFor(host.SessionMode == string(api.SessionModeAsk))
}

// CanReachProgram reports whether r can execute name as a command program.
func (r Reader) CanReachProgram(name string) bool {
	return toolcontract.CommandLanguageReachable(name, r.view.Held)
}

// Mints returns the evidence-kind reach map for this reader.
func (r Reader) Mints() map[string]bool { return maps.Clone(r.view.Mints) }

// Selection returns the promptunit.Selection for this reader.
func (r Reader) Selection() promptunit.Selection {
	held := make(map[string]bool, len(r.view.Held)+len(r.view.RecordOperations))
	maps.Copy(held, r.view.Held)
	for _, id := range r.view.RecordOperations {
		held[id] = true
	}
	return promptunit.Selection{Host: r.view.Host, Mode: r.view.Mode, Held: held}
}

// Facts returns a copy of the template variable map describing this reader.
func (r Reader) Facts() map[string]any { return maps.Clone(r.view.Facts) }

// Fact returns the reader fact named by key without copying the whole fact map.
// Callers must not mutate returned reference values.
func (r Reader) Fact(key string) (any, bool) {
	v, ok := r.view.Facts[key]
	return v, ok
}

// FactToolDependencies returns a copy of the typed fact-to-offered-tool
// dependencies recorded by the reader's fact producers.
func (r Reader) FactToolDependencies() map[string][]string {
	if len(r.view.FactTools) == 0 {
		return nil
	}
	out := make(map[string][]string, len(r.view.FactTools))
	for key, tools := range r.view.FactTools {
		out[key] = slices.Clone(tools)
	}
	return out
}

// Fingerprint returns a stable digest of everything a render can learn from r.
func (r Reader) Fingerprint() string { return r.fingerprint }

// ProjectedSchema returns the argument schema the request carries for an
// offered tool.
func (r Reader) ProjectedSchema(name string) map[string]any { return r.view.Schemas.byTool[name] }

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
