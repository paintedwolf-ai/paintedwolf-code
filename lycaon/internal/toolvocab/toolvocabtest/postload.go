package toolvocabtest

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionprofiles "github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/pkg/api"
)

// recordsOperand is how a turn without a renamed namespace addresses the
// session records.
var recordsOperand = recordrelations.QuotedOperand(recordrelations.DefaultNamespace, recordrelations.RecordsName)

func currentCommandReach(auth ActorAuthority, held map[string]bool) toolreach.Request {
	if !held[toolreach.ProgramTool] {
		return toolreach.Offered(nil)
	}
	req := toolreach.Offered([]string{toolreach.ProgramTool})
	if auth.ProgramTable != nil {
		return req.WithProgramTable(auth.ProgramTable)
	}
	progReach := auth.ProgramReach
	if progReach == nil {
		progReach = auth.Reader.CanReachProgram
	}
	return req.WithPrograms(progReach)
}

func effectsAllowMutation(eff toolcontract.CommandEffects) bool {
	mut, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	return err == nil && eff.Allows(mut)
}

func checkAllCommandSegments(vocab *BacktickVocab, reach toolreach.Request, allowMut bool, cmd string) (bool, string) {
	for _, seg := range toolvocab.SplitCommandChain(cmd) {
		first := toolvocab.FirstCommandWord(seg)
		if first == "" || (vocab != nil && !vocab.commands[first]) {
			continue
		}
		if ok, reason := checkSingleCommandSegment(reach, allowMut, seg); !ok {
			return false, reason
		}
	}
	return true, ""
}

var anglePlaceholderRe = regexp.MustCompile(`<[A-Za-z][A-Za-z0-9_.-]*>`)

func checkSingleCommandSegment(reach toolreach.Request, allowMut bool, seg string) (bool, string) {
	if reach.Status(toolreach.ProgramTool) == toolreach.Absent {
		return false, fmt.Sprintf("command invocation %q is uncertified or command tool is not offered", seg)
	}
	header, body, hasHeredoc := toolvocab.SplitHeredoc(seg)
	cleaned := anglePlaceholderRe.ReplaceAllStringFunc(header, func(m string) string {
		switch strings.ToLower(m) {
		case "<number>", "<line>", "<port>", "<count>", "<n>":
			return "1"
		default:
			return "PLACEHOLDER"
		}
	})
	if hasUnquotedOutputRedirect(cleaned) && !allowMut {
		return false, fmt.Sprintf("output redirect in %q requires command mutation", seg)
	}
	words := normalizeProseCommandWords(commandmode.Words(strings.TrimSpace(cleaned)))
	if hasHeredoc && len(words) > 0 && words[0] == "sqlite3" && strings.TrimSpace(body) != "" {
		words = append(words, strings.TrimSpace(body))
	}
	if len(words) == 0 {
		return true, ""
	}
	if len(words) == 1 {
		if !reach.Program(words[0]) {
			return false, fmt.Sprintf("command %q is not admitted on target program surface", words[0])
		}
		return true, ""
	}
	if reach.ProgramInvocation(context.Background(), words...) {
		return true, ""
	}
	if len(words) == 2 && strings.HasPrefix(words[1], "-") {
		if reach.ProgramInvocation(context.Background(), words[0], words[1], "PATTERN") ||
			(words[0] == "sed" && words[1] == "-n" && reach.ProgramInvocation(context.Background(), "sed", "-n", "1,2p", "FILE")) {
			return true, ""
		}
	}
	if len(words) == 3 && words[0] == "git" && words[1] == "-c" && strings.Contains(words[2], "=") {
		if reach.Program("git status") {
			return true, ""
		}
	}
	if words[0] == "fzf" {
		// Prose examples have no ambient FZF_DEFAULT_OPTS / FZF_DEFAULT_OPTS_FILE;
		// classify pure filter/static examples against empty defaults while keeping
		// runtime commandmode.Resolve conservative when env facts are absent.
		if classified, err := commandmode.ClassifyFzfInvocation(words, map[string]string{}, nil, true); err == nil && classified.Known && classified.Mode == commandmode.FzfModeReadOnly && reach.Program("fzf") {
			return true, ""
		}
	}
	if bound, ok := commandmode.Resolve(context.Background(), words); ok {
		return false, fmt.Sprintf("command mode %s[%s] in %q is not admitted", bound.Command, bound.Mode, seg)
	}
	return false, fmt.Sprintf("command invocation %q does not match an admitted command form", seg)
}

// CoordinatorTurnSpec describes inputs for resolving production coordinator turn authority.
type CoordinatorTurnSpec struct {
	Catalog               *extpacks.EffectiveCatalog
	SessionMode           api.SessionMode
	Posture               api.SessionPosture
	SurfaceID             string
	RootCount             int
	HasGit                bool
	WebSearch             bool
	CommandExternalHidden bool
	SpawnAllowlist        []string
	Loaded                map[string]bool
}

// Both sides of a fixture must resolve the same session. A scenario with
// no overrides exercises an agent turn in build posture.
func fixtureSession(mode api.SessionMode, posture api.SessionPosture) (api.SessionMode, api.SessionPosture, error) {
	m, p := api.SessionModeAgent, api.SessionPostureBuild
	if mode != "" {
		m = mode
	}
	if posture != "" {
		p = posture
	}
	if !slices.Contains(api.AllSessionModeValues(), m) || !slices.Contains(api.AllSessionPostureValues(), p) {
		return "", "", fmt.Errorf("invalid fixture mode %q or posture %q", mode, posture)
	}
	return m, p, nil
}

// ResolveCoordinatorTurnAuthority computes production coordinator turn authority,
// including deferred-tool schema projections and typed program admission.
func ResolveCoordinatorTurnAuthority(ctx context.Context, spec CoordinatorTurnSpec) (ActorAuthority, error) {
	eff := spec.Catalog
	if eff == nil {
		var err error
		if eff, err = extpacks.CatalogForConsumers(); err != nil {
			return ActorAuthority{}, err
		}
	}
	mode, posture, err := fixtureSession(spec.SessionMode, spec.Posture)
	if err != nil {
		return ActorAuthority{}, err
	}
	narrowed, schemas, reg, exec, err := buildTurnExecutor(eff, posture, false, spec.CommandExternalHidden)
	if err != nil {
		return ActorAuthority{}, err
	}
	policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
		ToolLister:       exec.Metadata,
		ProjectRootCount: func(context.Context, *api.Session) (int, error) { return spec.RootCount, nil },
	})
	host := prompts.HostFacts{
		Catalog: eff, SessionMode: string(mode), Profiles: narrowed, Schemas: schemas, RootCount: spec.RootCount, FolderDatabase: spec.RootCount > 0,
		HasGit: spec.HasGit, HasAnyGitRoot: spec.HasGit, WebSearch: spec.WebSearch,
		SpawnAllowlist: spec.SpawnAllowlist, CommandExternalHidden: spec.CommandExternalHidden,
		RecordsDatabase: recordsOperand,
	}
	deps := promptloop.ContextDeps{
		Tools:              reg,
		Policy:             policy,
		LoadedTools:        func(string) map[string]bool { return maps.Clone(spec.Loaded) },
		ProjectRootCount:   func(context.Context, *api.Session) (int, error) { return spec.RootCount, nil },
		HostFacts:          func(context.Context, *api.Session, string) (prompts.HostFacts, error) { return host, nil },
		ContextSurfaceDeps: promptloop.ContextSurfaceDeps{WebSearchEnabled: func() bool { return spec.WebSearch }},
	}
	sess := &api.Session{ID: "coord-check", Mode: mode, Posture: posture, AgentType: prompts.CoordinatorProfileID}
	if spec.RootCount > 0 {
		sess.WorkspacePath = "/tmp/proj"
	}
	history := []api.Message{{Role: api.MessageRoleUser, Content: "Inspect state"}}
	runCtx := api.CoordinatorRunContext{AllowedAgents: slices.Clone(spec.SpawnAllowlist)}
	if mode != api.SessionModeAsk && spec.SurfaceID != "" {
		if surface.ResolveTurnProfile(runCtx, sess, history).SurfaceID != spec.SurfaceID {
			runCtx.RunID = "coord-check-run"
			runCtx.WorkflowID = "coord-check-wf"
			runCtx.PhaseCoordinatorSurface = spec.SurfaceID
		}
	}
	var roster *inject.AgentRoster
	if spec.SpawnAllowlist != nil {
		roster = &inject.AgentRoster{Effective: slices.Clone(spec.SpawnAllowlist)}
	}
	frame := inject.CoordinatorTurnFrame{
		RunContext: runCtx,
		Roster:     roster,
		Machine:    inject.Machine{ProfileID: prompts.CoordinatorProfileID},
	}
	turn, err := promptloop.ProjectTurnTools(ctx, deps, sess, history, frame)
	if err != nil {
		return ActorAuthority{}, err
	}
	metas, surfaceID := turn.Metas, turn.SurfaceID
	filter := platform.ToolFilter{ProfileID: prompts.CoordinatorProfileID, SurfaceID: surfaceID, ProjectRootCount: spec.RootCount, RecordsDatabase: recordsOperand}
	progReach, err := exec.Metadata.ProgramReach(ctx, filter)
	if err != nil {
		return ActorAuthority{}, err
	}
	progTable, err := exec.Metadata.ProgramTable(ctx, filter)
	if err != nil {
		return ActorAuthority{}, err
	}
	reader, err := prompts.NewReader(host, turn.Projection(metas))
	if err != nil {
		return ActorAuthority{}, err
	}
	return AuthorityFromReaderAndMetas(reader, progReach, metas, WithProgramTable(progTable), WithPostLoadAuthority(turn.DeferredSchemas, progTable)), nil
}

// ResolveWorkerAuthorityForSession builds the production-projected ActorAuthority
// for a worker agent under the active session mode and posture.
func ResolveWorkerAuthorityForSession(
	ctx context.Context,
	eff *extpacks.EffectiveCatalog,
	sessionMode api.SessionMode,
	posture api.SessionPosture,
	rootCount int,
	hasGit, onWorkerBranch, webSearch, externalHidden bool,
	agentID string,
) (ActorAuthority, error) {
	if eff == nil {
		var err error
		if eff, err = extpacks.CatalogForConsumers(); err != nil {
			return ActorAuthority{}, err
		}
	}
	defs, err := agentdef.LoadEffectiveWithCatalog(eff)
	if err != nil {
		return ActorAuthority{}, err
	}
	var target *agentdef.Profile
	for i := range defs {
		if defs[i].ID == agentID {
			target = &defs[i]
			break
		}
	}
	if target == nil {
		return ActorAuthority{}, fmt.Errorf("worker agent %q not found", agentID)
	}
	askChild := sessionMode == api.SessionModeAsk
	narrowed, schemas, reg, exec, err := buildTurnExecutor(eff, posture, askChild, externalHidden)
	if err != nil {
		return ActorAuthority{}, err
	}
	rc := rootCount
	policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
		ToolLister:       exec.Metadata,
		ProjectRootCount: func(context.Context, *api.Session) (int, error) { return rc, nil },
	})
	host := prompts.HostFacts{
		Catalog: eff, SessionMode: string(sessionMode), Profiles: narrowed, Schemas: schemas, RootCount: rc, FolderDatabase: rc > 0,
		HasGit: hasGit, HasAnyGitRoot: hasGit, OnWorkerBranch: onWorkerBranch,
		WebSearch: webSearch, CommandExternalHidden: externalHidden,
		RecordsDatabase: recordsOperand,
	}
	deps := promptloop.ContextDeps{
		Tools:              reg,
		Policy:             policy,
		LoadedTools:        func(string) map[string]bool { return map[string]bool{} },
		ProjectRootCount:   func(context.Context, *api.Session) (int, error) { return rc, nil },
		HostFacts:          func(context.Context, *api.Session, string) (prompts.HostFacts, error) { return host, nil },
		ContextSurfaceDeps: promptloop.ContextSurfaceDeps{WebSearchEnabled: func() bool { return webSearch }},
	}
	workerSess := &api.Session{ID: "worker-check", ParentSessionID: "coord-check", Mode: sessionMode, Posture: posture, AgentType: target.ID, WorkspacePath: "/tmp/proj"}
	frame := inject.CoordinatorTurnFrame{Machine: inject.Machine{ProfileID: target.ToolProfile}}
	turn, err := promptloop.ProjectTurnTools(ctx, deps, workerSess, nil, frame)
	if err != nil {
		return ActorAuthority{}, err
	}
	metas := turn.Metas
	filter := platform.ToolFilter{ProfileID: target.ToolProfile, ProjectRootCount: rc, RecordsDatabase: recordsOperand,
		RecordTopology: recordrelations.Topology{IsWorker: true}}
	progReach, err := exec.Metadata.ProgramReach(ctx, filter)
	if err != nil {
		return ActorAuthority{}, err
	}
	progTable, err := exec.Metadata.ProgramTable(ctx, filter)
	if err != nil {
		return ActorAuthority{}, err
	}
	reader, err := prompts.NewReader(host, turn.Projection(metas))
	if err != nil {
		return ActorAuthority{}, err
	}
	return AuthorityFromReaderAndMetas(reader, progReach, metas, WithProgramTable(progTable), WithPostLoadAuthority(turn.DeferredSchemas, progTable)), nil
}

func buildTurnExecutor(
	eff *extpacks.EffectiveCatalog,
	posture api.SessionPosture,
	clampReadOnly, externalHidden bool,
) ([]sandbox.ToolProfile, *toolschema.Config, *tools.DefaultRegistry, *toolexecution.Executor, error) {
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	postureReg, err := sessionprofiles.LoadPostureRegistry()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	spec, err := postureReg.Get(posture)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	narrowed, err := narrowPostureProfiles(profiles, spec.CommandEffects, clampReadOnly)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	reg, err := buildCatalogToolRegistry(eff)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	sandboxCfg, err := sandbox.LoadConfig()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	exec := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(
		toolprofiles.NewProfilePolicyEngine(sandbox.NewBoundary(sandboxCfg, narrowed)), settings.NewBypassApprovalGate()), reg, toolprofiles.DefaultToolProfileID)
	exec.Metadata.SetToolSchemas(schemas)
	exec.Metadata.SetCommandExternalHidden(externalHidden)
	return narrowed, schemas, reg, exec, nil
}

func normalizeProseCommandWords(words []string) []string {
	out := make([]string, 0, len(words))
	for _, w := range words {
		if w == "…" || w == "..." {
			continue
		}
		switch w {
		case "A,Bp":
			w = "1,2p"
		case "A,B":
			w = "1,2"
		}
		out = append(out, w)
	}
	return out
}

func hasUnquotedOutputRedirect(seg string) bool {
	found := false
	commandmode.ScanShell(seg, func(at int, role commandmode.ByteRole) {
		if role == commandmode.Plain && seg[at] == '>' &&
			(at == 0 || (seg[at-1] != '-' && seg[at-1] != '=')) && (at+1 >= len(seg) || seg[at+1] != '&') {
			found = true
		}
	})
	return found
}
