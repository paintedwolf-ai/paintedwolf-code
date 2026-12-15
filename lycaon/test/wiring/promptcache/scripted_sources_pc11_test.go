package promptcache

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/agentpolicy"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/capability"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionprofiles "github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
	"gopkg.in/yaml.v3"
)

func pc11CountShippedFiles(counter promptcachesim.UnitCounter, relPaths ...string) (int, error) {
	total := 0
	for _, rel := range relPaths {
		raw, err := config.Read(config.Rel(rel))
		if err != nil {
			return 0, fmt.Errorf("read shipped prompt %q: %w", rel, err)
		}
		n, err := counter.Count(string(raw))
		if err != nil {
			return 0, fmt.Errorf("count shipped prompt %q: %w", rel, err)
		}
		total += n
	}
	return total, nil
}

type pc11RawSurfaceDef struct {
	Floor []string `yaml:"floor"`
}

type pc11RawToolProfile struct {
	Tools map[string]any `yaml:"tools"`
}

func pc11LoadSurfaceFloorTools(surfaceID string) ([]string, error) {
	surfRaw, err := config.Read(config.Rel("packs/painted-wolf/platform/host/coordinator-surfaces.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read coordinator-surfaces.yaml: %w", err)
	}
	var surfaces map[string]pc11RawSurfaceDef
	if err := yaml.Unmarshal(surfRaw, &surfaces); err != nil {
		return nil, fmt.Errorf("decode coordinator-surfaces.yaml: %w", err)
	}
	floorTools := surfaces[surfaceID].Floor
	if len(floorTools) == 0 {
		return nil, fmt.Errorf("coordinator-surfaces.yaml missing %s floor list", surfaceID)
	}
	return floorTools, nil
}

func pc11LoadActiveToolLists() (askTools, buildTools, parkTools, workerTools []string, err error) {
	surfRaw, err := config.Read(config.Rel("packs/painted-wolf/platform/host/coordinator-surfaces.yaml"))
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("read coordinator-surfaces.yaml: %w", err)
	}
	var surfaces map[string]pc11RawSurfaceDef
	if err := yaml.Unmarshal(surfRaw, &surfaces); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("decode coordinator-surfaces.yaml: %w", err)
	}
	askTools = surfaces["observe_investigate"].Floor
	buildTools = surfaces["implement_investigate"].Floor
	parkTools = surfaces["implement_park"].Floor
	if len(askTools) == 0 || len(buildTools) == 0 || len(parkTools) == 0 {
		return nil, nil, nil, nil, fmt.Errorf("coordinator-surfaces.yaml missing required floor lists (ask=%d build=%d park=%d)",
			len(askTools), len(buildTools), len(parkTools))
	}

	profRaw, err := config.Read(config.Rel("packs/painted-wolf/platform/tools/profiles/explore_readonly.yaml"))
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("read explore_readonly.yaml: %w", err)
	}
	var prof pc11RawToolProfile
	if err := yaml.Unmarshal(profRaw, &prof); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("decode explore_readonly.yaml: %w", err)
	}
	for name, val := range prof.Tools {
		if s, ok := val.(string); ok && s == "sticky" {
			workerTools = append(workerTools, name)
		}
	}
	sort.Strings(workerTools)
	if len(workerTools) == 0 {
		return nil, nil, nil, nil, fmt.Errorf("explore_readonly.yaml missing sticky worker tools")
	}
	return askTools, buildTools, parkTools, workerTools, nil
}


// pc11ConstrainSessionProfiles applies the host's session posture and mode
// command_effects narrowing (internal/session/profiles/command_effects.go:54-73):
// in Ask mode every profile's CommandEffects is intersected with read_only.
func pc11ConstrainSessionProfiles(profiles []sandbox.ToolProfile, askMode bool) ([]sandbox.ToolProfile, error) {
	out := slices.Clone(profiles)
	if !askMode {
		return out, nil
	}
	readOnly, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	if err != nil {
		return nil, fmt.Errorf("construct read-only command effects: %w", err)
	}
	for i := range out {
		out[i].CommandEffects &= readOnly
	}
	return out, nil
}

// pc11ProfileByID looks up profileID in the shipped tool profiles.
func pc11ProfileByID(profiles []sandbox.ToolProfile, profileID string) (sandbox.ToolProfile, bool) {
	for _, p := range profiles {
		if p.ID == profileID {
			return p, true
		}
	}
	return sandbox.ToolProfile{}, false
}

// pc11ProjectToolMetas applies host Ask/Build tool clamping and profile-specific
// schema projection (ask_tool_plan.go:42, executor_tool_metadata.go:108-205,
// toolschema/projection.go:96-125, tools.ProjectProviderToolMeta) and returns
// both the ordered provider ToolMetas and the ProjectedSchemas map for
// prompts.TurnProjection (preparation.go:29-52).
func pc11ProjectToolMetas(
	catalog *toolschema.Config,
	profiles []sandbox.ToolProfile,
	profileID string,
	names []string,
	askMode bool,
) ([]tools.ToolMeta, map[string]map[string]any, error) {
	constrained, err := pc11ConstrainSessionProfiles(profiles, askMode)
	if err != nil {
		return nil, nil, err
	}
	prof, ok := pc11ProfileByID(constrained, profileID)
	if !ok {
		return nil, nil, fmt.Errorf("tool profile %q not found in shipped profiles", profileID)
	}
	extExecEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandExternalExec)
	if err != nil {
		return nil, nil, fmt.Errorf("construct external_exec command effects: %w", err)
	}
	watchConditions := slices.Clone(prof.WatchConditions)
	waitConditions := slices.Clone(prof.WaitConditions)
	// executor_tool_metadata.go:160-166,206-222 (ProfileCanPark / toolVisibleForFilter):
	// checks profile visibility (allowed and not denied) plus wait_conditions
	// (process_done) via toolschema.CanParkCommand.
	profileHasWait := !slices.Contains(prof.DenyTools, "wait") && (prof.Tools["wait"] || prof.StickyTools["wait"] || prof.DeferredTools["wait"])
	hasProgress := !askMode && slices.Contains(names, "update_progress")
	canPark := toolschema.CanParkCommand(profileID, profileHasWait, waitConditions)
	opts := toolschema.ProjectOptions{
		CommandReadOnly:     askMode || !prof.CommandEffects.Allows(extExecEffects),
		CommandHideProgress: !hasProgress,
		AskMode:             askMode,
	}
	var unresolved []string
	metas := make([]tools.ToolMeta, 0, len(names))
	projected := make(map[string]map[string]any, len(names))
	for _, name := range names {
		meta, ok := catalog.ToolMeta(name)
		if !ok {
			unresolved = append(unresolved, name)
			continue
		}
		// worker_tool_plan.go:178-182 & surface/profile.go:370-373: Ask mode clamps
		// to AllowedInAsk and, when no workflow is active, removes both ask_user
		// and update_progress (progress.AuthoringToolID).
		if askMode && (!tools.AllowedInAsk(tools.ToolMeta{Name: meta.Name}) || meta.Name == "ask_user" || meta.Name == progress.AuthoringToolID) {
			continue
		}
		desc := meta.Description
		rawArgs := meta.ArgsSchema
		switch meta.Name {
		case "command":
			// BuildForTestAt never calls SetCommandExternalHidden(true).
			projectedMeta := toolexecution.ProjectCommandMeta(tools.ToolMeta{
				Name:               meta.Name,
				Description:        meta.Description,
				DescriptionEffects: meta.DescriptionEffects,
				ArgsSchema:         meta.ArgsSchema,
			}, prof.CommandEffects, false)
			desc = projectedMeta.Description
			rawArgs = projectedMeta.ArgsSchema
			if !canPark {
				rawArgs = toolschema.PruneCommandParkSchema(rawArgs)
			}
		case "wait":
			if len(waitConditions) > 0 {
				rawArgs = toolschema.NarrowToolSchema("wait", rawArgs, toolschema.ProjectOptions{
					PruneWaitConditions: true,
					WaitConditions:      waitConditions,
				})
			}
		case "watch":
			if len(watchConditions) > 0 {
				rawArgs = toolschema.PruneWaitConditionSchema(rawArgs, watchConditions)
			} else {
				rawArgs = jsonvalue.CloneMap(rawArgs)
			}
			// executor_tool_metadata.go:181-187 (pruneWatchSchema): non-coordinator
			// profiles restrict watch delivery to ["collect"] and omit standing.
			if profileID != prompts.CoordinatorProfileID {
				if properties, ok := rawArgs["properties"].(map[string]any); ok {
					if delivery, ok := properties["delivery"].(map[string]any); ok {
						delivery["enum"] = []any{"collect"}
					}
					delete(properties, "standing")
				}
			}
		case "watch_control":
			// executor_tool_metadata.go:194-205 (pruneWatchControlSchema): deep-clone
			// before mutating so catalog.ToolMeta's map is never aliased or mutated.
			if profileID != prompts.CoordinatorProfileID {
				rawArgs = jsonvalue.CloneMap(rawArgs)
				if properties, ok := rawArgs["properties"].(map[string]any); ok {
					if delivery, ok := properties["delivery"].(map[string]any); ok {
						delivery["enum"] = []any{"collect"}
					}
				}
			}
		}
		projArgs := toolschema.ProjectToolArgsSchema(meta.Name, rawArgs, opts)
		provMeta := tools.ProjectProviderToolMeta(tools.ToolMeta{
			Name:        meta.Name,
			Description: desc,
			ArgsSchema:  projArgs,
		})
		metas = append(metas, provMeta)
		if provMeta.ArgsSchema != nil {
			projected[provMeta.Name] = provMeta.ArgsSchema
		}
	}
	if len(unresolved) > 0 {
		return nil, nil, fmt.Errorf("unresolved tool schema(s) in bundled catalog: %v", unresolved)
	}
	return metas, projected, nil
}

// pc11CountProjectedToolSchemas applies host Ask/Build tool clamping for the
// coordinator profile and returns wire, fit, and OpenAI wrapper counts.
func pc11CountProjectedToolSchemas(
	catalog *toolschema.Config,
	counter promptcachesim.UnitCounter,
	names []string,
	askMode bool,
) (wireTokens, fitTokens, oaiDelta int, err error) {
	return pc11CountProjectedToolSchemasForProfile(catalog, counter, prompts.CoordinatorProfileID, names, askMode)
}

func pc11CountProjectedToolSchemasForProfile(
	catalog *toolschema.Config,
	counter promptcachesim.UnitCounter,
	profileID string,
	names []string,
	askMode bool,
) (wireTokens, fitTokens, oaiDelta int, err error) {
	toolProfiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return 0, 0, 0, fmt.Errorf("load tool profiles: %w", err)
	}
	metas, _, err := pc11ProjectToolMetas(catalog, toolProfiles, profileID, names, askMode)
	if err != nil {
		return 0, 0, 0, err
	}
	type anthropicToolWire struct {
		Name        string         `json:"name"`
		Description string         `json:"description,omitempty"`
		InputSchema map[string]any `json:"input_schema,omitempty"`
	}
	type openAIToolFnWire struct {
		Name        string         `json:"name"`
		Description string         `json:"description,omitempty"`
		Parameters  map[string]any `json:"parameters,omitempty"`
	}
	type openAIToolWire struct {
		Type     string           `json:"type"`
		Function openAIToolFnWire `json:"function"`
	}
	for _, provMeta := range metas {
		// wire_anthropic.go:68-72: exact struct field order (name, description, input_schema).
		raw, mErr := json.Marshal(anthropicToolWire{
			Name:        provMeta.Name,
			Description: provMeta.Description,
			InputSchema: provMeta.ArgsSchema,
		})
		if mErr != nil {
			return 0, 0, 0, fmt.Errorf("marshal projected tool schema %q: %w", provMeta.Name, mErr)
		}
		nWire, cErr := counter.Count(string(raw))
		if cErr != nil {
			return 0, 0, 0, fmt.Errorf("count projected tool schema %q: %w", provMeta.Name, cErr)
		}
		wireTokens += nWire

		// modelcall/request_budget.go:61-65: name + description + 16 + marshaled args.
		argsBytes, aErr := json.Marshal(provMeta.ArgsSchema)
		if aErr != nil {
			return 0, 0, 0, fmt.Errorf("marshal projected args schema %q: %w", provMeta.Name, aErr)
		}
		fitTokens += tokenest.EstimateDefault(provMeta.Name) + tokenest.EstimateDefault(provMeta.Description) + 16 + tokenest.EstimateDefault(string(argsBytes))

		// wire_openai.go:88: exact struct field order (type, function.{name,description,parameters}).
		wrapped, wErr := json.Marshal(openAIToolWire{
			Type: "function",
			Function: openAIToolFnWire{
				Name:        provMeta.Name,
				Description: provMeta.Description,
				Parameters:  provMeta.ArgsSchema,
			},
		})
		if wErr != nil {
			return 0, 0, 0, fmt.Errorf("marshal openai tool schema %q: %w", provMeta.Name, wErr)
		}
		nWrap, wrapErr := counter.Count(string(wrapped))
		if wrapErr != nil {
			return 0, 0, 0, fmt.Errorf("count openai tool schema %q: %w", provMeta.Name, wrapErr)
		}
		if nWrap > nWire {
			oaiDelta += nWrap - nWire
		}
	}
	return wireTokens, fitTokens, oaiDelta, nil
}

var (
	pc11RecallReachOnce sync.Once
	pc11RecallReachVal  toolreach.Request
	pc11RecallReachErr  error
)

// pc11RecallToolReach returns a cached toolreach.Request for the offered recall
// tool carrying its projected bundled schema so guidance templates enable
// can_recall_query, can_recall_history, and can_recall_history_record
// (compaction_summary.go:141-145, compaction/continuation-record.md:23,30).
func pc11RecallToolReach() (toolreach.Request, error) {
	pc11RecallReachOnce.Do(func() {
		catalog, err := toolschema.LoadBundled()
		if err != nil {
			pc11RecallReachErr = fmt.Errorf("load bundled tool schemas for recall reach: %w", err)
			return
		}
		meta, ok := catalog.ToolMeta("recall")
		if !ok {
			pc11RecallReachErr = fmt.Errorf("bundled tool catalog missing recall schema")
			return
		}
		proj := toolschema.ProjectToolArgsSchema("recall", meta.ArgsSchema, toolschema.ProjectOptions{})
		pc11RecallReachVal = toolreach.Offered([]string{"recall"}).WithSchemas(map[string]map[string]any{"recall": proj})
	})
	return pc11RecallReachVal, pc11RecallReachErr
}

// pc11RenderScriptedCompactionReplacement independently renders the 2-row
// compaction replacement (checkpoint bridge + compaction.RenderContinuation,
// compactor.go:142-175,212-214, session_reduction.go:54-64,143-173,
// continuation_render.go:15-23) strictly from the actual dropped scripted turns
// and any prior continuation — zero fabricated summary prose or truncated counts.
func pc11RenderScriptedCompactionReplacement(
	windowTokens int,
	prior *messageview.Continuation,
	dropped []pc11HistTurn,
	counter promptcachesim.UnitCounter,
) (next *messageview.Continuation, bindingTok, fitBindingTok, wireTok int, err error) {
	const checkpointBridge = "Prior conversation compacted. Continuation context follows."
	record := &messageview.Continuation{
		Format: messageview.ContinuationFormat,
		Window: windowTokens,
		Reason: "summarized",
	}
	if prior != nil {
		record.ThroughOrd = prior.ThroughOrd
		record.RemovedRows = prior.RemovedRows
		record.RecordedRows = prior.RecordedRows
		record.SummaryThroughOrd = prior.SummaryThroughOrd
		record.Sources = append(record.Sources, prior.Sources...)
	}
	for _, t := range dropped {
		if t.isSummary {
			continue
		}
		hiOrd := int64(t.startOrd + max(1, t.rows) - 1)
		if hiOrd > record.ThroughOrd {
			record.ThroughOrd = hiOrd
		}
		record.RemovedRows += t.rows
		if t.readIdx > 0 {
			modNum := t.modIdx
			if modNum <= 0 {
				modNum = t.readIdx
			}
			// summary_pages.go:141-157 emits one ContinuationSource per canonical
			// removed row: assistant tool_call row (Tool="command", no handles)
			// followed by tool result row (Tool="command", Handles + Execution).
			asstOrd := int64(t.startOrd)
			if asstOrd > 0 && asstOrd < hiOrd {
				record.Sources = append(record.Sources, messageview.ContinuationSource{
					MessageID:   fmt.Sprintf("00000000-0000-4000-8000-%012d", asstOrd),
					Ord:         asstOrd,
					Tool:        "command",
					Disposition: "reference",
					Tokens:      tokenest.EstimateDefault("command") + tokenest.EstimateDefault(fmt.Sprintf(`{"command":"cat pkg/mod%03d.go"}`, modNum)),
				})
			}
			exitZero := 0
			src := messageview.ContinuationSource{
				MessageID:   fmt.Sprintf("00000000-0000-4000-8000-%012d", hiOrd),
				Ord:         hiOrd,
				Command:     fmt.Sprintf("cat pkg/mod%03d.go", modNum),
				Tool:        "command",
				Handles:     []string{fmt.Sprintf("read#%d", t.readIdx), fmt.Sprintf("command#%d", t.readIdx)},
				Disposition: "reference",
				Tokens:      t.driverTokens(),
				Execution: &messageview.ContinuationExecution{
					CallID:        pc11HostToolCallID(t.readIdx),
					Outcome:       string(api.ToolResultOutcomeCompleted),
					Status:        string(api.InvocationStatusCompleted),
					Invoked:       true,
					SourceVerdict: api.SourceVerdictPassed,
					ProgramState:  "completed",
					ExitCode:      &exitZero,
				},
			}
			record.Sources = append(record.Sources, src)
			if prior == nil || hiOrd > prior.ThroughOrd {
				record.RecordedRows++
			}
		}
	}
	if record.SummaryThroughOrd < record.ThroughOrd {
		record.Reason = "references_only"
	}
	// Background compaction is triggered via ScheduleChunks from
	// internal/session/promptsource/tools.go:108 and
	// internal/session/turnexecution/run.go:320 (both passing turn ctx without
	// toolreach.WithRequest) -> compaction.go:294 -> history/runner.go:50
	// (context.WithoutCancel preserves that bare ctx) -> session_reduction.go:58,
	// so persisted view canonical EstimateMessagesTokens (compaction.go:76,116)
	// measures the schema-less render. By contrast, request_fit.go:45 attaches
	// toolreach.WithRequest(ctx, requestReachFromCompletionRequest(req)) before
	// foreground ApplyView (projection.go:271-278), which re-renders
	// view.Continuation with projected recall schemas (pc11RecallToolReach) for
	// request_fit, turn_request, and wire billing.
	renderedBg, err := compaction.RenderContinuation(context.Background(), record, true, 0)
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("render scripted background continuation: %w", err)
	}
	bindingTok = tokenest.EstimateDefault(checkpointBridge) + tokenest.EstimateDefault(renderedBg)
	recallReach, err := pc11RecallToolReach()
	if err != nil {
		return nil, 0, 0, 0, err
	}
	renderCtx := toolreach.WithRequest(context.Background(), recallReach)
	rendered, err := compaction.RenderContinuation(renderCtx, record, true, 0)
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("render scripted foreground continuation: %w", err)
	}
	// ApplyView (request_fit.go:78, projection.go:271-278) runs after
	// assembly/engine.go:352 (transcript.ProjectFor), so foreground request_fit
	// and turn_request.go:184 see unprojected checkpointBridge + rendered
	// continuation (fitBindingTok). Right before wire send, internal/llm/registry.go:451
	// runs transcript.Project(req.Messages), which projects ckptMsg and summaryMsg
	// for provider wire serialization and fixture usage accounting (wireTok).
	fitBindingTok = tokenest.EstimateDefault(checkpointBridge) + tokenest.EstimateDefault(rendered)
	ckptMsg := api.Message{
		ID:        "00000000-0000-4000-8000-000000000901",
		Role:      api.MessageRoleUser,
		Content:   checkpointBridge,
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierTrusted,
		ContentParts: []api.MessageContentPart{{
			Content:   checkpointBridge,
			Origin:    api.MessageOriginHost,
			Authority: api.ContentAuthorityNone,
			TrustTier: api.ContentTrustTierTrusted,
			Source:    "compaction",
		}},
		CompactionCheckpoint: true,
	}
	summaryMsg := api.Message{
		ID:        "00000000-0000-4000-8000-000000000902",
		Role:      api.MessageRoleAssistant,
		Content:   rendered,
		Origin:    api.MessageOriginModel,
		Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierUntrusted,
		ContentParts: []api.MessageContentPart{{
			Content:   rendered,
			Origin:    api.MessageOriginModel,
			Authority: api.ContentAuthorityNone,
			TrustTier: api.ContentTrustTierUntrusted,
			Source:    messageview.CompactionSummarySource,
		}},
	}
	projected := transcript.Project([]api.Message{ckptMsg, summaryMsg})
	var projCkpt, projCont string
	ckptCount, contCount := 0, 0
	ckptIdx, contIdx := -1, -1
	for i, m := range projected {
		switch m.ID {
		case ckptMsg.ID:
			ckptCount++
			ckptIdx = i
			projCkpt = m.Content
		case summaryMsg.ID:
			contCount++
			contIdx = i
			projCont = m.Content
		}
	}
	if ckptCount != 1 || contCount != 1 || ckptIdx < 0 || contIdx <= ckptIdx ||
		strings.TrimSpace(projCkpt) == "" || strings.TrimSpace(projCont) == "" {
		return nil, 0, 0, 0, fmt.Errorf("transcript.Project continuation replacement invalid (ckptCount=%d idx=%d len=%d, contCount=%d idx=%d len=%d)",
			ckptCount, ckptIdx, len(projCkpt), contCount, contIdx, len(projCont))
	}
	wCkpt, err := counter.Count(projCkpt)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	wCont, err := counter.Count(projCont)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	return record, bindingTok, fitBindingTok, wCkpt + wCont, nil
}

// pc11DisjointOmissionIntervals computes the disjoint omitted canonical ordinal
// intervals created when foreground fit drops turns [0..heldFitStart) around
// pinned user-intent rows (request_fit.go:338-341,457-514). For example, on
// implementation_long with leading chrome rows (ord 1-2) and pinned opener
// (ord 3), dropping turns starting at ord 4..15 produces two disjoint intervals:
// [1, 2] and [4, 15].
func pc11DisjointOmissionIntervals(leadingChromeRows int, canonical []pc11HistTurn, heldFitStart int) [][2]int64 {
	if heldFitStart <= 0 || len(canonical) == 0 {
		return nil
	}
	end := min(heldFitStart, len(canonical))
	var intervals [][2]int64
	if leadingChromeRows > 0 {
		intervals = append(intervals, [2]int64{1, int64(leadingChromeRows)})
	}
	var curFrom, curThrough int64
	for i := 0; i < end; i++ {
		t := canonical[i]
		if t.isSummary || t.isProtectedIntent || t.startOrd <= 0 || t.rows <= 0 {
			if curFrom > 0 {
				intervals = append(intervals, [2]int64{curFrom, curThrough})
				curFrom, curThrough = 0, 0
			}
			continue
		}
		lo := int64(t.startOrd)
		hi := int64(t.startOrd + t.rows - 1)
		if curFrom == 0 {
			curFrom, curThrough = lo, hi
		} else if lo == curThrough+1 {
			curThrough = hi
		} else {
			intervals = append(intervals, [2]int64{curFrom, curThrough})
			curFrom, curThrough = lo, hi
		}
	}
	if curFrom > 0 {
		intervals = append(intervals, [2]int64{curFrom, curThrough})
	}
	return intervals
}

// pc11RenderOmissionNotice renders one foreground omission notice for [from, through]
// using the exact omission_notice.go:246-248 guidance template and recall reach.
func pc11RenderOmissionNotice(from, through int64) (string, error) {
	reach, err := pc11RecallToolReach()
	if err != nil {
		return "", err
	}
	text, rErr := guidance.RenderGuidanceWithReach(
		context.Background(),
		reach,
		guidance.CompactionContinuationRecordRef,
		map[string]any{
			"level":               "references",
			"through_ord":         through,
			"omitted_from_ord":    from,
			"omitted_through_ord": through,
		},
	)
	if rErr != nil {
		return "", fmt.Errorf("render omission notice [%d..%d]: %w", from, through, rErr)
	}
	return text, nil
}

// pc11MeasureOmissionNotices renders and counts disjoint foreground omission
// notices using the exact omission_notice.go:246-248 guidance template.
func pc11MeasureOmissionNotices(intervals [][2]int64, counter promptcachesim.UnitCounter) (bindingTok, wireTok int, err error) {
	if len(intervals) == 0 {
		return 0, 0, nil
	}
	for _, iv := range intervals {
		text, rErr := pc11RenderOmissionNotice(iv[0], iv[1])
		if rErr != nil {
			return 0, 0, rErr
		}
		bindingTok += tokenest.EstimateDefault(text)
		n, cErr := counter.Count(text)
		if cErr != nil {
			return 0, 0, cErr
		}
		wireTok += n
	}
	return bindingTok, wireTok, nil
}

type pc11ScriptedOccurrenceSizes struct {
	firstUserPrompt            int
	firstUserPromptBinding     int // canonical EstimateMessagesTokens (no pre-history AGENTS.md)
	firstUserPromptBytes       int // len(firstPrompt) for estimateSingleMessageBytes
	requestToolsTask           int
	requestToolsTaskBytes      int
	fanoutDispatch3            int
	fanoutDispatch3Bytes       int
	fanoutWaitWake             int
	fanoutWaitWakeBytes        int
	fanoutUpdateProgress       int
	fanoutUpdateProgressBytes  int
	updateProgress             int
	updateProgressBytes        int
	catModFirstMin             int // step 2: mod001.go WITH hidden sentinel
	catModFirstCap             int
	catModFirstBinding         int // canonical EstimateMessagesTokens (unprojected, compaction.go:76)
	catModFirstFitBinding      int // projected EstimateMessagesTokens (assembly/engine.go:352 -> request_fit.go:103)
	catModTurnMin              int // step >= 3: mod002.go+ WITHOUT hidden sentinel
	catModTurnCap              int // 1-digit command#2..9
	catModTurnBinding          int // canonical EstimateMessagesTokens (unprojected, compaction.go:76)
	catModTurnFitBinding       int // projected EstimateMessagesTokens (assembly/engine.go:352 -> request_fit.go:103)
	catModTurnCap2             int // 2-digit command#10..99
	catModTurnBinding2         int
	catModTurnFitBinding2      int
	catModTurnCap3             int // 3-digit command#100..297
	catModTurnBinding3         int
	catModTurnFitBinding3      int
	openaiToolCallDelta        int // command read tool_call JSON framing delta vs Anthropic tool_use
	openaiRequestToolsDelta    int // request_tools tool_call JSON framing delta
	openaiFanoutDispatch3Delta int // sum of 3 parallel task tool_call JSON framing deltas
	openaiWaitDelta            int // wait tool_call JSON framing delta
	openaiFanoutUpdProgDelta   int // worker_fanout update_progress(acknowledge_results) tool_call JSON framing delta
	openaiUpdateProgressDelta  int // update_progress tool_call JSON framing delta
	openaiWriteImplDelta       int // write command tool_call JSON framing delta
	openaiRecallIndexDelta     int // recall index tool_call JSON framing delta
	openaiRecallRecordDelta    int // recall record tool_call JSON framing delta
	writeImplTurn              int
	writeImplBinding           int
	writeImplFitBinding        int
	writeImplBytes             int
	restartBoot2Turn           int
	restartCkptTok             int
	restartCkptBytes           int
	restartBoot2PromptTok      int
	restartBoot2PromptBytes    int
	recallIndexTurn            int
	recallIndexBytes           int
	recallRecordTurn           int
	recallRecordBytes          int
	workerPromptTurn           int
	workerReadTurn             int
}

const (
	// Fixed-width synthetic source metadata matching invocation.SourceRevisionForRoot
	// (UUID:epoch format from repochange.CurrentEpoch) and SHA-256 root digest
	// attached to settled tool receipts.
	pc11SynthSourceRevision   = "00000000-0000-4000-8000-000000000099:1"
	pc11SynthSourceRootDigest = "0000000000000000000000000000000000000000000000000000000000000000"
)

// pc11CommandOutputAddress formats the host session output address and ref
// matching program_transport.go and program_output_test.go across OSes.
// pc11HostToolCallID returns a deterministic host-assigned tool call ID matching
// providerwire.NewToolCallID()'s exact 13-char ("call_" + 8 hex) shape used by
// Anthropic (anthropic.go:328) and OpenAI-compat (openai_compat_wire.go:558)
// adapters independently of provider-local wire IDs (call_h48_NNN / call_rb_NNN).
func pc11HostToolCallID(seq int) string {
	if seq < 0 {
		seq = 0
	}
	return fmt.Sprintf("call_%08x", seq)
}

func pc11CommandOutputAddress(progID, stream string) (ref, outputPath string) {
	return "output:program:" + progID + ":" + stream, "$output/" + progID + "." + stream
}

func pc11CountPair(counter promptcachesim.UnitCounter, a, b string) (int, error) {
	na, err := counter.Count(a)
	if err != nil {
		return 0, err
	}
	nb, err := counter.Count(b)
	if err != nil {
		return 0, err
	}
	return na + nb, nil
}

// pc11CountAnthropicTurn counts one (tool_use, tool_result...) turn using exact
// promptcachesim anthropicBlockText semantics: "name:inputJSON" for tool_use
// and decoded content strings for each tool_result block (no outer JSON keys).
func pc11CountAnthropicTurn(counter promptcachesim.UnitCounter, toolUseText string, resultBlocks ...string) (int, error) {
	total, err := counter.Count(toolUseText)
	if err != nil {
		return 0, err
	}
	for _, blk := range resultBlocks {
		if blk == "" {
			continue
		}
		n, err := counter.Count(blk)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// pc11OpenAIToolCallDelta computes the exact wire_openai.go:183-190 JSON
// tool_call framing delta over Anthropic "name:args" for a specific scripted
// tool invocation (including JSON escaping and per-block counter floor).
func pc11OpenAIToolCallDelta(counter promptcachesim.UnitCounter, hostCallID, toolName, argsJSON string) (int, error) {
	oaiCallJSON, err := json.Marshal(struct {
		Role     string `json:"role"`
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}{
		Role: "assistant",
		ID:   hostCallID,
		Type: "function",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: toolName, Arguments: argsJSON},
	})
	if err != nil {
		return 0, err
	}
	oaiTok, err := counter.Count(string(oaiCallJSON))
	if err != nil {
		return 0, err
	}
	anthTok, err := counter.Count(toolName + ":" + argsJSON)
	if err != nil {
		return 0, err
	}
	return max(0, oaiTok-anthTok), nil
}

// pc11ProjectCommandResultBlocks constructs a deterministic bound command
// receipt matching host_48cell_matrix_test.go and projects it through the real
// transcript.ProjectFor (projectCommandResult) path, returning every projected
// tool content block and the underlying raw command JSON (with handle tags).
func pc11ProjectCommandResultBlocks(callID, stdout string) ([]string, string, error) {
	return pc11ProjectCommandResultBlocksWithEffects(callID, "", stdout, 1, 0)
}

// pc11ProjectCommandResultBlocksForRead builds a bound command tool message
// with per-read handles and source-range coverage (program_observation.go:54-78,
// batch_commit.go:58-61: "[read#N <path>:1-<lines>]\n[command#N]\n") and
// projects it through transcript.ProjectFor.
func pc11ProjectCommandResultBlocksForRead(callID, relPath, stdout string, readIdx int) ([]string, string, error) {
	return pc11ProjectCommandResultBlocksWithEffects(callID, relPath, stdout, readIdx, 0)
}

func pc11ProjectCommandResultBlocksWithEffects(callID, relPath, stdout string, readIdx, completedEffects int) ([]string, string, error) {
	if readIdx <= 0 {
		readIdx = 1
	}
	const (
		invID  = "00000000-0000-4000-8000-000000000001"
		progID = "00000000-0000-4000-8000-000000000002"
		msgID  = "00000000-0000-4000-8000-000000000003"
	)
	status := 0
	lineCount := strings.Count(stdout, "\n")
	// Fields match ProgramRuntime.outcome (program_output_delivery.go:105-156):
	// ResultVersion, Outcome, and ReplayAvailable are left at zero values, and
	// staged output streams (StdoutRef / Outputs) are only emitted when stdout != "".
	outcome := command.ProgramOutcome{
		ProgramID:        progID,
		DetailRef:        "output:program-source:" + progID, // program_entry.go:688
		State:            "completed",
		Status:           status,
		Stdout:           stdout,
		Stderr:           "",
		ExecutedChildren: 1,
		CompletedEffects: completedEffects,
	}
	if stdout != "" {
		stdoutRef, stdoutPath := pc11CommandOutputAddress(progID, "stdout")
		outcome.StdoutRef = stdoutRef
		outcome.Outputs = []api.CommandProgramOutputWindow{{
			Stream:            "stdout",
			Ref:               stdoutRef,
			OutputPath:        stdoutPath,
			TotalBytes:        int64(len(stdout)),
			TotalLines:        lineCount,
			Complete:          true,
			Truncated:         false,
			InlineBudgetBytes: 12 << 10,
		}}
	}
	rawBytes, err := literaljson.Marshal(outcome)
	if err != nil {
		return nil, "", fmt.Errorf("marshal bound command result: %w", err)
	}
	rawBody := string(rawBytes)
	cmdHandle := fmt.Sprintf("command#%d", readIdx)
	readHandle := fmt.Sprintf("read#%d", readIdx)
	var handles []string
	if stdout != "" {
		handles = []string{readHandle, cmdHandle}
		rawBody = guidance.PrependHandleTag(rawBody, cmdHandle)
		if relPath != "" && lineCount > 0 {
			rawBody = fmt.Sprintf("[%s %s:1-%d]\n%s", readHandle, relPath, lineCount, rawBody)
		} else {
			rawBody = guidance.PrependHandleTag(rawBody, readHandle)
		}
	} else {
		handles = []string{cmdHandle}
		rawBody = guidance.PrependHandleTag(rawBody, cmdHandle)
	}
	msg := api.Message{
		ID:              msgID,
		Role:            api.MessageRoleTool,
		Origin:          api.MessageOriginTool,
		Content:         rawBody,
		EvidenceHandles: handles,
		ContentParts: []api.MessageContentPart{{
			Content:   rawBody,
			Origin:    api.MessageOriginTool,
			Authority: api.ContentAuthorityNone,
		}},
		ToolResult: &api.ToolResult{
			ToolCallID: pc11HostToolCallID(readIdx),
			Tool:       "command",
			Outcome:    api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{
				ID:            invID,
				Tool:          "command",
				ToolCallID:    pc11HostToolCallID(readIdx),
				Invoked:       true,
				Status:        api.InvocationStatusCompleted,
				SourceVerdict: api.SourceVerdictPassed,
				// Non-verification command calls (program_failure.go:15,
				// program_attend.go:488,501) stamp SourceRun with empty
				// SourceRevision/SourceRootDigest, which batch_interrupted.go:101-103
				// carries onto the settled receipt so tool_feedback_projection.go:92-94
				// omits those empty fields while keeping source_verdict="passed".
			},
			CommandProgram: &api.CommandProgramReceipt{
				ID:              progID,
				ParentReceiptID: invID,
				State:           "completed",
				StatusCode:      &status,
			},
		},
	}
	projected := transcript.ProjectFor(transcript.AudiencePublisher, []api.Message{msg})
	var toolMsg *api.Message
	for i := range projected {
		if projected[i].Role == api.MessageRoleTool {
			toolMsg = &projected[i]
			break
		}
	}
	if toolMsg == nil || !toolMsg.ModelProjected || toolMsg.Content == "" {
		return nil, "", fmt.Errorf("transcript.ProjectFor produced no projected tool message for command")
	}
	leakedRawReceipt := strings.Contains(toolMsg.Content, `"program_id"`)
	hasStdout := stdout == "" || strings.Contains(toolMsg.Content, strings.TrimSpace(stdout))
	hasInvocation := strings.Contains(toolMsg.Content, invID)
	if toolMsg.Content == rawBody || leakedRawReceipt || !hasStdout || !hasInvocation {
		return nil, "", fmt.Errorf("transcript.ProjectFor structural check failed (raw=%v stdout=%v invocation=%v)",
			leakedRawReceipt, hasStdout, hasInvocation)
	}
	return []string{toolMsg.Content}, rawBody, nil
}

// pc11ProjectGenericToolBlocks projects a non-command tool result (with its
// bound host invocation receipt) through the real transcript.ProjectFor path
// and returns an error if required tool content or invocation projection is missing.
func pc11ProjectGenericToolBlocks(toolName, callID, body string) ([]string, error) {
	return pc11ProjectGenericToolBlocksWithIDs(
		toolName,
		callID,
		"00000000-0000-4000-8000-000000000011",
		"00000000-0000-4000-8000-000000000012",
		body,
		nil,
	)
}

func pc11ProjectGenericToolBlocksWithIDs(toolName, callID, invID, msgID, body string, handles []string) ([]string, error) {
	if strings.TrimSpace(body) == "" {
		return nil, fmt.Errorf("empty tool body for %s (%s)", toolName, callID)
	}
	tagged := body
	for i := len(handles) - 1; i >= 0; i-- {
		tagged = guidance.PrependHandleTag(tagged, handles[i])
	}
	msg := api.Message{
		ID:              msgID,
		Role:            api.MessageRoleTool,
		Origin:          api.MessageOriginTool,
		Content:         tagged,
		EvidenceHandles: handles,
		ContentParts: []api.MessageContentPart{{
			Content:   tagged,
			Origin:    api.MessageOriginTool,
			Authority: api.ContentAuthorityNone,
		}},
		ToolResult: &api.ToolResult{
			ToolCallID: pc11HostToolCallID(1),
			Tool:       toolName,
			Outcome:    api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{
				ID:               invID,
				Tool:             toolName,
				ToolCallID:       pc11HostToolCallID(1),
				Invoked:          true,
				Status:           api.InvocationStatusCompleted,
				SourceRevision:   pc11SynthSourceRevision,
				SourceRootDigest: pc11SynthSourceRootDigest,
			},
		},
	}
	projected := transcript.ProjectFor(transcript.AudiencePublisher, []api.Message{msg})
	for i := range projected {
		m := &projected[i]
		if m.Role != api.MessageRoleTool {
			continue
		}
		if !m.ModelProjected || m.Content == "" || !strings.Contains(m.Content, body) || !strings.Contains(m.Content, invID) {
			return nil, fmt.Errorf("transcript.ProjectFor structural check failed for %s (%s)", toolName, callID)
		}
		for _, h := range handles {
			if !strings.Contains(m.Content, h) {
				return nil, fmt.Errorf("transcript.ProjectFor missing handle %q for %s (%s)", h, toolName, callID)
			}
		}
		return []string{m.Content}, nil
	}
	return nil, fmt.Errorf("transcript.ProjectFor produced no projected tool message for %s (%s)", toolName, callID)
}

// pc11InstallScopedAnchorRegistry installs the bundled anchor binding registry
// for the duration of t and restores the previous process-wide registry via
// t.Cleanup to avoid process-global leakage across tests.
func pc11InstallScopedAnchorRegistry(t *testing.T) {
	t.Helper()
	reg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	previous := anchor.DefaultRegistry()
	anchor.SetDefaultRegistry(reg)
	root := configlayout.FindModuleRoot()
	if root == "" {
		t.Fatal("configlayout.FindModuleRoot returned empty")
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	t.Cleanup(func() {
		guidance.SetGuidanceRenderer(nil)
		anchor.SetDefaultRegistry(previous)
	})
}

// pc11RenderRootAgentsMD renders root workspace AGENTS.md through the real
// governance.BuildScopedInject + prompts.InjectRenderer path with fixed-width
// synthetic UUIDs. Nested docs/AGENTS.md is excluded unless a workload reaches
// docs/ (neither review_short nor implementation_long reads docs/).
func pc11RenderRootAgentsMD() (string, error) {
	const (
		synthSessionID = "00000000-0000-4000-8000-000000000021"
		synthRootID    = "00000000-0000-4000-8000-000000000022"
	)
	root := configlayout.FindModuleRoot()
	if root == "" {
		return "", fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	file := governance.ScopedAgentsMD{
		Revision: agentpolicy.Revision{
			RootID: synthRootID,
			Path:   "AGENTS.md",
		},
		Content: strings.Repeat("Review policy rule. ", 200),
	}
	inj, err := governance.BuildScopedInject(context.Background(), renderer, synthSessionID, synthRootID, file)
	if err != nil {
		return "", fmt.Errorf("render root AGENTS.md inject: %w", err)
	}
	if strings.TrimSpace(inj.Content) == "" || !strings.Contains(inj.Content, synthRootID) {
		return "", fmt.Errorf("rendered root AGENTS.md inject missing scope identity")
	}
	return inj.Content, nil
}

// pc11RenderAgentsMDIndex renders the session-start "## Available AGENTS.md files"
// standing pre-history inject (pre_history_injects.go:28, governance.BuildIndexInject)
// for workloads whose fixture writes root AGENTS.md and docs/AGENTS.md
// (host_48cell_matrix_test.go:1025-1027).
func pc11RenderAgentsMDIndex() (string, error) {
	const synthSessionID = "00000000-0000-4000-8000-000000000021"
	root := configlayout.FindModuleRoot()
	if root == "" {
		return "", fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	inj, err := governance.BuildIndexInject(context.Background(), renderer, synthSessionID, []governance.ResolvedAgentsMD{
		{Path: "AGENTS.md"},
		{Path: "docs/AGENTS.md"},
	})
	if err != nil {
		return "", fmt.Errorf("render AGENTS.md index inject: %w", err)
	}
	if strings.TrimSpace(inj.Content) == "" {
		return "", fmt.Errorf("rendered AGENTS.md index inject returned empty")
	}
	return inj.Content, nil
}

// pc11RenderProgressTurnState renders the dynamic turn-state volatile inject
// (pre_history_injects.go:187,314-335, inject.RenderTurnStateBlock) for a
// SeedProgress checklist in the given state (pending before update_progress,
// done on subsequent turns; suppressed on the update_progress response turn
// itself by progress_receipt.go:14-45).
func pc11RenderProgressTurnState(state string) (string, error) {
	return pc11RenderTurnStateForSurface("implement_investigate", state, nil, nil)
}

func pc11RenderTurnStateForSurface(surfaceID, state string, unaccounted []progress.UnaccountedResult, workers []map[string]any) (string, error) {
	const (
		synthSessionID = "00000000-0000-4000-8000-000000000040"
		synthScopeID   = "00000000-0000-4000-8000-000000000041"
	)
	root := configlayout.FindModuleRoot()
	if root == "" {
		return "", fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	toolProfiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return "", fmt.Errorf("load tool profiles: %w", err)
	}
	plan, err := prompts.CompileSurfacePlan(surfaceID, 1)
	if err != nil {
		return "", fmt.Errorf("compile surface plan %s: %w", surfaceID, err)
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  toolProfiles,
		RootCount: 1,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: surfaceID,
		Plan:      plan,
		Offered:   plan.ImmediateNames(),
	})
	if err != nil {
		return "", fmt.Errorf("new prompt reader %s: %w", surfaceID, err)
	}
	snapStr := ""
	if state != "" {
		baseSnap := progress.NewSnapshot("", progress.Row{ID: "p1", State: state, Label: "wiring test plan"})
		if len(unaccounted) > 0 {
			baseSnap.Reconciliation = &progress.Reconciliation{Unaccounted: unaccounted}
		}
		snap := progress.ForRequest(synthScopeID, baseSnap)
		snapJSON, mErr := literaljson.Marshal(snap)
		if mErr != nil {
			return "", fmt.Errorf("marshal progress snapshot (%s): %w", state, mErr)
		}
		snapStr = string(snapJSON)
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	block, err := inject.RenderTurnStateBlock(context.Background(), renderer, synthSessionID, inject.TurnStateInjectInput{
		Reader:           reader,
		ProgressSnapshot: snapStr,
		Workers:          workers,
	})
	if err != nil {
		return "", fmt.Errorf("render progress turn state (%s/%s): %w", surfaceID, state, err)
	}
	if strings.TrimSpace(block) == "" {
		return "", fmt.Errorf("rendered progress turn state (%s) returned empty", state)
	}
	// pre_history_injects.go:188-190 emits turn-state with Authority=None, so
	// assembly/engine.go:352 (transcript.ProjectFor) wraps it with "Data from host:\n".
	// Because no AuthoritySystem row is present in this single-message projection,
	// ProjectFor prepends a standalone authority notice (content_provenance.go:178-188);
	// select the projected turn-state row by its unique ID so we exclude that notice
	// (already counted in the standing prompt).
	const synthTurnStateMsgID = "00000000-0000-4000-8000-000000000045"
	proj := transcript.ProjectFor(transcript.AudiencePublisher, []api.Message{{
		ID:        synthTurnStateMsgID,
		Role:      api.MessageRoleSystem,
		Content:   block,
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierTrusted,
	}})
	var projectedContent string
	matches := 0
	for _, m := range proj {
		if m.ID == synthTurnStateMsgID {
			matches++
			projectedContent = m.Content
		}
	}
	if matches != 1 || strings.TrimSpace(projectedContent) == "" {
		return "", fmt.Errorf("project progress turn state (%s): matches=%d len=%d", state, matches, len(projectedContent))
	}
	return projectedContent, nil
}

// pc11MeasureFanoutDispatch3 models the three separate task invocations from
// host_48cell_matrix_test.go:1281-1291 using wiring.TaskToolArgs, authentic
// taskEnqueueOutput results (scope_mode="read", [task#N] handle binding), and
// one bound transcript.ProjectFor receipt per invocation with per-block token
// counting and per-result chunk capping.
func pc11MeasureFanoutDispatch3WithOAIDelta(chunkThreshold int, counter promptcachesim.UnitCounter) (total, oaiDelta, bodyBytes int, err error) {
	// Tool call IDs follow providerwire/tool_calls.go:155 ("call_" + 8 hex chars).
	specs := []struct {
		callID, name, goal, handle, invID, msgID string
	}{
		{"call_00000002", "worker-a", "Inspect worker_a.go and report WorkerAnchorA.", "task#1", "00000000-0000-4000-8000-000000000101", "00000000-0000-4000-8000-000000000111"},
		{"call_00000003", "worker-b", "Inspect worker_b.go and report WorkerAnchorB.", "task#2", "00000000-0000-4000-8000-000000000102", "00000000-0000-4000-8000-000000000112"},
		{"call_00000004", "worker-c", "Inspect worker_c.go and report WorkerAnchorC.", "task#3", "00000000-0000-4000-8000-000000000103", "00000000-0000-4000-8000-000000000113"},
	}
	for _, s := range specs {
		args := wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, s.goal)
		args["name"] = s.name
		argsJSON, mErr := json.Marshal(args)
		if mErr != nil {
			return 0, 0, 0, fmt.Errorf("marshal task args %s: %w", s.callID, mErr)
		}
		resJSON, mErr := json.Marshal(map[string]any{
			"worker":             s.name,
			"agent_type":         orchestration.ProfileRepoResearcher,
			"status":             "enqueued",
			"scope_mode":         "read",
			"sibling_files_live": false,
			"workspace_kind":     "primary",
		})
		if mErr != nil {
			return 0, 0, 0, fmt.Errorf("marshal task result %s: %w", s.callID, mErr)
		}
		blocks, pErr := pc11ProjectGenericToolBlocksWithIDs("task", s.callID, s.invID, s.msgID, string(resJSON), []string{s.handle})
		if pErr != nil {
			return 0, 0, 0, pErr
		}
		useTok, cErr := counter.Count("task:" + string(argsJSON))
		if cErr != nil {
			return 0, 0, 0, cErr
		}
		resTok, cErr := counter.Count(blocks[0])
		if cErr != nil {
			return 0, 0, 0, cErr
		}
		dOAI, dErr := pc11OpenAIToolCallDelta(counter, s.callID, "task", string(argsJSON))
		if dErr != nil {
			return 0, 0, 0, dErr
		}
		total += useTok + min(chunkThreshold, resTok)
		oaiDelta += dOAI
		bodyBytes += max(1, len(resJSON))
	}
	return total, oaiDelta, bodyBytes, nil
}

func pc11PreviewRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

// pc11BuildStoredCommandRecordEnvelope mirrors internal/recall/history_record.go
// (historyRecord SQL json_object) for a stored command tool message, including
// the full api.CommandProgramReceipt populated by program_output_delivery.go.
func pc11BuildStoredCommandRecordEnvelope(msgID, callID, mod001RawJSON string) (string, error) {
	const (
		invID         = "00000000-0000-4000-8000-000000000001"
		progID        = "00000000-0000-4000-8000-000000000002"
		activityID    = "00000000-0000-4000-8000-000000000004"
		asstMsgID     = "00000000-0000-4000-8000-000000000005"
		execID        = "00000000-0000-4000-8000-000000000006"
		stepID        = "00000000-0000-4000-8000-000000000007"
		catalogDigest = "0000000000000000000000000000000000000000000000000000000000000001"
		sourceDigest  = "0000000000000000000000000000000000000000000000000000000000000002"
	)
	status := 0
	startedAt := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	settledAt := startedAt.Add(10 * time.Millisecond)
	stdoutRef, stdoutPath := pc11CommandOutputAddress(progID, "stdout")
	lineCount := strings.Count(mod001RawJSON, "\n")
	// Order and fields mirror internal/recall/history_record.go (tool_result
	// excludes $.content and $.invocation via json_remove).
	env := struct {
		ID                  string          `json:"id"`
		Role                string          `json:"role"`
		Origin              string          `json:"origin"`
		Authority           string          `json:"authority"`
		TrustTier           string          `json:"trust_tier"`
		AuthorPersonID      string          `json:"author_person_id"`
		Kind                string          `json:"kind"`
		HostSecretRedaction any             `json:"host_secret_redaction"`
		ArtifactIDs         any             `json:"artifact_ids"`
		ToolCalls           []any           `json:"tool_calls"`
		ToolResult          *api.ToolResult `json:"tool_result"`
		WorkerSummary       any             `json:"worker_summary"`
		Grounding           any             `json:"grounding"`
		ContentParts        any             `json:"content_parts"`
		Content             string          `json:"content"`
	}{
		ID:        msgID,
		Role:      string(api.MessageRoleTool),
		Origin:    string(api.MessageOriginTool),
		Authority: string(api.ContentAuthorityNone),
		TrustTier: string(api.ContentTrustTierUntrusted),
		Kind:      "chat",
		ToolCalls: []any{},
		ToolResult: &api.ToolResult{
			ToolCallID:         callID,
			AssistantMessageID: asstMsgID,
			Tool:               "command",
			DisplaySubject:     "cat pkg/mod001.go",
			Outcome:            api.ToolResultOutcomeCompleted,
			UiVisibility:       api.ToolResultUiVisibilityNormal,
			ToolArgs:           map[string]any{"command": "cat pkg/mod001.go"},
			CardFacts: []api.ActionFact{{
				Kind:  api.ActionFactSourceObservation,
				Count: 1,
				Noun:  "file",
				Items: []string{"pkg/mod001.go"},
			}},
			CommandProgram: &api.CommandProgramReceipt{
				ID:               progID,
				ParentReceiptID:  invID,
				LanguageVersion:  1,
				CatalogDigest:    catalogDigest,
				SourceDigest:     sourceDigest,
				SourceRef:        "program_source:" + progID,
				State:            "completed",
				StatusCode:       &status,
				DetailRef:        "program_receipt:" + progID,
				ProgressState:    "completed",
				StartedAt:        startedAt,
				SettledAt:        &settledAt,
				ActivityRevision: 1,
				Activities: []api.CommandActivity{{
					ID:             activityID,
					Group:          "inspect",
					Phase:          "read",
					Label:          "cat",
					Subject:        "pkg/mod001.go",
					Outcome:        "completed",
					State:          "completed",
					StatusCode:     &status,
					Repetitions:    1,
					ExecutionCount: 1,
					ExecutionIDs:   []string{execID},
					Spans: []api.CommandActivitySpan{{
						SourceRef: "program_source:" + progID,
						StartByte: 0,
						EndByte:   len("cat pkg/mod001.go"),
					}},
					Steps: []api.CommandActivityStep{{
						ID:      stepID,
						Command: "cat",
						Count:   1,
						State:   "completed",
						Outcome: "completed",
					}},
				}},
				Outputs: []api.CommandProgramOutputWindow{{
					Stream:            "stdout",
					Ref:               stdoutRef,
					OutputPath:        stdoutPath,
					TotalBytes:        int64(len(mod001RawJSON)),
					TotalLines:        lineCount,
					Complete:          true,
					Truncated:         false,
					HeadEndByte:       int64(len(mod001RawJSON)),
					HeadEndLine:       lineCount,
					InlineBudgetBytes: 12 << 10,
				}},
			},
		},
		Content: mod001RawJSON,
	}
	raw, err := literaljson.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("marshal stored command record envelope: %w", err)
	}
	return string(raw), nil
}

// pc11ProjectRecallBlocks projects a typed recall.Result through the real
// transcript.ProjectFor (projectSourceText -> projectRecallText) path and
// structurally verifies handles, selected record coordinates, recorded source
// separation, matching tool identity, and tool_feedback invocation binding.
func pc11ProjectRecallBlocks(
	callID, invID, msgID, recallHandle string,
	expectedHandles []string,
	res recall.Result,
	expectRecorded bool,
	expectedSource string,
	expectedToolName string,
) ([]string, string, error) {
	raw, err := literaljson.Marshal(res)
	if err != nil {
		return nil, "", fmt.Errorf("marshal recall result (%s): %w", callID, err)
	}
	body := string(raw)
	var msgHandles []string
	if recallHandle != "" {
		body = guidance.PrependHandleTag(body, recallHandle)
		msgHandles = []string{recallHandle}
	}
	msg := api.Message{
		ID:              msgID,
		Role:            api.MessageRoleTool,
		Origin:          api.MessageOriginTool,
		Content:         body,
		EvidenceHandles: msgHandles,
		ContentParts: []api.MessageContentPart{{
			Content:   body,
			Origin:    api.MessageOriginTool,
			Authority: api.ContentAuthorityNone,
		}},
		ToolResult: &api.ToolResult{
			ToolCallID: pc11HostToolCallID(2),
			Tool:       recall.ToolName,
			Outcome:    api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{
				ID:               invID,
				Tool:             recall.ToolName,
				ToolCallID:       pc11HostToolCallID(2),
				Invoked:          true,
				Status:           api.InvocationStatusCompleted,
				SourceRevision:   pc11SynthSourceRevision,
				SourceRootDigest: pc11SynthSourceRootDigest,
			},
		},
	}
	projected := transcript.ProjectFor(transcript.AudiencePublisher, []api.Message{msg})
	for i := range projected {
		m := &projected[i]
		if m.Role != api.MessageRoleTool {
			continue
		}
		if !m.ModelProjected || m.Content == "" || !strings.Contains(m.Content, invID) {
			return nil, "", fmt.Errorf("transcript.ProjectFor recall projection missing invocation (%s)", callID)
		}
		for _, h := range expectedHandles {
			if !strings.Contains(m.Content, h) {
				return nil, "", fmt.Errorf("transcript.ProjectFor recall projection missing handle %q (%s)", h, callID)
			}
		}
		if expectRecorded {
			wantTool := fmt.Sprintf(`"tool":%q`, expectedToolName)
			if !strings.Contains(m.Content, `"body_part":1`) || expectedSource == "" ||
				!strings.Contains(m.Content, expectedSource) || !strings.Contains(m.Content, wantTool) {
				return nil, "", fmt.Errorf("transcript.ProjectFor recall record did not separate recall_metadata and recorded source (%s)", callID)
			}
		} else if !strings.Contains(m.Content, `"record_request"`) {
			return nil, "", fmt.Errorf("transcript.ProjectFor recall index missing record_request (%s)", callID)
		}
		return []string{m.Content}, body, nil
	}
	return nil, "", fmt.Errorf("transcript.ProjectFor produced no projected recall message (%s)", callID)
}

// pc11VerifyRecallIndexFixtureOrder verifies that scripted recall index matches
// carry the exact role sequence and strictly monotonic Ord/Seq coordinates
// implied by the workload fixture before pricing.
func pc11VerifyRecallIndexFixtureOrder(workload string, entries []recall.HistoryEntry) error {
	var wantRoles []string
	switch workload {
	case "restart_mid_session":
		wantRoles = []string{"tool", "user", "assistant"}
	case "review_short", "implementation_long":
		wantRoles = []string{"user", "tool", "assistant"}
	default:
		wantRoles = []string{"tool", "assistant"}
	}
	if len(entries) != len(wantRoles) {
		return fmt.Errorf("recall index for %s produced %d entries, want %d (%v)", workload, len(entries), len(wantRoles), wantRoles)
	}
	for i, e := range entries {
		if e.Role != wantRoles[i] {
			return fmt.Errorf("recall index for %s entry %d role = %q, want %q", workload, i, e.Role, wantRoles[i])
		}
		if e.Record == nil || e.Record.MessageID != e.MessageID || e.Record.SourceSeq != e.Seq {
			return fmt.Errorf("recall index for %s entry %d record_request mismatch", workload, i)
		}
		if i > 0 && (e.Ord <= entries[i-1].Ord || e.Seq <= entries[i-1].Seq) {
			return fmt.Errorf("recall index for %s entry %d non-monotonic coordinates (%d/%d <= %d/%d)",
				workload, i, e.Ord, e.Seq, entries[i-1].Ord, entries[i-1].Seq)
		}
	}
	return nil
}

// pc11MeasureRecallIndexTurn models step 1 of two-step recall
// (host_48cell_matrix_test.go:976-986): both user prompts (opener and restart
// Boot 2 prompt) are gated by scripted anchorQuery match, coordinates (Ord/Seq)
// derive monotonically from the workload's scripted turn counts, and role/order
// invariants are verified against the fixture before pricing.
func pc11MeasureRecallIndexTurn(
	workload, anchorQuery, firstPrompt, mod001RawJSON, userMsgID, toolMsgID, asstMsgID string,
	mod001Handles []string,
	chunkThreshold int,
	counter promptcachesim.UnitCounter,
) (int, int, recall.Result, error) {
	const (
		idxInvID    = "00000000-0000-4000-8000-000000000211"
		idxResMsgID = "00000000-0000-4000-8000-000000000212"
		boot2MsgID  = "00000000-0000-4000-8000-000000000204"
	)
	totalCoord := 40
	if wSpec, ok := independentReplayWorkloadSpec(workload); ok && wSpec.coordCalls > 0 {
		totalCoord = wSpec.coordCalls
	}
	const (
		openerOrd int64 = 1
		toolOrd   int64 = 3
		boot2Ord  int64 = 301 // 1 opener + 149*2 tool turns + 1 checkpoint reply + 1 boot2 prompt
	)
	asstOrd := int64(1 + (totalCoord-2)*2 + 1)
	if workload == "restart_mid_session" && asstOrd <= boot2Ord {
		asstOrd = boot2Ord + 2
	}

	idxArgsJSON, err := json.Marshal(map[string]any{
		"history": map[string]any{"search": anchorQuery, "through_ord": 900},
	})
	if err != nil {
		return 0, 0, recall.Result{}, err
	}
	asstPreviewSrc := fmt.Sprintf(`[{"id":"call_h48_rec_idx","name":"recall","arguments":%q}]`, string(idxArgsJSON))

	idxEntries := make([]recall.HistoryEntry, 0, 3)
	if strings.Contains(firstPrompt, anchorQuery) {
		idxEntries = append(idxEntries, recall.HistoryEntry{
			MessageID: userMsgID, Ord: openerOrd, Role: "user",
			Content: pc11PreviewRunes(firstPrompt, 120), Runes: utf8.RuneCountInString(firstPrompt), Seq: openerOrd,
			Record: &recall.HistoryRequest{Format: "record", ThroughOrd: 900, MessageID: userMsgID, SourceSeq: openerOrd},
		})
	}
	if strings.Contains(mod001RawJSON, anchorQuery) {
		idxEntries = append(idxEntries, recall.HistoryEntry{
			MessageID: toolMsgID, Ord: toolOrd, Role: "tool", Handles: mod001Handles,
			Content: pc11PreviewRunes(mod001RawJSON, 120), Runes: utf8.RuneCountInString(mod001RawJSON), Seq: toolOrd,
			Record: &recall.HistoryRequest{Format: "record", ThroughOrd: 900, MessageID: toolMsgID, SourceSeq: toolOrd},
		})
	}
	if workload == "restart_mid_session" {
		_, boot2Prompt := host48RestartBoot2CheckpointAndPrompt()
		if strings.Contains(boot2Prompt, anchorQuery) {
			idxEntries = append(idxEntries, recall.HistoryEntry{
				MessageID: boot2MsgID, Ord: boot2Ord, Role: "user",
				Content: pc11PreviewRunes(boot2Prompt, 120), Runes: utf8.RuneCountInString(boot2Prompt), Seq: boot2Ord,
				Record: &recall.HistoryRequest{Format: "record", ThroughOrd: 900, MessageID: boot2MsgID, SourceSeq: boot2Ord},
			})
		}
	}
	if strings.Contains(asstPreviewSrc, anchorQuery) {
		idxEntries = append(idxEntries, recall.HistoryEntry{
			MessageID: asstMsgID, Ord: asstOrd, Role: "assistant",
			Content: pc11PreviewRunes(asstPreviewSrc, 120), Runes: utf8.RuneCountInString(asstPreviewSrc), Seq: asstOrd,
			Record: &recall.HistoryRequest{Format: "record", ThroughOrd: 900, MessageID: asstMsgID, SourceSeq: asstOrd},
		})
	}
	if err := pc11VerifyRecallIndexFixtureOrder(workload, idxEntries); err != nil {
		return 0, 0, recall.Result{}, err
	}
	idxBytes := 0
	for _, e := range idxEntries {
		idxBytes += len(e.Content)
	}
	root := configlayout.FindModuleRoot()
	if root == "" {
		return 0, 0, recall.Result{}, fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	nextAction, err := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root}).
		RenderGuidance(context.Background(), "recall/record-request", map[string]any{"can_recall_history": true})
	if err != nil {
		return 0, 0, recall.Result{}, fmt.Errorf("render recall/record-request guidance: %w", err)
	}
	idxRes := recall.Result{
		Resolution:  recall.ResolutionMatched,
		ScopeStated: "this session only",
		Count:       recall.Count{Value: len(idxEntries), Relation: recall.RelationExact},
		History:     &recall.HistoryPage{Format: "index", Entries: idxEntries, ThroughOrd: 900, Recorded: true},
		NextAction:  strings.TrimSpace(nextAction),
		Receipt:     recall.Receipt{Tool: recall.ToolName, PathsTouched: len(idxEntries), BytesReturned: idxBytes},
	}
	idxBlocks, idxRawBody, err := pc11ProjectRecallBlocks("call_h48_rec_idx", idxInvID, idxResMsgID, "recall#1", mod001Handles, idxRes, false, "", "")
	if err != nil {
		return 0, 0, recall.Result{}, err
	}
	idxUseTok, err := counter.Count("recall:" + string(idxArgsJSON))
	if err != nil {
		return 0, 0, recall.Result{}, err
	}
	idxResTok, err := counter.Count(idxBlocks[0])
	if err != nil {
		return 0, 0, recall.Result{}, err
	}
	return idxUseTok + min(chunkThreshold, idxResTok), max(1, len(idxRawBody)), idxRes, nil
}

// pc11MeasureRecallRecordTurn models step 2 of two-step recall
// (host_48cell_matrix_test.go:987-1008): selects the tool entry's typed
// record_request (UUID + source_seq) from the index result and reads the stored
// tool message envelope through transcript.ProjectFor (projectRecallText).
func pc11MeasureRecallRecordTurn(
	idxRes recall.Result,
	mod001RawJSON string,
	chunkThreshold int,
	counter promptcachesim.UnitCounter,
) (int, int, error) {
	const (
		bodyInvID    = "00000000-0000-4000-8000-000000000221"
		bodyResMsgID = "00000000-0000-4000-8000-000000000222"
	)
	if idxRes.History == nil {
		return 0, 0, fmt.Errorf("recall index result missing history page")
	}
	var selected *recall.HistoryEntry
	for i := range idxRes.History.Entries {
		e := &idxRes.History.Entries[i]
		if e.Role == "tool" && e.Record != nil {
			selected = e
			break
		}
	}
	if selected == nil || selected.Record.MessageID == "" || selected.Record.SourceSeq <= 0 {
		return 0, 0, fmt.Errorf("recall index result missing tool record_request")
	}
	storedEnvelope, err := pc11BuildStoredCommandRecordEnvelope(selected.Record.MessageID, "call_h48_001", mod001RawJSON)
	if err != nil {
		return 0, 0, err
	}
	const bodyRunes = 4096
	totalRunes := utf8.RuneCountInString(storedEnvelope)
	pageContent := pc11PreviewRunes(storedEnvelope, bodyRunes)
	var nextOffset *int
	var nextReq *recall.HistoryContinuation
	if utf8.RuneCountInString(pageContent) < totalRunes {
		n := utf8.RuneCountInString(pageContent)
		nextOffset = &n
		nextReq = &recall.HistoryContinuation{
			History: recall.HistoryRequest{
				Format:     "record",
				BodyRunes:  bodyRunes,
				ThroughOrd: selected.Record.ThroughOrd,
				MessageID:  selected.Record.MessageID,
				SourceSeq:  selected.Record.SourceSeq,
				Offset:     n,
			},
		}
	}
	bodyArgsJSON, err := json.Marshal(map[string]any{
		"history": map[string]any{
			"body_runes":  bodyRunes,
			"format":      selected.Record.Format,
			"message_id":  selected.Record.MessageID,
			"source_seq":  selected.Record.SourceSeq,
			"through_ord": selected.Record.ThroughOrd,
		},
	})
	if err != nil {
		return 0, 0, err
	}
	bodyRes := recall.Result{
		Resolution:  recall.ResolutionMatched,
		ScopeStated: "this session only",
		Count:       recall.Count{Value: 1, Relation: recall.RelationExact},
		Truncated:   nextOffset != nil,
		NextRequest: nextReq,
		History: &recall.HistoryPage{
			Format: "record",
			Entries: []recall.HistoryEntry{{
				MessageID: selected.Record.MessageID,
				Ord:       selected.Ord,
				Role:      selected.Role,
				Handles:   selected.Handles,
				Content:   pageContent,
				Runes:     totalRunes,
				Seq:       selected.Record.SourceSeq,
			}},
			NextOffset: nextOffset,
			ThroughOrd: selected.Record.ThroughOrd,
			Recorded:   true,
		},
		Receipt: recall.Receipt{Tool: recall.ToolName, PathsTouched: 1, BytesReturned: len(pageContent), Truncated: nextOffset != nil},
	}
	if bodyRes.Truncated {
		bodyRes.Count.Relation = recall.RelationAtLeast
		root := configlayout.FindModuleRoot()
		if root == "" {
			return 0, 0, fmt.Errorf("configlayout.FindModuleRoot returned empty")
		}
		contAction, contErr := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root}).
			RenderGuidance(context.Background(), "recall/history-continuation", map[string]any{"can_recall_history": true})
		if contErr != nil {
			return 0, 0, fmt.Errorf("render recall/history-continuation guidance: %w", contErr)
		}
		bodyRes.NextAction = strings.TrimSpace(contAction)
	}
	bodyBlocks, bodyRawBody, err := pc11ProjectRecallBlocks("call_h48_rec_body", bodyInvID, bodyResMsgID, "recall#2", selected.Handles, bodyRes, true, pageContent, "command")
	if err != nil {
		return 0, 0, err
	}
	bodyUseTok, err := counter.Count("recall:" + string(bodyArgsJSON))
	if err != nil {
		return 0, 0, err
	}
	bodyResTok, err := counter.Count(bodyBlocks[0])
	if err != nil {
		return 0, 0, err
	}
	return bodyUseTok + min(chunkThreshold, bodyResTok), max(1, len(bodyRawBody)), nil
}

func pc11MeasureRecallTurns(
	workload, firstPrompt, mod001RawJSON string,
	chunkThreshold int,
	counter promptcachesim.UnitCounter,
) (idxTok, idxBytes, bodyTok, bodyBytes int, err error) {
	const (
		userMsgID = "00000000-0000-4000-8000-000000000201"
		toolMsgID = "00000000-0000-4000-8000-000000000202"
		asstMsgID = "00000000-0000-4000-8000-000000000203"
	)
	// Authored command reading mod001.go yields both read and command handles.
	mod001Handles := []string{"read#1", "command#1"}
	anchorQuery := "H48Anchor001"
	if workload == "restart_mid_session" {
		anchorQuery = "H48RestartAnchor001"
	}
	idxTok, idxBytes, idxRes, err := pc11MeasureRecallIndexTurn(workload, anchorQuery, firstPrompt, mod001RawJSON, userMsgID, toolMsgID, asstMsgID, mod001Handles, chunkThreshold, counter)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	bodyTok, bodyBytes, err = pc11MeasureRecallRecordTurn(idxRes, mod001RawJSON, chunkThreshold, counter)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return idxTok, idxBytes, bodyTok, bodyBytes, nil
}

// pc11ScriptedModReadParams returns the exact scripted (callID, relPath, modIdx,
// readIdx) for a module-read coordinator step, keeping file/module index separate
// from handle number and matching host_48cell_matrix_test.go:971,1524-1544:
//   - implementation_long: steps 2..totalCoord-4 -> call_h48_%03d, modIdx=readIdx=step-1
//   - review_short: steps 2..totalCoord-2 -> call_h48_%03d, modIdx=readIdx=step-1
//   - restart_mid_session: Boot 1 steps 2..150 -> call_rb_%03d, modIdx=readIdx=step-1;
//     step 151 is checkpoint+Boot2 prompt (skips mod150); Boot 2 steps 152..totalCoord-2
//     -> call_rb_%03d, modIdx=step-1 (151..297), readIdx=step-2 (150..296).
func pc11ScriptedModReadParams(workload string, step, totalCoord int) (callID, relPath string, modIdx, readIdx int, ok bool) {
	switch workload {
	case "implementation_long":
		if step >= 2 && step <= totalCoord-4 {
			idx := step - 1
			return fmt.Sprintf("call_h48_%03d", idx), fmt.Sprintf("pkg/mod%03d.go", idx), idx, idx, true
		}
	case "review_short":
		if step >= 2 && step <= totalCoord-2 {
			idx := step - 1
			return fmt.Sprintf("call_h48_%03d", idx), fmt.Sprintf("pkg/mod%03d.go", idx), idx, idx, true
		}
	case "restart_mid_session":
		if step >= 2 && step <= 150 {
			idx := step - 1
			return fmt.Sprintf("call_rb_%03d", idx), fmt.Sprintf("pkg/mod%03d.go", idx), idx, idx, true
		}
		if step >= 152 && step <= totalCoord-2 {
			modIdx = step - 1
			readIdx = step - 2
			return fmt.Sprintf("call_rb_%03d", modIdx), fmt.Sprintf("pkg/mod%03d.go", modIdx), modIdx, readIdx, true
		}
	}
	return "", "", 0, 0, false
}

// pc11MeasureModReadStep measures one scripted module-read step with its exact
// per-step callID, module file body, per-read handle number, source coverage,
// and exact stored tool-result body bytes (canonical_window.go:353-369).
func pc11MeasureModReadStep(
	workload, windowMode, callID, relPath string,
	modIdx, readIdx, chunkThreshold int,
	counter promptcachesim.UnitCounter,
) (turnMin, turnCap, turnBinding, turnFitBinding, turnBodyBytes int, err error) {
	filler := ""
	if workload == "implementation_long" {
		if windowMode == "1m_explicit" {
			filler = strings.Repeat("// sustained explicit-1M implementation verification evidence line\n", 48)
		} else {
			filler = strings.Repeat("// implementation module verification evidence line\n", 14)
		}
	}
	var modFile string
	if workload == "restart_mid_session" {
		hiddenLine := ""
		if modIdx == 1 {
			hiddenLine = fmt.Sprintf("const hiddenH48Restart = %q\n", fmt.Sprintf("HIDDEN_H48_RESTART_%s", strings.ToUpper(windowMode)))
		}
		modFile = fmt.Sprintf("package h48rb\n\n// source: %s\nfunc H48RestartAnchor%03d() string { return \"rb-%03d\" }\n%s", relPath, modIdx, modIdx, hiddenLine)
	} else {
		hiddenLine := ""
		if modIdx == 1 {
			hiddenLine = fmt.Sprintf("const hiddenH48 = %q\n", fmt.Sprintf("HIDDEN_H48_%s_%s", strings.ToUpper(workload), strings.ToUpper(windowMode)))
		}
		modFile = fmt.Sprintf("package h48pkg\n\n// source: %s\nfunc H48Anchor%03d() string { return \"v-%03d\" }\n%s%s", relPath, modIdx, modIdx, hiddenLine, filler)
	}
	modArgs := fmt.Sprintf(`{"command":"cat %s"}`, relPath)
	modUse := "command:" + modArgs
	blocks, rawJSON, err := pc11ProjectCommandResultBlocksForRead(callID, relPath, modFile, readIdx)
	if err != nil {
		return 0, 0, 0, 0, 0, err
	}
	turnMin, err = pc11CountPair(counter, modFile, modUse)
	if err != nil {
		return 0, 0, 0, 0, 0, err
	}
	rawCap, err := pc11CountAnthropicTurn(counter, modUse, blocks...)
	if err != nil {
		return 0, 0, 0, 0, 0, err
	}
	rawBind := tokenest.EstimateDefault("command") + tokenest.EstimateDefault(modArgs) + tokenest.EstimateDefault(rawJSON)
	rawFitBind := tokenest.EstimateDefault("command") + tokenest.EstimateDefault(modArgs) + tokenest.EstimateDefault(blocks[0])
	return turnMin, min(chunkThreshold, rawCap), min(chunkThreshold, rawBind), min(chunkThreshold, rawFitBind), max(1, len(rawJSON)), nil
}

type pc11ModReadSizes struct {
	firstMin, firstCap, firstBinding, firstFitBinding int
	turnMin                                           int
	turnCap, turnBinding, turnFitBinding              int // 1-digit command#2..9
	turnCap2, turnBinding2, turnFitBinding2           int // 2-digit command#10..99
	turnCap3, turnBinding3, turnFitBinding3           int // 3-digit command#100..297
	openaiToolCallDelta                               int
	mod001RawJSON                                     string
}

func pc11MeasureModReadTurns(
	workload, windowMode string,
	chunkThreshold int,
	counter promptcachesim.UnitCounter,
) (pc11ModReadSizes, error) {
	filler := ""
	if workload == "implementation_long" {
		if windowMode == "1m_explicit" {
			filler = strings.Repeat("// sustained explicit-1M implementation verification evidence line\n", 48)
		} else {
			filler = strings.Repeat("// implementation module verification evidence line\n", 14)
		}
	}
	var mod001File, mod002File string
	callPrefix := "call_h48_"
	if workload == "restart_mid_session" {
		callPrefix = "call_rb_"
		hiddenSentinel := fmt.Sprintf("HIDDEN_H48_RESTART_%s", strings.ToUpper(windowMode))
		mod001File = fmt.Sprintf("package h48rb\n\n// source: pkg/mod001.go\nfunc H48RestartAnchor001() string { return \"rb-001\" }\nconst hiddenH48Restart = %q\n", hiddenSentinel)
		mod002File = "package h48rb\n\n// source: pkg/mod002.go\nfunc H48RestartAnchor002() string { return \"rb-002\" }\n"
	} else {
		hiddenSentinel := fmt.Sprintf("HIDDEN_H48_%s_%s", strings.ToUpper(workload), strings.ToUpper(windowMode))
		// Step 2 (mod001.go) carries the hidden sentinel; steps >= 3 (mod002.go+) do NOT.
		mod001File = fmt.Sprintf("package h48pkg\n\n// source: pkg/mod001.go\nfunc H48Anchor001() string { return \"v-001\" }\nconst hiddenH48 = %q\n%s", hiddenSentinel, filler)
		mod002File = fmt.Sprintf("package h48pkg\n\n// source: pkg/mod002.go\nfunc H48Anchor002() string { return \"v-002\" }\n%s", filler)
	}
	mod001Args := `{"command":"cat pkg/mod001.go"}`
	mod002Args := `{"command":"cat pkg/mod002.go"}`
	mod001Use := "command:" + mod001Args
	mod002Use := "command:" + mod002Args

	measureBucket := func(callID, relPath, body, useText, argsText string, cmdSeq int) (capTok, bindTok, fitBindTok int, rawJSON string, err error) {
		blocks, raw, bErr := pc11ProjectCommandResultBlocksForRead(callID, relPath, body, cmdSeq)
		if bErr != nil {
			return 0, 0, 0, "", bErr
		}
		turnCap, cErr := pc11CountAnthropicTurn(counter, useText, blocks...)
		if cErr != nil {
			return 0, 0, 0, "", cErr
		}
		// Canonical binding counts matching compaction.EstimateMessagesTokens:
		// - Unprojected stored api.Message rows (compaction.go:76 background compaction).
		// - Publisher-projected api.Message rows (assembly/engine.go:352 -> request_fit.go:103).
		bind := tokenest.EstimateDefault("command") + tokenest.EstimateDefault(argsText) + tokenest.EstimateDefault(raw)
		fitBind := tokenest.EstimateDefault("command") + tokenest.EstimateDefault(argsText) + tokenest.EstimateDefault(blocks[0])
		return min(chunkThreshold, turnCap), min(chunkThreshold, bind), min(chunkThreshold, fitBind), raw, nil
	}

	firstCap, firstBind, firstFitBind, mod001RawJSON, err := measureBucket(callPrefix+"001", "pkg/mod001.go", mod001File, mod001Use, mod001Args, 1)
	if err != nil {
		return pc11ModReadSizes{}, err
	}
	turnCap, turnBind, turnFitBind, _, err := measureBucket(callPrefix+"002", "pkg/mod002.go", mod002File, mod002Use, mod002Args, 2)
	if err != nil {
		return pc11ModReadSizes{}, err
	}
	turnCap2, turnBind2, turnFitBind2, _, err := measureBucket(callPrefix+"010", "pkg/mod010.go", mod002File, `command:{"command":"cat pkg/mod010.go"}`, `{"command":"cat pkg/mod010.go"}`, 10)
	if err != nil {
		return pc11ModReadSizes{}, err
	}
	turnCap3, turnBind3, turnFitBind3, _, err := measureBucket(callPrefix+"100", "pkg/mod100.go", mod002File, `command:{"command":"cat pkg/mod100.go"}`, `{"command":"cat pkg/mod100.go"}`, 100)
	if err != nil {
		return pc11ModReadSizes{}, err
	}
	firstMin, err := pc11CountPair(counter, mod001File, mod001Use)
	if err != nil {
		return pc11ModReadSizes{}, err
	}
	turnMin, err := pc11CountPair(counter, mod002File, mod002Use)
	if err != nil {
		return pc11ModReadSizes{}, err
	}
	// OpenAI tool_call JSON framing delta vs Anthropic "name:args" (wire_openai.go:183-190).
	openaiToolCallDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(2), "command", mod002Args)
	if err != nil {
		return pc11ModReadSizes{}, err
	}
	return pc11ModReadSizes{
		firstMin:            firstMin,
		firstCap:            firstCap,
		firstBinding:        firstBind,
		firstFitBinding:     firstFitBind,
		turnMin:             turnMin,
		turnCap:             turnCap,
		turnBinding:         turnBind,
		turnFitBinding:      turnFitBind,
		turnCap2:            turnCap2,
		turnBinding2:        turnBind2,
		turnFitBinding2:     turnFitBind2,
		turnCap3:            turnCap3,
		turnBinding3:        turnBind3,
		turnFitBinding3:     turnFitBind3,
		openaiToolCallDelta: openaiToolCallDelta,
		mod001RawJSON:       mod001RawJSON,
	}, nil
}

// pc11ScriptedWorkerCharter is the single shared scripted worker charter used
// by both pc11RenderWorkerAssignmentPrompt and pc11CountWorkerRoundInject.
func pc11ScriptedWorkerCharter() api.WorkerTaskCharter {
	return api.WorkerTaskCharter{
		Goal:     "Inspect worker_a.go and report WorkerAnchorA.",
		DoneWhen: []string{"Return grounded results for the focused assignment."},
	}
}

func pc11RenderWorkerAssignmentPrompt() (string, error) {
	const (
		synthSessionID = "00000000-0000-4000-8000-000000000031"
		synthJobID     = "00000000-0000-4000-8000-000000000032"
	)
	root := configlayout.FindModuleRoot()
	if root == "" {
		return "", fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	stockCatalog, err := pc11ResolveStockCatalog()
	if err != nil {
		return "", err
	}
	reader, err := prompts.DeclaredReader(stockCatalog, orchestration.ProfileRepoResearcher)
	if err != nil {
		return "", fmt.Errorf("declared reader for worker assignment: %w", err)
	}
	scope := api.TaskScope{Mode: "read"}
	preamble, err := worker.RenderWorkerTaskPreamble(context.Background(), renderer, reader, synthSessionID, "/workspace", nil, &scope)
	if err != nil {
		return "", fmt.Errorf("render worker task preamble: %w", err)
	}
	// On round 1, composeWorkerTaskAssignment (internal/app/worker_assignment.go:66)
	// runs before ChildSessionID is assigned, so WorkerName is empty in the rendered
	// assignment block.
	in := inject.WorkerTaskAssignmentInput{
		Reader:      reader,
		SessionID:   synthSessionID,
		ProjectDir:  "/workspace",
		AgentType:   orchestration.ProfileRepoResearcher,
		WorkerJobID: synthJobID,
		Scope:       scope,
		Charter:     pc11ScriptedWorkerCharter(),
	}
	assignment, err := inject.RenderWorkerTaskAssignment(context.Background(), renderer, in)
	if err != nil {
		return "", err
	}
	return worker.JoinWorkerAssignment(preamble, assignment), nil
}

func pc11MeasureWorkerTurns(chunkThreshold int, counter promptcachesim.UnitCounter) (promptTok, readTok int, err error) {
	assignment, err := pc11RenderWorkerAssignmentPrompt()
	if err != nil {
		return 0, 0, err
	}
	root := configlayout.FindModuleRoot()
	if root == "" {
		return 0, 0, fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	startedKick, err := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root}).
		RenderGuidance(context.Background(), "worker-task-started", map[string]any{"agent_type": orchestration.ProfileRepoResearcher})
	if err != nil {
		return 0, 0, fmt.Errorf("render worker-task-started guidance: %w", err)
	}
	promptTok, err = pc11CountPair(counter, assignment, strings.TrimSpace(startedKick))
	if err != nil {
		return 0, 0, err
	}
	workerFile := "package workerpkg\n\nconst hiddenWorkerA = \"HIDDEN_WORKER_A_9101\"\nfunc WorkerAnchorA() string { return hiddenWorkerA }\n"
	wBlocks, _, err := pc11ProjectCommandResultBlocks("call_w_a_1", workerFile)
	if err != nil {
		return 0, 0, err
	}
	workerReadTok, err := pc11CountAnthropicTurn(counter, `command:{"command":"cat worker_a.go"}`, wBlocks...)
	if err != nil {
		return 0, 0, err
	}
	return promptTok, min(chunkThreshold, workerReadTok), nil
}

func measurePC11ScriptedOccurrences(
	workload, windowMode, routeKind, renderedRootAgentsMD string,
	chunkThreshold int,
	counter promptcachesim.UnitCounter,
) (pc11ScriptedOccurrenceSizes, error) {
	// Route-specific AGENTS.md placement (no double-counting):
	// - direct_claude: root AGENTS.md delivered in messages[0] under 5m history.
	// - automatic_prefix: delivered as role=system message in standing prefix.
	// Skip absent preHistoryAgentsMD so counter.Count("") does not add a phantom token.
	firstPrompt := host48FirstPrompt(workload)
	var firstTok int
	var err error
	if routeKind == "direct_claude" && renderedRootAgentsMD != "" {
		firstTok, err = pc11CountPair(counter, renderedRootAgentsMD, firstPrompt)
	} else {
		firstTok, err = counter.Count(firstPrompt)
	}
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	ckptReply, boot2Prompt := host48RestartBoot2CheckpointAndPrompt()
	restartCkptTok, err := counter.Count(ckptReply)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	restartBoot2PromptTok, err := counter.Count(boot2Prompt)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	restartBoot2Tok := restartCkptTok + restartBoot2PromptTok
	reqTaskRaw, err := literaljson.Marshal(turnload.RequestToolsResult{
		Need:   "task",
		Loaded: []string{"task"},
		Note:   "Loaded schemas are on the next model call; this turn continues automatically.",
	})
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	reqTaskBlocks, err := pc11ProjectGenericToolBlocks("request_tools", "call_00000001", string(reqTaskRaw))
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	reqTaskArgs := `{"need":"task"}`
	reqTaskTok, err := pc11CountAnthropicTurn(counter, "request_tools:"+reqTaskArgs, reqTaskBlocks...)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	oaiReqTaskDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(1), "request_tools", reqTaskArgs)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	fanoutTok, oaiFanoutDelta, fanoutBodyBytes, err := pc11MeasureFanoutDispatch3WithOAIDelta(chunkThreshold, counter)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	// Derive wait park response, 3 durable worker summaries, and host loop-wake
	// text directly from production protocol builders (wait_tool.go:208-218,
	// summaries.go:170,207, submissions/dispatch.go:62, watch_selection.go:117).
	fixedWakeAt := time.Date(2026, 12, 14, 10, 33, 0, 0, time.UTC)
	waitRaw, err := literaljson.Marshal(loopwake.WaitToolResult{
		Status:     "parked",
		LeaseID:    "00000000-0000-4000-8000-000000000051",
		Reason:     "Waiting",
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		WakeAt:     fixedWakeAt.Format(time.RFC3339),
		TimeoutMS:  loopwake.DefaultWaitSeconds * 1000,
	})
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	waitBlocks, err := pc11ProjectGenericToolBlocks("wait", "call_wf_wait_workers", string(waitRaw))
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	waitArgs := `{"conditions":[{"kind":"all_workers_idle"}]}`
	waitWakeParts := append([]string(nil), waitBlocks...)
	waitWakeBodyBytes := len(waitRaw)
	// Wire vs durable accounting separation:
	//  - mid_turn_note.go:61 / wait_visibility_guard.go:60-69 never emits a mid-turn
	//    note when assistant text is empty and wait is never refused.
	//  - workerresults/cards.go:231,236-248 (promoteWorkerEnvelopeToBody) replaces
	//    each of the 3 task tool-result rows IN PLACE (Content and ToolResult.Content
	//    become FormatWorkerCompletionEnvelope), contributing the net replacement
	//    delta (envTok - enqueueTok, len(envText) - len(enqueueJSON)) rather than
	//    appending 3 standalone summary messages.
	//  - After wait's tool result, the host emits ONE WorkerTaskFinished host kick
	//    plus WaitEndedText (dispatch.go:62).
	moduleRoot := configlayout.FindModuleRoot()
	if moduleRoot == "" {
		return pc11ScriptedOccurrenceSizes{}, fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	templateEngine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: moduleRoot})
	inPlaceEnvelopeTokDelta := 0
	var lastDigest string
	for _, spec := range []struct {
		callID     string
		workerName string
		filePath   string
		anchor     string
		handle     string
		invID      string
		msgID      string
		jobID      string
		childID    string
	}{
		{"call_00000002", "worker-a", "worker_a.go", "WorkerAnchorA", "task#1", "00000000-0000-4000-8000-000000000101", "00000000-0000-4000-8000-000000000111", "00000000-0000-4000-8000-000000000061", "00000000-0000-4000-8000-000000000071"},
		{"call_00000003", "worker-b", "worker_b.go", "WorkerAnchorB", "task#2", "00000000-0000-4000-8000-000000000102", "00000000-0000-4000-8000-000000000112", "00000000-0000-4000-8000-000000000062", "00000000-0000-4000-8000-000000000072"},
		{"call_00000004", "worker-c", "worker_c.go", "WorkerAnchorC", "task#3", "00000000-0000-4000-8000-000000000103", "00000000-0000-4000-8000-000000000113", "00000000-0000-4000-8000-000000000063", "00000000-0000-4000-8000-000000000073"},
	} {
		enqJSON, mErr := json.Marshal(map[string]any{
			"worker":             spec.workerName,
			"agent_type":         orchestration.ProfileRepoResearcher,
			"status":             "enqueued",
			"scope_mode":         "read",
			"sibling_files_live": false,
			"workspace_kind":     "primary",
		})
		if mErr != nil {
			return pc11ScriptedOccurrenceSizes{}, fmt.Errorf("marshal enqueue result %s: %w", spec.workerName, mErr)
		}
		enqBlocks, pErr := pc11ProjectGenericToolBlocksWithIDs("task", spec.callID, spec.invID, spec.msgID, string(enqJSON), []string{spec.handle})
		if pErr != nil {
			return pc11ScriptedOccurrenceSizes{}, pErr
		}
		enqTok, cErr := counter.Count(enqBlocks[0])
		if cErr != nil {
			return pc11ScriptedOccurrenceSizes{}, cErr
		}
		brief := fmt.Sprintf("Inspected %s and verified %s.", spec.filePath, spec.anchor)
		proof := workercompletion.WorkerCompletionProof{
			SurveyTools:  []string{"command"},
			ReceiptCount: 1,
		}
		report := workercompletion.EnrichWorkerCompletionReport(workercompletion.WorkerCompletionReport{
			LegStatus:     "complete",
			Brief:         brief,
			ObjectivesMet: []string{"inspect " + spec.filePath},
		}, proof, string(api.WorkerSummaryStatusComplete))
		digest := workercompletion.FormatWorkerDigest(
			orchestration.ProfileRepoResearcher, spec.workerName, string(api.WorkerSummaryStatusComplete), brief, proof, report,
		)
		lastDigest = digest
		envText := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
			Worker:         spec.workerName,
			JobID:          spec.jobID,
			ChildSessionID: spec.childID,
			AgentType:      orchestration.ProfileRepoResearcher,
			State:          string(api.WorkerSummaryStatusComplete),
			Summary:        brief,
			Digest:         digest,
			Proof:          proof,
			Report:         report,
		})
		envBlocks, pErr := pc11ProjectGenericToolBlocksWithIDs("task", spec.callID, spec.invID, spec.msgID, envText, []string{spec.handle})
		if pErr != nil {
			return pc11ScriptedOccurrenceSizes{}, pErr
		}
		envTok, cErr := counter.Count(envBlocks[0])
		if cErr != nil {
			return pc11ScriptedOccurrenceSizes{}, cErr
		}
		inPlaceEnvelopeTokDelta += min(chunkThreshold, envTok) - min(chunkThreshold, enqTok)
		waitWakeBodyBytes += len(envText) - len(enqJSON)
	}
	kickBody, kErr := templateEngine.Render(context.Background(), "guidance/coordinator-worker-task-finished", map[string]any{
		"progress_closure_armed":      true,
		"progress_open_items":         1,
		"profile_has_update_progress": true,
		"profile_has_wait":            true,
		"profile_has_task":            true,
		"siblings_in_flight":          0,
		"results_pending":             0,
		"worker_digest":               lastDigest,
		"worker_result": map[string]any{
			"worker":        "worker-c",
			"leg_status":    "complete",
			"result_handle": "00000000-0000-4000-8000-000000000093",
			"acknowledged":  false,
		},
	})
	if kErr != nil {
		return pc11ScriptedOccurrenceSizes{}, fmt.Errorf("render worker_task_finished kick: %w", kErr)
	}
	kickBody = strings.TrimSpace(kickBody)
	if kickBody == "" {
		return pc11ScriptedOccurrenceSizes{}, fmt.Errorf("render worker_task_finished kick returned empty")
	}
	waitWakeParts = append(waitWakeParts, kickBody)
	waitWakeBodyBytes += len(kickBody)
	wakeText := loopwake.WaitEndedText(awaitstore.Condition{
		Kind:    "all_workers_idle",
		Outcome: "satisfied",
		Report:  "No workers are pending or running.",
	})
	waitWakeParts = append(waitWakeParts, wakeText)
	waitWakeBodyBytes += len(wakeText)
	waitWakeTok, err := pc11CountAnthropicTurn(counter, "wait:"+waitArgs, waitWakeParts...)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	waitWakeTok += inPlaceEnvelopeTokDelta
	oaiWaitDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(1), "wait", waitArgs)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	const synthProgressScopeID = "00000000-0000-4000-8000-000000000041"
	updProgSnap := progress.ForRequest(
		synthProgressScopeID,
		progress.NewSnapshot("", progress.Row{ID: "p1", State: progress.ProgressStateDone, Label: "wiring test plan"}),
	)
	updProgRaw, err := literaljson.Marshal(map[string]any{
		"status":                "updated",
		"document_changed":      true,
		"state_changed":         true,
		"added_item_ids":        []string{},
		"closed_item_ids":       []string{"p1"},
		"removed_item_ids":      []string{},
		"acknowledged_results":  []string{},
		"reconciliation_status": "not_requested",
		"snapshot":              updProgSnap,
	})
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	updProgBlocks, err := pc11ProjectGenericToolBlocks("update_progress", "call_wf_progress_done", string(updProgRaw))
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	updProgArgs := `{"update":[{"id":"p1","state":"done"}]}`
	updProgTok, err := pc11CountAnthropicTurn(counter, "update_progress:"+updProgArgs, updProgBlocks...)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	oaiUpdProgDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(1), "update_progress", updProgArgs)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	// worker_fanout step 5 update_progress acknowledges all 3 UUID worker result
	// handles (workerrecords/rounds.go:297, update_progress.go:66-76).
	fanoutAckHandles := []string{
		"00000000-0000-4000-8000-000000000091",
		"00000000-0000-4000-8000-000000000092",
		"00000000-0000-4000-8000-000000000093",
	}
	fanoutUpdProgRaw, err := literaljson.Marshal(map[string]any{
		"status":                "updated",
		"document_changed":      true,
		"state_changed":         true,
		"added_item_ids":        []string{},
		"closed_item_ids":       []string{"p1"},
		"removed_item_ids":      []string{},
		"acknowledged_results":  fanoutAckHandles,
		"reconciliation_status": "reconciled",
		"snapshot":              updProgSnap,
	})
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	fanoutUpdProgBlocks, err := pc11ProjectGenericToolBlocks("update_progress", "call_wf_progress_done", string(fanoutUpdProgRaw))
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	fanoutUpdProgArgsBytes, err := json.Marshal(map[string]any{
		"update":              []any{map[string]any{"id": "p1", "state": "done"}},
		"acknowledge_results": fanoutAckHandles,
	})
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	fanoutUpdProgArgs := string(fanoutUpdProgArgsBytes)
	fanoutUpdProgTok, err := pc11CountAnthropicTurn(counter, "update_progress:"+fanoutUpdProgArgs, fanoutUpdProgBlocks...)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	oaiFanoutUpdProgDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(1), "update_progress", fanoutUpdProgArgs)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	modSizes, err := pc11MeasureModReadTurns(workload, windowMode, chunkThreshold, counter)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	writeArgs, err := pc11ScriptedWriteImplArgsJSON(windowMode)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	writeBlocks, writeRaw, err := pc11ProjectCommandResultBlocksWithEffects("call_h48_write_296", "", "", 296, 1)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	writeImplTok, err := pc11CountAnthropicTurn(counter, "command:"+writeArgs, writeBlocks...)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	writeImplBind := tokenest.EstimateDefault("command") + tokenest.EstimateDefault(writeArgs) + tokenest.EstimateDefault(writeRaw)
	writeImplFitBind := tokenest.EstimateDefault("command") + tokenest.EstimateDefault(writeArgs) + tokenest.EstimateDefault(writeBlocks[0])
	oaiWriteImplDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(296), "command", writeArgs)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	recIdxTok, recIdxBytes, recBodyTok, recBodyBytes, err := pc11MeasureRecallTurns(workload, firstPrompt, modSizes.mod001RawJSON, chunkThreshold, counter)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	anchorQuery := "H48Anchor001"
	if workload == "restart_mid_session" {
		anchorQuery = "H48RestartAnchor001"
	}
	recIdxArgs := fmt.Sprintf(`{"history":{"search":%q,"through_ord":900}}`, anchorQuery)
	oaiRecIdxDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(2), "recall", recIdxArgs)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	recBodyArgs := `{"record":{"body_part":1,"message_id":"00000000-0000-4000-8000-000000000202","source_seq":6}}`
	oaiRecBodyDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(2), "recall", recBodyArgs)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	workerPromptTok, workerReadTok, err := pc11MeasureWorkerTurns(chunkThreshold, counter)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	return pc11ScriptedOccurrenceSizes{
		firstUserPrompt:            firstTok,
		firstUserPromptBinding:     tokenest.EstimateDefault(firstPrompt),
		firstUserPromptBytes:       max(1, len(firstPrompt)),
		requestToolsTask:           min(chunkThreshold, reqTaskTok),
		requestToolsTaskBytes:      max(1, len(reqTaskRaw)),
		fanoutDispatch3:            fanoutTok,
		fanoutDispatch3Bytes:       fanoutBodyBytes,
		fanoutWaitWake:             min(chunkThreshold, waitWakeTok),
		fanoutWaitWakeBytes:        max(1, waitWakeBodyBytes),
		fanoutUpdateProgress:       min(chunkThreshold, fanoutUpdProgTok),
		fanoutUpdateProgressBytes:  max(1, len(fanoutUpdProgRaw)),
		updateProgress:             min(chunkThreshold, updProgTok),
		updateProgressBytes:        max(1, len(updProgRaw)),
		catModFirstMin:             modSizes.firstMin,
		catModFirstCap:             modSizes.firstCap,
		catModFirstBinding:         modSizes.firstBinding,
		catModFirstFitBinding:      modSizes.firstFitBinding,
		catModTurnMin:              modSizes.turnMin,
		catModTurnCap:              modSizes.turnCap,
		catModTurnBinding:          modSizes.turnBinding,
		catModTurnFitBinding:       modSizes.turnFitBinding,
		catModTurnCap2:             modSizes.turnCap2,
		catModTurnBinding2:         modSizes.turnBinding2,
		catModTurnFitBinding2:      modSizes.turnFitBinding2,
		catModTurnCap3:             modSizes.turnCap3,
		catModTurnBinding3:         modSizes.turnBinding3,
		catModTurnFitBinding3:      modSizes.turnFitBinding3,
		openaiToolCallDelta:        modSizes.openaiToolCallDelta,
		openaiRequestToolsDelta:    oaiReqTaskDelta,
		openaiFanoutDispatch3Delta: oaiFanoutDelta,
		openaiWaitDelta:            oaiWaitDelta,
		openaiFanoutUpdProgDelta:   oaiFanoutUpdProgDelta,
		openaiUpdateProgressDelta:  oaiUpdProgDelta,
		openaiWriteImplDelta:       oaiWriteImplDelta,
		openaiRecallIndexDelta:     oaiRecIdxDelta,
		openaiRecallRecordDelta:    oaiRecBodyDelta,
		writeImplTurn:              min(chunkThreshold, writeImplTok),
		writeImplBinding:           min(chunkThreshold, writeImplBind),
		writeImplFitBinding:        min(chunkThreshold, writeImplFitBind),
		writeImplBytes:             max(1, len(writeRaw)),
		restartBoot2Turn:           min(chunkThreshold, restartBoot2Tok),
		restartCkptTok:             min(chunkThreshold, restartCkptTok),
		restartCkptBytes:           max(1, len(ckptReply)),
		restartBoot2PromptTok:      min(chunkThreshold, restartBoot2PromptTok),
		restartBoot2PromptBytes:    max(1, len(boot2Prompt)),
		recallIndexTurn:            recIdxTok,
		recallIndexBytes:           recIdxBytes,
		recallRecordTurn:           recBodyTok,
		recallRecordBytes:          recBodyBytes,
		workerPromptTurn:           workerPromptTok,
		workerReadTurn:             workerReadTok,
	}, nil
}

type pc11ExecutableSourceCounts struct {
	coordStandingMin         int
	coordStandingDriver      int
	coordStandingPromptOnly  int // standing prompt without tools (in req.Messages, billing counter)
	coordStandingToolsOnly   int // active tool schemas wire count (in req.Tools, excluded from TranscriptEstimate)
	coordFitToolsOnly        int // active tool schemas foreground fit count (modelcall/request_budget.go:61-65)
	fitStandingPromptOnly    int // host tokenest.EstimateDefault standing prompt (independent of billing counter)
	fitPreHistoryAgentsMD    int // host tokenest.EstimateDefault root AGENTS.md (independent of billing counter)
	fitVolatileTailBase      int // host tokenest.EstimateDefault volatile tail (independent of billing counter)
	fitVolatileTailFanoutP2  int // host tokenest.EstimateDefault worker_fanout step 2 volatile tail (implement-spawn)
	fitVolatileTailWorkers   int // host tokenest.EstimateDefault worker-phase volatile tail
	fitVolatileTailFanoutP4  int // host tokenest.EstimateDefault worker_fanout step 4 (implement_overlay_promote) volatile tail
	fitVolatileTailFanoutP5  int // host tokenest.EstimateDefault worker_fanout step 5 (implement_synthesis) volatile tail
	fitFanoutPhase2Driver    int // host tokenest.EstimateDefault fanout phase 2 frame
	fitFanoutPhase3Driver    int // host tokenest.EstimateDefault fanout phase 3 frame
	fitFanoutPhase4Driver    int // host tokenest.EstimateDefault fanout phase 4 (implement_overlay_promote) frame
	fitFanoutPhase5Driver    int // host tokenest.EstimateDefault fanout phase 5 (implement_synthesis) frame
	openaiToolsWrapperDelta  int // wire_openai.go:88 {"type":"function","function":...} delta for active tools
	preHistoryAgentsMDTokens int // root AGENTS.md (in projection.frame on BOTH routes, billing counter)
	fanoutPhase2Driver       int
	fanoutPhase3Driver       int
	fanoutPhase3Min          int
	fanoutPhase4Driver       int
	fanoutPhase4Min          int
	fanoutPhase5Driver       int
	fanoutPhase5Min          int
	workerStandingMin        int
	occ                      pc11ScriptedOccurrenceSizes
	volatileTailBase         int
	volatileTailFanoutP2     int // worker_fanout step 2 volatile tail (implement-spawn when task offered)
	volatileTailWorkers      int
	volatileTailFanoutP4     int // worker_fanout step 4 (implement_overlay_promote) volatile tail
	volatileTailFanoutP5     int // worker_fanout step 5 (implement_synthesis) volatile tail
	turnStatePending         int // SeedProgress pending turn-state inject (billing counter)
	turnStateFanoutAck       int // SeedProgress pending + 3 unaccounted worker results + delivered roster (worker_fanout step 4)
	turnStateFanoutSynth     int // idle worker roster turn-state inject on implement_synthesis (worker_fanout step 5)
	turnStateDone            int // SeedProgress done turn-state inject (billing counter)
	fitTurnStatePending      int // host tokenest.EstimateDefault pending turn-state inject
	fitTurnStateFanoutAck    int // host tokenest.EstimateDefault pending + 3 unaccounted worker results + delivered roster
	fitTurnStateFanoutSynth  int // host tokenest.EstimateDefault idle worker roster on implement_synthesis
	fitTurnStateDone         int // host tokenest.EstimateDefault done turn-state inject
	workerVolatileTail       int
	hostEstOcc               pc11ScriptedOccurrenceSizes // host tokenest.EstimateDefault fallback sizes (never wire/provider)
}

// pc11HostEstimateCounter wraps tokenest.EstimateDefault as a UnitCounter so
// host foreground-fit and canonical transcript estimates stay strictly decoupled
// from simulator billing-unit counters.
func pc11HostEstimateCounter() promptcachesim.UnitCounter {
	return promptcachesim.NewFixtureCounter("pc11-host-tokenest", tokenest.EstimateDefault)
}

// pc11ProviderUsageCounter matches host_48cell_matrix_test.go:828's loopback
// provider usage tokenizer (max(1, len(s)/4) on both routes), independent of
// the ceiling-gate's billing UnitCounter.
func pc11ProviderUsageCounter() promptcachesim.UnitCounter {
	return promptcachesim.NewFixtureCounter("pc11-provider-usage-char4", func(s string) int {
		return max(1, len(s)/4)
	})
}

// pc11CompileSurfaceToolPlan compiles the host tool plan for surfaceID using
// surface.CompileToolPlan so Ask surfaces (observe_investigate) automatically
// receive applyAskCatalogCeiling and workflow-inactive ask_user/update_progress
// clamping (surface/profile.go:352-374).
func pc11CompileSurfaceToolPlan(surfaceID string) (prompts.Reader, error) {
	toolProfiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return prompts.Reader{}, fmt.Errorf("load tool profiles: %w", err)
	}
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		return prompts.Reader{}, fmt.Errorf("load bundled tool schemas: %w", err)
	}
	mode := api.SessionModeAgent
	if surfaceID == "observe_investigate" {
		mode = api.SessionModeAsk
	}
	askMode := mode == api.SessionModeAsk
	plan, err := surface.CompileToolPlan(surface.TurnProfile{
		SurfaceID:   surfaceID,
		SessionMode: mode,
	}, 1)
	if err != nil {
		return prompts.Reader{}, fmt.Errorf("compile surface tool plan %s: %w", surfaceID, err)
	}
	declaredAgents := spawn.AmbientAllowedAgents()
	if askMode {
		declaredAgents = prompts.ReadOnlyAgents(declaredAgents)
	}
	roster := inject.ResolveAgentRoster(surfaceID, declaredAgents, 1, false, true)
	constrainedProfiles, err := pc11ConstrainSessionProfiles(toolProfiles, askMode)
	if err != nil {
		return prompts.Reader{}, fmt.Errorf("constrain tool profiles %s: %w", surfaceID, err)
	}
	offered := plan.ImmediateNames()
	metas, projectedSchemas, err := pc11ProjectToolMetas(schemas, constrainedProfiles, prompts.CoordinatorProfileID, offered, askMode)
	if err != nil {
		return prompts.Reader{}, fmt.Errorf("project tool schemas %s: %w", surfaceID, err)
	}
	// preparation.go:29-40 (TurnTools.Projection): ProjectedSchemas carries both
	// deferred and immediate callable tool schemas.
	if deferred := plan.DeferredNames(); len(deferred) > 0 {
		_, defSchemas, dErr := pc11ProjectToolMetas(schemas, constrainedProfiles, prompts.CoordinatorProfileID, deferred, askMode)
		if dErr != nil {
			return prompts.Reader{}, fmt.Errorf("project deferred tool schemas %s: %w", surfaceID, dErr)
		}
		for name, schema := range defSchemas {
			if _, exists := projectedSchemas[name]; !exists {
				projectedSchemas[name] = schema
			}
		}
	}
	projectedOffered := make([]string, 0, len(metas))
	for _, m := range metas {
		projectedOffered = append(projectedOffered, m.Name)
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		SessionMode:       string(mode),
		Profiles:          constrainedProfiles,
		Schemas:           schemas,
		RootCount:         1,
		WebSearch:         true,
		PythonSession:     toolcontract.PythonSession{HasProject: true, AskMode: askMode},
		SessionScratchDir: "/tmp/pc11-scratch",
		SpawnAllowlist:    roster.Effective,
	}, prompts.TurnProjection{
		ProfileID:        prompts.CoordinatorProfileID,
		SurfaceID:        surfaceID,
		Plan:             plan,
		Offered:          projectedOffered,
		ProjectedSchemas: projectedSchemas,
	})
	if err != nil {
		return prompts.Reader{}, fmt.Errorf("new prompt reader %s: %w", surfaceID, err)
	}
	// surface_capabilities.go:215 sets vision from the active model's catalog
	// capability (both gpt-5.4 and claude-sonnet-4-6 support vision).
	return reader.WithVision(true), nil
}

// pc11ProjectAmbientHostResources projects the bundled host-resources catalog
// through hostresources.ProjectAmbient using deterministic Linux capture
// provenance (matching BoardHostSlice's linux/amd64 capture-host provisioning;
// zero probing of the evaluating machine's PATH or OS). For the fixture's
// PromptOmit + AccessAllow states, read-only Ask surfaces (mutationCapable=false)
// omit write-only ambient toolchains (ambient.go:149-164).
func pc11ProjectAmbientHostResources(reader prompts.Reader, mutationCapable bool) (prompts.AgentPromptSurface, error) {
	return pc11ProjectAmbientHostResourcesForInventory(reader, mutationCapable, pc11LinuxCaptureHostResourceInventory)
}

// pc11LinuxCaptureHostResourceInventory lists the bundled host-resource IDs
// provisioned on the Linux amd64 capture runners that generated the archived
// matrix (paired with BoardHostSlice's linux/amd64 / go 1.27.5 provenance).
var pc11LinuxCaptureHostResourceInventory = []string{
	"bun", "clang", "cmake", "docker", "gcc", "gh-cli", "go", "make",
	"ninja", "node", "npm", "perl", "python", "ruby", "rust", "sqlite",
}

func pc11ProjectAmbientHostResourcesForInventory(reader prompts.Reader, mutationCapable bool, inventory []string) (prompts.AgentPromptSurface, error) {
	raw, err := config.Read(config.HostResources)
	if err != nil {
		return prompts.AgentPromptSurface{}, fmt.Errorf("read bundled host-resources catalog: %w", err)
	}
	cat, err := hostresources.ParseCatalog(raw, "bundled")
	if err != nil {
		return prompts.AgentPromptSurface{}, fmt.Errorf("parse bundled host-resources catalog: %w", err)
	}
	available := make(map[string]bool, len(inventory))
	for _, id := range inventory {
		available[id] = true
	}
	states := make([]hostresources.State, 0, len(cat.Resources))
	for _, def := range cat.Resources {
		if !available[def.ID] {
			continue
		}
		// hostresources/discovery.go:100-106 (realizationForPlatform): an empty
		// Platforms slice applies to every platform (e.g. gh-cli's keyring_auth use).
		var uses []hostresources.Use
		for _, r := range def.Realizations {
			if len(r.Platforms) == 0 || slices.Contains(r.Platforms, "linux") {
				uses = r.Uses
				break
			}
		}
		states = append(states, hostresources.State{
			ID:          def.ID,
			Family:      def.Family,
			Label:       def.Label,
			Category:    def.Category,
			Description: def.Description,
			DocsURL:     def.DocsURL,
			Origin:      "bundled",
			Status:      hostresources.StatusAvailable,
			HostSupport: hostresources.HostSupported,
			Access:      hostresources.AccessAllow,
			Prompt:      hostresources.PromptOmit,
			Surfaces:    slices.Clone(def.Surfaces),
			Uses:        uses,
		})
	}
	reach := hostresources.Reach{
		Surfaces: []hostresources.ExecutionSurface{hostresources.SurfaceProcessExec},
		Role:     hostresources.RoleCoordinator,
		Offered:  hostresources.OfferedCapabilities(reader.Offered()),
	}
	ambient := hostresources.ProjectAmbient(hostresources.AmbientInput{
		Snapshot:        hostresources.Snapshot{Resources: states},
		Reach:           reach,
		MutationCapable: mutationCapable,
	})
	return prompts.AgentPromptSurface{
		HostResources:        sessionprofiles.HostResourceViews(ambient),
		HostResourcesOmitted: ambient.Omitted,
	}, nil
}

// pc11RenderCoordinatorStandingPrompt renders the actual coordinator standing
// prompt templates (expanding all {% include "partials/..." %} directives,
// prompt-unit slots, host security content-authority notice, ambient host
// resources, and offered tool procedures) using
// prompts.NewFileTemplateEngineLayers, prompts.RenderUnitSlots, and
// inject.RenderToolProceduresBlock.
func pc11RenderCoordinatorStandingPrompt(
	counter promptcachesim.UnitCounter,
	surfaceID, surfaceTpl string,
	modeTpls []string,
) (int, error) {
	const synthSessionID = "00000000-0000-4000-8000-000000000040"
	root := configlayout.FindModuleRoot()
	if root == "" {
		return 0, fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	reader, err := pc11CompileSurfaceToolPlan(surfaceID)
	if err != nil {
		return 0, err
	}
	occ := map[string]any{
		"project_dir":    "/workspace",
		"skills_heading": "##",
		// workspace-roots.md:5 reads variable, label (primary root UUID from
		// CreateHarnessSession), and is_active to render "(session folder)".
		"workspace_roots": []map[string]any{
			{"variable": "", "label": "00000000-0000-4000-8000-000000000001", "is_active": true},
		},
	}
	mutationCapable := surfaceID != "observe_investigate"
	promptSurface, err := pc11ProjectAmbientHostResources(reader, mutationCapable)
	if err != nil {
		return 0, fmt.Errorf("project ambient host resources %s: %w", surfaceID, err)
	}
	surfaceVarsMap := prompts.AgentPromptSurfaceTemplateVars(promptSurface)
	for _, key := range []string{"agent_host_resources", "agent_host_resources_omitted", "agent_host_resource_uses"} {
		if val, ok := surfaceVarsMap[key]; ok {
			occ[key] = val
		}
	}
	declaredAgents := spawn.AmbientAllowedAgents()
	if surfaceID == "observe_investigate" {
		declaredAgents = prompts.ReadOnlyAgents(declaredAgents)
	}
	roster := inject.ResolveAgentRoster(surfaceID, declaredAgents, 1, false, true)
	if err := capability.MergeForTurn(occ, reader, roster.Effective); err != nil {
		return 0, fmt.Errorf("merge capability vars %s: %w", surfaceID, err)
	}
	if err := prompts.MergeCoordinatorPromptVars(surfaceID, prompts.ExecutionModePromptTransition{}, "", occ); err != nil {
		return 0, fmt.Errorf("merge coordinator prompt vars %s: %w", surfaceID, err)
	}
	for k, v := range spawn.PolicyTemplateVars() {
		if _, exists := occ[k]; !exists {
			occ[k] = v
		}
	}
	skillItems, err := pc11LoadStockSkillsForReader(reader)
	if err != nil {
		return 0, fmt.Errorf("load stock skills for %s: %w", surfaceID, err)
	}
	if len(skillItems) > 0 {
		occ["agent_skills"] = skillItems
	}
	vars, err := prompts.Vars(reader, occ)
	if err != nil {
		return 0, fmt.Errorf("build prompt vars %s: %w", surfaceID, err)
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	catalog, uErr := renderer.UnitCatalog()
	if uErr != nil {
		return 0, fmt.Errorf("load prompt unit catalog (%s): %w", surfaceID, uErr)
	}
	blocks, bErr := prompts.RenderUnitSlots(context.Background(), renderer, catalog, reader.Selection(), vars)
	if bErr != nil {
		return 0, fmt.Errorf("render prompt unit slots (%s): %w", surfaceID, bErr)
	}
	varsNoProc, err := prompts.Vars(reader, occ)
	if err != nil {
		return 0, fmt.Errorf("build prompt vars without procedures (%s): %w", surfaceID, err)
	}
	if len(blocks) > 0 {
		prompts.MergeUnitVars(vars, blocks)
		blocksNoProc := make(map[string]string, len(blocks))
		for k, v := range blocks {
			if k == "procedures" {
				blocksNoProc[k] = ""
				continue
			}
			blocksNoProc[k] = v
		}
		prompts.MergeUnitVars(varsNoProc, blocksNoProc)
	}
	// standing_prompt.go:162-191 joins CoordinatorCoreTemplate, ModeRefs
	// (including RunStateRunning overlay when an active workflow is bound,
	// surface/profile.go:73-75,262-265), and SurfaceTemplate with "\n\n".
	templates := make([]string, 0, 2+len(modeTpls))
	templates = append(templates, "agents/coordinator-core.md")
	templates = append(templates, modeTpls...)
	templates = append(templates, surfaceTpl)
	var parts []string
	for _, tpl := range templates {
		rendered, rErr := engine.Render(context.Background(), tpl, vars)
		if rErr != nil {
			return 0, fmt.Errorf("render %s (%s): %w", tpl, surfaceID, rErr)
		}
		renderedNoProc, npErr := engine.Render(context.Background(), tpl, varsNoProc)
		if npErr != nil {
			return 0, fmt.Errorf("render %s without procedures (%s): %w", tpl, surfaceID, npErr)
		}
		if rendered != renderedNoProc {
			return 0, fmt.Errorf("standing template %s (%s) consumed units.procedures (would double-count RenderToolProceduresBlock)", tpl, surfaceID)
		}
		if trimmed := strings.TrimSpace(rendered); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	// Apply host content-authority provenance directly through production
	// transcript.ProjectFor using surface.PublishesMidTurnText(surfaceID)
	// matching assembly/engine.go:352,357-360 (coordinator-surfaces.yaml sets
	// publishes_mid_turn_text: true for both observe_investigate and implement_investigate).
	audience := transcript.AudiencePrivate
	if surface.PublishesMidTurnText(surfaceID) {
		audience = transcript.AudiencePublisher
	}
	standingBody := strings.Join(parts, "\n\n")
	projectedSys := transcript.ProjectFor(audience, []api.Message{{
		Role:      api.MessageRoleSystem,
		Content:   standingBody,
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem,
		TrustTier: api.ContentTrustTierTrusted,
	}})
	if len(projectedSys) != 1 {
		return 0, fmt.Errorf("apply content provenance (%s): expected 1 system message, got %d", surfaceID, len(projectedSys))
	}
	total, cErr := counter.Count(projectedSys[0].Content)
	if cErr != nil {
		return 0, fmt.Errorf("count standing prompt (%s): %w", surfaceID, cErr)
	}
	procBlock, pErr := inject.RenderToolProceduresBlock(context.Background(), renderer, synthSessionID, reader)
	if pErr != nil {
		return 0, fmt.Errorf("render tool procedures (%s): %w", surfaceID, pErr)
	}
	if procBlock != "" {
		n, cErr := counter.Count(procBlock)
		if cErr != nil {
			return 0, fmt.Errorf("count tool procedures (%s): %w", surfaceID, cErr)
		}
		total += n
	}
	return total, nil
}

var (
	pc11StockCatalogOnce sync.Once
	pc11StockCatalog     *extpacks.EffectiveCatalog
	pc11StockCatalogErr  error
)

// pc11ResolveStockCatalog returns the isolated bundled stock extension catalog
// (never DeviceDesiredPath, so local user extensions cannot leak across hosts)
// and fails closed on resolution, nil, or boot errors. Cached via sync.Once
// because the bundled stock catalog is immutable across a test process.
func pc11ResolveStockCatalog() (*extpacks.EffectiveCatalog, error) {
	pc11StockCatalogOnce.Do(func() {
		effCatalog, err := extpacks.ResolveStockCatalog(context.Background(), nil)
		if err != nil {
			pc11StockCatalogErr = fmt.Errorf("resolve stock extension catalog: %w", err)
			return
		}
		if effCatalog == nil {
			pc11StockCatalogErr = fmt.Errorf("resolve stock extension catalog returned nil")
			return
		}
		if err := effCatalog.BootError(); err != nil {
			pc11StockCatalogErr = fmt.Errorf("stock extension catalog boot error: %w", err)
			return
		}
		pc11StockCatalog = effCatalog
	})
	return pc11StockCatalog, pc11StockCatalogErr
}

// pc11LoadStockSkillsForReader resolves the isolated bundled stock extension
// catalog (never DeviceDesiredPath, so local extension state cannot leak across
// hosts), fails closed on resolution/boot/skill errors or empty stock skills,
// and filters skills to those whose required tools reader offers, matching
// standing_prompt.go:146,224-274 (filterOccurrenceSkillsForReader).
func pc11LoadStockSkillsForReader(reader prompts.Reader) ([]map[string]any, error) {
	effCatalog, err := pc11ResolveStockCatalog()
	if err != nil {
		return nil, err
	}
	loadedSkills, diags := extpacks.LoadEffectiveSkills(effCatalog)
	for _, d := range diags {
		if d.Severity == extpacks.SeverityError {
			return nil, fmt.Errorf("stock skill diagnostic %s (%s): %s", d.Code, d.UnitID, d.Message)
		}
	}
	if len(loadedSkills) == 0 {
		return nil, fmt.Errorf("stock extension catalog yielded zero bundled skills")
	}
	sort.Slice(loadedSkills, func(i, j int) bool {
		return loadedSkills[i].Name < loadedSkills[j].Name
	})
	skillItems := make([]map[string]any, 0, len(loadedSkills))
	for _, sk := range loadedSkills {
		if !toolvocab.SkillToolsOfferedForReader(sk, reader) {
			continue
		}
		skillItems = append(skillItems, map[string]any{
			"name":        sk.Name,
			"description": sk.Description,
		})
	}
	return skillItems, nil
}

// pc11RenderImplementSpawnInject renders the host implement-spawn volatile
// guidance injected by turn_orientation.go:80-88 ONLY when task is offered
// (worker_fanout steps 2..4 after request_tools("task")).
func pc11RenderImplementSpawnInject(surfaceID string, offered []string) (string, error) {
	const synthSessionID = "00000000-0000-4000-8000-000000000041"
	root := configlayout.FindModuleRoot()
	if root == "" {
		return "", fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	toolProfiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return "", fmt.Errorf("load tool profiles: %w", err)
	}
	plan, err := prompts.CompileSurfacePlan(surfaceID, 1)
	if err != nil {
		return "", fmt.Errorf("compile surface plan %s: %w", surfaceID, err)
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  toolProfiles,
		RootCount: 1,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: surfaceID,
		Plan:      plan,
		Offered:   offered,
	})
	if err != nil {
		return "", fmt.Errorf("new prompt reader %s: %w", surfaceID, err)
	}
	declaredAgents := spawn.AmbientAllowedAgents()
	roster := inject.ResolveAgentRoster(surfaceID, declaredAgents, 1, false, true)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	block, err := inject.RenderImplementSpawnInject(
		context.Background(), renderer, synthSessionID, roster.Effective, spawn.MaxInFlightTaskWorkers, reader, false,
	)
	if err != nil {
		return "", fmt.Errorf("render implement-spawn inject (%s): %w", surfaceID, err)
	}
	return block, nil
}

// pc11RenderBoardOrientationInject renders the real host board-orientation
// volatile tail emitted on every coordinator turn (pre_history_injects.go:285-286
// re-emits turn.BoardBlock across iterations; board_inject.go:187-195) and every
// worker turn (board_inject.go:262 RenderWorkerBoardInject). The BoardSnapshot
// is derived strictly from the scripted workspace layout in
// host_48cell_matrix_test.go — never from candidate captures.
func pc11RenderBoardOrientationInject(workload, surfaceID string, isWorker bool, offered []string) (string, error) {
	const synthSessionID = "00000000-0000-4000-8000-000000000042"
	root := configlayout.FindModuleRoot()
	if root == "" {
		return "", fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	toolProfiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return "", fmt.Errorf("load tool profiles: %w", err)
	}
	var reader prompts.Reader
	if isWorker {
		stockCatalog, sErr := pc11ResolveStockCatalog()
		if sErr != nil {
			return "", sErr
		}
		reader, err = prompts.DeclaredReader(stockCatalog, orchestration.ProfileRepoResearcher)
	} else {
		schemas, sErr := toolschema.LoadBundled()
		if sErr != nil {
			return "", fmt.Errorf("load bundled tool schemas for board: %w", sErr)
		}
		mode := api.SessionModeAgent
		if surfaceID == "observe_investigate" {
			mode = api.SessionModeAsk
		}
		askMode := mode == api.SessionModeAsk
		plan, pErr := surface.CompileToolPlan(surface.TurnProfile{
			SurfaceID:   surfaceID,
			SessionMode: mode,
		}, 1)
		if pErr != nil {
			return "", fmt.Errorf("compile surface plan %s: %w", surfaceID, pErr)
		}
		declaredAgents := spawn.AmbientAllowedAgents()
		if askMode {
			declaredAgents = prompts.ReadOnlyAgents(declaredAgents)
		}
		roster := inject.ResolveAgentRoster(surfaceID, declaredAgents, 1, false, true)
		constrainedProfiles, cErr := pc11ConstrainSessionProfiles(toolProfiles, askMode)
		if cErr != nil {
			return "", fmt.Errorf("constrain tool profiles for board %s: %w", surfaceID, cErr)
		}
		metas, projectedSchemas, pErr := pc11ProjectToolMetas(schemas, constrainedProfiles, prompts.CoordinatorProfileID, offered, askMode)
		if pErr != nil {
			return "", fmt.Errorf("project tool schemas for board %s: %w", surfaceID, pErr)
		}
		projectedOffered := make([]string, 0, len(metas))
		for _, m := range metas {
			projectedOffered = append(projectedOffered, m.Name)
		}
		reader, err = prompts.NewReader(prompts.HostFacts{
			SessionMode:       string(mode),
			Profiles:          constrainedProfiles,
			Schemas:           schemas,
			RootCount:         1,
			WebSearch:         true,
			PythonSession:     toolcontract.PythonSession{HasProject: true, AskMode: askMode},
			SessionScratchDir: "/tmp/pc11-scratch",
			SpawnAllowlist:    roster.Effective,
		}, prompts.TurnProjection{
			ProfileID:        prompts.CoordinatorProfileID,
			SurfaceID:        surfaceID,
			Plan:             plan,
			Offered:          projectedOffered,
			ProjectedSchemas: projectedSchemas,
		})
	}
	if err != nil {
		return "", fmt.Errorf("new prompt reader for board (%s, worker=%t): %w", surfaceID, isWorker, err)
	}
	fixedNow := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var repo api.RepoBrief
	switch workload {
	case "worker_fanout":
		repo = api.RepoBrief{
			Languages:   []string{"Go"},
			FileCount:   3,
			Layout:      api.RepoLayout{Files: []string{"worker_a.go", "worker_b.go", "worker_c.go"}},
			GeneratedAt: fixedNow,
		}
	case "review_short":
		// host_48cell_matrix_test.go: 37 modules + AGENTS.md + docs/AGENTS.md = 39 files.
		repo = api.RepoBrief{
			Languages:   []string{"Go"},
			FileCount:   39,
			Layout:      api.RepoLayout{TopLevel: []string{"docs/", "pkg/"}},
			GeneratedAt: fixedNow,
		}
	case "restart_mid_session":
		// host_48cell_matrix_test.go: restart harness writes 297 modules in pkg/ (no AGENTS.md).
		repo = api.RepoBrief{
			Languages:   []string{"Go"},
			FileCount:   297,
			Layout:      api.RepoLayout{TopLevel: []string{"pkg/"}},
			GeneratedAt: fixedNow,
		}
	default:
		// implementation_long: 297 modules + AGENTS.md + docs/AGENTS.md = 299 files.
		repo = api.RepoBrief{
			Languages:   []string{"Go"},
			FileCount:   299,
			Layout:      api.RepoLayout{TopLevel: []string{"docs/", "pkg/"}},
			GeneratedAt: fixedNow,
		}
	}
	// Pin host facts deterministically to the Linux capture provenance
	// (linux/amd64, go 1.27.5) rather than probing runtime.GOOS/GOARCH or PATH
	// on the replay host.
	hostSlice := &api.BoardHostSlice{
		OS:              "linux",
		Arch:            "amd64",
		ExecutionTarget: api.ExecutionTargetLocal,
		Shell:           true,
		Toolchains:      []string{"go 1.27.5"},
	}
	// host_48cell_matrix_test.go runs in a temp workspace with no .git directory,
	// so packboard populates Git with Available=false (orientation.go:551-560).
	snap := api.BoardSnapshot{
		Repo:        repo,
		Host:        hostSlice,
		Git:         &api.BoardGitSlice{Available: false},
		DetailLevel: api.BoardDetailLevelCompact,
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	if isWorker {
		block, rErr := inject.RenderWorkerBoardInject(
			context.Background(), renderer, reader, synthSessionID, snap, packboard.InjectScopeFull, true, false, fixedNow,
		)
		if rErr != nil {
			return "", fmt.Errorf("render worker board inject (%s): %w", workload, rErr)
		}
		return block, nil
	}
	block, rErr := inject.RenderBoardOrientationInject(
		context.Background(), renderer, reader, synthSessionID, snap, packboard.InjectScopeFull, false, true, fixedNow,
	)
	if rErr != nil {
		return "", fmt.Errorf("render coordinator board inject (%s/%s): %w", workload, surfaceID, rErr)
	}
	return block, nil
}

// pc11RenderActiveWorkflowInject renders the ambient Build workflow inject
// emitted by turn_orientation.go:38-57 on every Build-posture coordinator turn
// (implementation_long and worker_fanout auto-bind packs/painted-wolf/implement/
// workflows/implement/workflow.yaml at phase "work" after boot board orientation).
// Ask-mode sessions (review_short, restart_mid_session) have WorkflowID == ""
// and do not emit this block.
func pc11RenderActiveWorkflowInject(workload, surfaceID string, offered []string) (string, error) {
	const synthSessionID = "00000000-0000-4000-8000-000000000043"
	const synthRunID = "00000000-0000-4000-8000-000000000044"
	root := configlayout.FindModuleRoot()
	if root == "" {
		return "", fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	toolProfiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return "", fmt.Errorf("load tool profiles: %w", err)
	}
	plan, err := prompts.CompileSurfacePlan(surfaceID, 1)
	if err != nil {
		return "", fmt.Errorf("compile surface plan %s: %w", surfaceID, err)
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  toolProfiles,
		RootCount: 1,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: surfaceID,
		Plan:      plan,
		Offered:   offered,
	})
	if err != nil {
		return "", fmt.Errorf("new prompt reader for active workflow (%s): %w", surfaceID, err)
	}
	hints, err := guidance.LoadHintConfigStock()
	if err != nil {
		return "", fmt.Errorf("load stock hint config for active workflow: %w", err)
	}
	// workflow.yaml declares coordinator + the 6 ambient worker agents;
	// ResolveAgentRoster places coordinator in Excluded (NOT_A_WORKER).
	declaredAgents := append([]string{"coordinator"}, spawn.AmbientAllowedAgents()...)
	roster := inject.ResolveAgentRoster(surfaceID, declaredAgents, 1, false, true)
	// workflow.yaml sets surface_profile: implement; work is a known workflow phase
	// (run_context.go:24-35), so WorkflowInvestigateEligible=true prevents emitting
	// the phantom WORKFLOW_SESSION_COMPOSE_REQUIRED hint.
	investigateEligible := true
	runCtx := api.CoordinatorRunContext{
		WorkflowID:                  "implement",
		WorkflowVersion:             "1.0.0",
		RunID:                       synthRunID,
		RunStatus:                   "running",
		CurrentPhase:                "work",
		SurfaceProfile:              "implement",
		WorkflowInvestigateEligible: &investigateEligible,
		AllowedAgents:               declaredAgents,
		Request: &api.WorkflowRequestState{
			Status:   "resolved",
			Text:     host48FirstPrompt(workload),
			Source:   "explicit",
			Sequence: 1,
		},
	}
	frame := inject.CoordinatorTurnFrame{
		RunContext: runCtx,
		Runtime: inject.WorkflowRuntimeSnapshot{
			Phases: []inject.WorkflowPhaseRow{
				{ID: "boot", CompleteWhen: "gates_satisfied", Next: "work"},
				{
					ID:           "work",
					CompleteWhen: "gates_satisfied",
					Gates:        []inject.WorkflowGateState{{ID: "worker_cycle_ready", Dormant: true}},
					Next:         "work",
				},
			},
			PhaseExit: &inject.PhaseExitView{
				Kind:         "gates_satisfied",
				CompleteWhen: "gates_satisfied",
				DormantGates: []string{"worker_cycle_ready"},
			},
		},
		Roster: &roster,
	}
	hintCodes := surface.StaticWorkflowHintCodes(runCtx, false)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	block, err := inject.RenderActiveWorkflowInject(
		context.Background(), renderer, reader, synthSessionID, frame, hints, hintCodes, nil,
	)
	if err != nil {
		return "", fmt.Errorf("render active-workflow inject (%s): %w", surfaceID, err)
	}
	return block, nil
}

// measurePC11ExecutableScriptedSources counts actual rendered shipped prompts,
// active tool JSON schemas from toolschema.LoadBundled() filtered by
// coordinator-surfaces.yaml and explore_readonly.yaml, deterministic
// host_48cell_matrix_test.go occurrence payloads, and shipped volatile-tail
// guidance templates — zero candidate capture reading and zero invented padding.
func measurePC11ExecutableScriptedSources(
	workload, windowMode, routeKind string,
	cfg ConfigBudgetSnapshot,
	profile promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
) (pc11ExecutableSourceCounts, error) {
	askPromptTokens, err := pc11RenderCoordinatorStandingPrompt(
		counter, "observe_investigate", "agents/coordinator-surface-ask.md",
		[]string{"agents/coordinator-mode-observe-investigate.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	buildPromptTokens, err := pc11RenderCoordinatorStandingPrompt(
		counter, "implement_investigate", "agents/coordinator-surface-investigate.md",
		[]string{"agents/coordinator-mode-implement-investigate.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	parkPromptTokens, err := pc11RenderCoordinatorStandingPrompt(
		counter, "implement_park", "agents/coordinator-surface-build.md",
		[]string{"agents/coordinator-mode-implement-park.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	overlayPromotePromptTokens, err := pc11RenderCoordinatorStandingPrompt(
		counter, "implement_overlay_promote", "agents/coordinator-surface-build.md",
		[]string{"agents/coordinator-mode-implement-overlay-promote.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	synthPromptTokens, err := pc11RenderCoordinatorStandingPrompt(
		counter, "implement_synthesis", "agents/coordinator-surface-synthesis.md",
		[]string{"agents/coordinator-mode-implement-synthesis.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	workerPromptTokens, err := pc11CountShippedFiles(counter,
		"packs/painted-wolf/recon-pack/agents/prompts/repo-researcher.md",
		"packs/painted-wolf/platform/agents/prompts/_shell.md",
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}

	catalog, err := toolschema.LoadBundled()
	if err != nil {
		return pc11ExecutableSourceCounts{}, fmt.Errorf("load bundled tool schemas: %w", err)
	}
	askTools, buildTools, parkTools, workerTools, err := pc11LoadActiveToolLists()
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	askToolTok, askFitToolTok, askOAIDelta, err := pc11CountProjectedToolSchemas(catalog, counter, askTools, true)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	buildToolTok, buildFitToolTok, buildOAIDelta, err := pc11CountProjectedToolSchemas(catalog, counter, buildTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	buildPlusTaskTools := append(append([]string(nil), buildTools...), "task")
	buildPlusTaskTok, _, _, err := pc11CountProjectedToolSchemas(catalog, counter, buildPlusTaskTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	parkToolTok, _, _, err := pc11CountProjectedToolSchemas(catalog, counter, parkTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	overlayPromoteTools, err := pc11LoadSurfaceFloorTools("implement_overlay_promote")
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	overlayPromoteToolTok, _, _, err := pc11CountProjectedToolSchemas(catalog, counter, overlayPromoteTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	synthTools, err := pc11LoadSurfaceFloorTools("implement_synthesis")
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	synthToolTok, _, _, err := pc11CountProjectedToolSchemas(catalog, counter, synthTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	workerToolTok, _, _, err := pc11CountProjectedToolSchemasForProfile(catalog, counter, "explore_readonly", workerTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}

	renderedRootAgentsMD := ""
	renderedAgentsMDIndex := ""
	if workload == "review_short" || workload == "implementation_long" {
		renderedRootAgentsMD, err = pc11RenderRootAgentsMD()
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		renderedAgentsMDIndex, err = pc11RenderAgentsMDIndex()
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	renderedTurnStatePending := ""
	renderedTurnStateFanoutAck := ""
	renderedTurnStateFanoutSynth := ""
	renderedTurnStateDone := ""
	if workload == "implementation_long" || workload == "worker_fanout" {
		renderedTurnStatePending, err = pc11RenderProgressTurnState(progress.ProgressStatePending)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		renderedTurnStateDone, err = pc11RenderProgressTurnState(progress.ProgressStateDone)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		if workload == "worker_fanout" {
			deliveredWorkers := []map[string]any{
				{"name": "worker-a", "agent": orchestration.ProfileRepoResearcher, "state": "delivered", "about": "Inspect worker_a.go and report WorkerAnchorA.", "result_handle": "00000000-0000-4000-8000-000000000091", "result_disposition": "complete", "read": []string{"worker_a.go"}},
				{"name": "worker-b", "agent": orchestration.ProfileRepoResearcher, "state": "delivered", "about": "Inspect worker_b.go and report WorkerAnchorB.", "result_handle": "00000000-0000-4000-8000-000000000092", "result_disposition": "complete", "read": []string{"worker_b.go"}},
				{"name": "worker-c", "agent": orchestration.ProfileRepoResearcher, "state": "delivered", "about": "Inspect worker_c.go and report WorkerAnchorC.", "result_handle": "00000000-0000-4000-8000-000000000093", "result_disposition": "complete", "read": []string{"worker_c.go"}},
			}
			renderedTurnStateFanoutAck, err = pc11RenderTurnStateForSurface("implement_overlay_promote", progress.ProgressStatePending, []progress.UnaccountedResult{
				{Handle: "00000000-0000-4000-8000-000000000091", Worker: "worker-a", Summary: "Inspected worker_a.go and verified WorkerAnchorA."},
				{Handle: "00000000-0000-4000-8000-000000000092", Worker: "worker-b", Summary: "Inspected worker_b.go and verified WorkerAnchorB."},
				{Handle: "00000000-0000-4000-8000-000000000093", Worker: "worker-c", Summary: "Inspected worker_c.go and verified WorkerAnchorC."},
			}, deliveredWorkers)
			if err != nil {
				return pc11ExecutableSourceCounts{}, err
			}
			idleWorkers := []map[string]any{
				{"name": "worker-a", "agent": orchestration.ProfileRepoResearcher, "state": "idle", "about": "Inspect worker_a.go and report WorkerAnchorA.", "read": []string{"worker_a.go"}},
				{"name": "worker-b", "agent": orchestration.ProfileRepoResearcher, "state": "idle", "about": "Inspect worker_b.go and report WorkerAnchorB.", "read": []string{"worker_b.go"}},
				{"name": "worker-c", "agent": orchestration.ProfileRepoResearcher, "state": "idle", "about": "Inspect worker_c.go and report WorkerAnchorC.", "read": []string{"worker_c.go"}},
			}
			// On step 5 (implement_synthesis), progress_receipt.go:44 suppresses the
			// progress snapshot after update_progress, while turn-state.md still
			// renders the 3 idle workers in the host roster.
			renderedTurnStateFanoutSynth, err = pc11RenderTurnStateForSurface("implement_synthesis", "", nil, idleWorkers)
			if err != nil {
				return pc11ExecutableSourceCounts{}, err
			}
		}
	}

	occ, err := measurePC11ScriptedOccurrences(workload, windowMode, routeKind, renderedRootAgentsMD, cfg.ChunkTokenThreshold, counter)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}

	// Route-specific AGENTS.md standing placement (no double-counting):
	// On automatic_prefix (OpenAI), preHistoryPolicies is serialized as a
	// role=system message counted in standing; on direct_claude (Anthropic), it
	// sits in messages[0] under the 5m history breakpoint (counted in occ.firstUserPrompt).
	// Only root AGENTS.md applies unless docs/ is reached.
	preHistoryAgentsMDTokens := 0
	if renderedRootAgentsMD != "" {
		preHistoryAgentsMDTokens, err = counter.Count(renderedRootAgentsMD)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	standingAgentsMDTokens := 0
	if routeKind == "automatic_prefix" {
		standingAgentsMDTokens = preHistoryAgentsMDTokens
	}
	agentsMDIndexTokens := 0
	if renderedAgentsMDIndex != "" {
		agentsMDIndexTokens, err = counter.Count(renderedAgentsMDIndex)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	turnStatePendingTokens := 0
	if renderedTurnStatePending != "" {
		turnStatePendingTokens, err = counter.Count(renderedTurnStatePending)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	turnStateFanoutAckTokens := 0
	if renderedTurnStateFanoutAck != "" {
		turnStateFanoutAckTokens, err = counter.Count(renderedTurnStateFanoutAck)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	turnStateFanoutSynthTokens := 0
	if renderedTurnStateFanoutSynth != "" {
		turnStateFanoutSynthTokens, err = counter.Count(renderedTurnStateFanoutSynth)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	turnStateDoneTokens := 0
	if renderedTurnStateDone != "" {
		turnStateDoneTokens, err = counter.Count(renderedTurnStateDone)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}

	// execution_state.go:12,49 returns empty (0 tokens) for workers (!coordinator)
	// and for coordinator turns with zero rejected operations and no recovery.
	// pre_history_injects.go:285-286 re-emits turn.BoardBlock (rendered via
	// RenderBoardOrientationInject) on every coordinator iteration; board_inject.go:262
	// emits RenderWorkerBoardInject on every worker turn.
	// turn_orientation.go:80-88 appends RenderImplementSpawnInject ONLY when task
	// is offered (worker_fanout steps 2..4 after request_tools("task")).
	isBuild := workload == "implementation_long" || workload == "worker_fanout"
	coordSurfaceID := "observe_investigate"
	coordOffered := askTools
	if isBuild {
		coordSurfaceID = "implement_investigate"
		coordOffered = buildTools
	}
	renderedCoordBoard, err := pc11RenderBoardOrientationInject(workload, coordSurfaceID, false, coordOffered)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	coordBoardTok, err := counter.Count(renderedCoordBoard)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	workerBoardTok := 0
	workerRoundTok := 0
	if workload == "worker_fanout" {
		renderedWorkerBoard, wErr := pc11RenderBoardOrientationInject(workload, "", true, workerTools)
		if wErr != nil {
			return pc11ExecutableSourceCounts{}, wErr
		}
		workerBoardTok, err = counter.Count(renderedWorkerBoard)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		workerRoundTok, err = pc11CountWorkerRoundInject(counter)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	var renderedActiveWorkflow string
	if isBuild {
		renderedActiveWorkflow, err = pc11RenderActiveWorkflowInject(workload, coordSurfaceID, coordOffered)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	activeWorkflowTok := 0
	if renderedActiveWorkflow != "" {
		activeWorkflowTok, err = counter.Count(renderedActiveWorkflow)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	var renderedSpawnInject string
	var renderedFanoutP4Board, renderedFanoutP4Workflow, renderedFanoutP4Spawn string
	var renderedFanoutP5Board, renderedFanoutP5Workflow string
	if workload == "worker_fanout" {
		renderedSpawnInject, err = pc11RenderImplementSpawnInject("implement_investigate", buildPlusTaskTools)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		renderedFanoutP4Board, err = pc11RenderBoardOrientationInject(workload, "implement_overlay_promote", false, overlayPromoteTools)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		renderedFanoutP4Workflow, err = pc11RenderActiveWorkflowInject(workload, "implement_overlay_promote", overlayPromoteTools)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		renderedFanoutP4Spawn, err = pc11RenderImplementSpawnInject("implement_overlay_promote", overlayPromoteTools)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		renderedFanoutP5Board, err = pc11RenderBoardOrientationInject(workload, "implement_synthesis", false, synthTools)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		renderedFanoutP5Workflow, err = pc11RenderActiveWorkflowInject(workload, "implement_synthesis", synthTools)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	spawnInjectTok := 0
	if renderedSpawnInject != "" {
		spawnInjectTok, err = counter.Count(renderedSpawnInject)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	volatileFanoutP4 := 0
	volatileFanoutP5 := 0
	if workload == "worker_fanout" {
		for _, blk := range []string{renderedFanoutP4Board, renderedFanoutP4Workflow, renderedFanoutP4Spawn} {
			if blk != "" {
				n, cErr := counter.Count(blk)
				if cErr != nil {
					return pc11ExecutableSourceCounts{}, cErr
				}
				volatileFanoutP4 += n
			}
		}
		for _, blk := range []string{renderedFanoutP5Board, renderedFanoutP5Workflow} {
			if blk != "" {
				n, cErr := counter.Count(blk)
				if cErr != nil {
					return pc11ExecutableSourceCounts{}, cErr
				}
				volatileFanoutP5 += n
			}
		}
	}
	threeWorkerRowsTok, err := counter.Count(
		"- worker-a (repo-researcher): running — Inspect worker_a.go and report WorkerAnchorA.\n" +
			"- worker-b (repo-researcher): running — Inspect worker_b.go and report WorkerAnchorB.\n" +
			"- worker-c (repo-researcher): running — Inspect worker_c.go and report WorkerAnchorC.\n",
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	// Standing prefix (1h breakpoint) ends BEFORE pre-history AGENTS.md
	// (assembly/engine.go:290-303), so AGENTS.md is counted strictly in step 1
	// history (messages[0]) and never double-counted in standing.
	minEligible := profile.Bounds.MinEligible
	coordPrompt := askPromptTokens + agentsMDIndexTokens
	coordTools := askToolTok
	coordFitTools := askFitToolTok
	oaiToolsDelta := askOAIDelta
	volatileBase := coordBoardTok + activeWorkflowTok
	if isBuild {
		coordPrompt = buildPromptTokens + agentsMDIndexTokens
		coordTools = buildToolTok
		coordFitTools = buildFitToolTok
		oaiToolsDelta = buildOAIDelta
	}

	coordDriver := coordPrompt + standingAgentsMDTokens + coordTools
	coordMin := max(minEligible, coordPrompt+standingAgentsMDTokens)
	workerMin := max(minEligible, workerPromptTokens+workerToolTok)

	workerLegTok, err := pc11CountWorkerLegInject(counter, workerTools)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}

	// Host-estimated (tokenest.EstimateDefault) frame components kept strictly
	// separate from simulator billing counter so changing billing units never
	// shifts foreground-fit or background-compaction boundaries.
	hostEst := pc11HostEstimateCounter()
	fitAskPrompt, err := pc11RenderCoordinatorStandingPrompt(
		hostEst, "observe_investigate", "agents/coordinator-surface-ask.md",
		[]string{"agents/coordinator-mode-observe-investigate.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	fitBuildPrompt, err := pc11RenderCoordinatorStandingPrompt(
		hostEst, "implement_investigate", "agents/coordinator-surface-investigate.md",
		[]string{"agents/coordinator-mode-implement-investigate.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	fitParkPrompt, err := pc11RenderCoordinatorStandingPrompt(
		hostEst, "implement_park", "agents/coordinator-surface-build.md",
		[]string{"agents/coordinator-mode-implement-park.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	fitOverlayPromotePrompt, err := pc11RenderCoordinatorStandingPrompt(
		hostEst, "implement_overlay_promote", "agents/coordinator-surface-build.md",
		[]string{"agents/coordinator-mode-implement-overlay-promote.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	fitSynthPrompt, err := pc11RenderCoordinatorStandingPrompt(
		hostEst, "implement_synthesis", "agents/coordinator-surface-synthesis.md",
		[]string{"agents/coordinator-mode-implement-synthesis.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	fitPreHistoryAgentsMD := 0
	if renderedRootAgentsMD != "" {
		fitPreHistoryAgentsMD = tokenest.EstimateDefault(renderedRootAgentsMD)
	}
	fitAgentsMDIndex := 0
	if renderedAgentsMDIndex != "" {
		fitAgentsMDIndex = tokenest.EstimateDefault(renderedAgentsMDIndex)
	}
	fitTurnStatePending := 0
	if renderedTurnStatePending != "" {
		fitTurnStatePending = tokenest.EstimateDefault(renderedTurnStatePending)
	}
	fitTurnStateFanoutAck := 0
	if renderedTurnStateFanoutAck != "" {
		fitTurnStateFanoutAck = tokenest.EstimateDefault(renderedTurnStateFanoutAck)
	}
	fitTurnStateFanoutSynth := 0
	if renderedTurnStateFanoutSynth != "" {
		fitTurnStateFanoutSynth = tokenest.EstimateDefault(renderedTurnStateFanoutSynth)
	}
	fitTurnStateDone := 0
	if renderedTurnStateDone != "" {
		fitTurnStateDone = tokenest.EstimateDefault(renderedTurnStateDone)
	}
	fitCoordBoard := tokenest.EstimateDefault(renderedCoordBoard)
	fitActiveWorkflow := 0
	if renderedActiveWorkflow != "" {
		fitActiveWorkflow = tokenest.EstimateDefault(renderedActiveWorkflow)
	}
	fitSpawnInject := 0
	if renderedSpawnInject != "" {
		fitSpawnInject = tokenest.EstimateDefault(renderedSpawnInject)
	}
	fitThreeWorkerRows := tokenest.EstimateDefault(
		"- worker-a (repo-researcher): running — Inspect worker_a.go and report WorkerAnchorA.\n" +
			"- worker-b (repo-researcher): running — Inspect worker_b.go and report WorkerAnchorB.\n" +
			"- worker-c (repo-researcher): running — Inspect worker_c.go and report WorkerAnchorC.\n",
	)
	_, fitBuildPlusTaskTok, _, err := pc11CountProjectedToolSchemas(catalog, hostEst, buildPlusTaskTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	_, fitParkToolTok, _, err := pc11CountProjectedToolSchemas(catalog, hostEst, parkTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	_, fitOverlayPromoteToolTok, _, err := pc11CountProjectedToolSchemas(catalog, hostEst, overlayPromoteTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	_, fitSynthToolTok, _, err := pc11CountProjectedToolSchemas(catalog, hostEst, synthTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	fitVolatileFanoutP4 := tokenest.EstimateDefault(renderedFanoutP4Board) + tokenest.EstimateDefault(renderedFanoutP4Workflow) + tokenest.EstimateDefault(renderedFanoutP4Spawn)
	fitVolatileFanoutP5 := tokenest.EstimateDefault(renderedFanoutP5Board) + tokenest.EstimateDefault(renderedFanoutP5Workflow)
	fitStandingPrompt := fitAskPrompt + fitAgentsMDIndex
	fitVolatileBase := fitCoordBoard + fitActiveWorkflow
	if isBuild {
		fitStandingPrompt = fitBuildPrompt + fitAgentsMDIndex
	}
	hostEstOcc, err := measurePC11ScriptedOccurrences(workload, windowMode, routeKind, renderedRootAgentsMD, cfg.ChunkTokenThreshold, hostEst)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}

	return pc11ExecutableSourceCounts{
		coordStandingMin:         coordMin,
		coordStandingDriver:      coordDriver,
		coordStandingPromptOnly:  coordPrompt,
		coordStandingToolsOnly:   coordTools,
		coordFitToolsOnly:        coordFitTools,
		fitStandingPromptOnly:    fitStandingPrompt,
		fitPreHistoryAgentsMD:    fitPreHistoryAgentsMD,
		fitVolatileTailBase:      fitVolatileBase,
		fitVolatileTailFanoutP2:  fitVolatileBase + fitSpawnInject,
		fitVolatileTailWorkers:   fitVolatileBase + fitSpawnInject + fitThreeWorkerRows,
		fitVolatileTailFanoutP4:  fitVolatileFanoutP4,
		fitVolatileTailFanoutP5:  fitVolatileFanoutP5,
		fitTurnStatePending:      fitTurnStatePending,
		fitTurnStateFanoutAck:    fitTurnStateFanoutAck,
		fitTurnStateFanoutSynth:  fitTurnStateFanoutSynth,
		fitTurnStateDone:         fitTurnStateDone,
		fitFanoutPhase2Driver:    fitBuildPrompt + fitPreHistoryAgentsMD + fitBuildPlusTaskTok,
		fitFanoutPhase3Driver:    fitParkPrompt + fitPreHistoryAgentsMD + fitParkToolTok,
		fitFanoutPhase4Driver:    fitOverlayPromotePrompt + fitPreHistoryAgentsMD + fitOverlayPromoteToolTok,
		fitFanoutPhase5Driver:    fitSynthPrompt + fitPreHistoryAgentsMD + fitSynthToolTok,
		openaiToolsWrapperDelta:  oaiToolsDelta,
		preHistoryAgentsMDTokens: preHistoryAgentsMDTokens,
		fanoutPhase2Driver:       buildPromptTokens + standingAgentsMDTokens + buildPlusTaskTok,
		fanoutPhase3Driver:       parkPromptTokens + standingAgentsMDTokens + parkToolTok,
		fanoutPhase3Min:          max(minEligible, parkPromptTokens+standingAgentsMDTokens),
		fanoutPhase4Driver:       overlayPromotePromptTokens + standingAgentsMDTokens + overlayPromoteToolTok,
		fanoutPhase4Min:          max(minEligible, overlayPromotePromptTokens+standingAgentsMDTokens),
		fanoutPhase5Driver:       synthPromptTokens + standingAgentsMDTokens + synthToolTok,
		fanoutPhase5Min:          max(minEligible, synthPromptTokens+standingAgentsMDTokens),
		workerStandingMin:        workerMin,
		occ:                      occ,
		hostEstOcc:               hostEstOcc,
		volatileTailBase:         volatileBase,
		volatileTailFanoutP2:     volatileBase + spawnInjectTok,
		volatileTailWorkers:      volatileBase + spawnInjectTok + threeWorkerRowsTok,
		volatileTailFanoutP4:     volatileFanoutP4,
		volatileTailFanoutP5:     volatileFanoutP5,
		turnStatePending:         turnStatePendingTokens,
		turnStateFanoutAck:       turnStateFanoutAckTokens,
		turnStateFanoutSynth:     turnStateFanoutSynthTokens,
		turnStateDone:            turnStateDoneTokens,
		workerVolatileTail:       workerRoundTok + workerLegTok + workerBoardTok,
	}, nil
}

// pc11CountWorkerLegInject renders the real worker-leg volatile tail inject
// appended by assembly/engine.go:336 on every worker turn.
func pc11CountWorkerLegInject(counter promptcachesim.UnitCounter, workerTools []string) (int, error) {
	const synthWorkerSessionID = "00000000-0000-4000-8000-000000000033"
	root := configlayout.FindModuleRoot()
	if root == "" {
		return 0, fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	stockCatalog, err := pc11ResolveStockCatalog()
	if err != nil {
		return 0, err
	}
	reader, err := prompts.DeclaredReader(stockCatalog, orchestration.ProfileRepoResearcher)
	if err != nil {
		return 0, fmt.Errorf("declared reader for worker-leg inject: %w", err)
	}
	legCtx := inject.BuildWorkerPromptContext(inject.WorkerLegContext{
		LegID:     "worker-a",
		AgentType: orchestration.ProfileRepoResearcher,
		PhaseID:   "implement_investigate",
		LegTools:  workerTools,
	})
	block, err := inject.RenderWorkerLegInject(context.Background(), renderer, reader, synthWorkerSessionID, legCtx)
	if err != nil {
		return 0, fmt.Errorf("render worker-leg inject: %w", err)
	}
	if strings.TrimSpace(block) == "" {
		return 0, fmt.Errorf("render worker-leg inject returned empty block")
	}
	return counter.Count(block)
}

// pc11CountWorkerRoundInject renders the real worker-round volatile tail block
// emitted before board and worker-leg injects on every worker turn
// (pre_history_injects.go:165-169, worker_messages.go:63-82).
func pc11CountWorkerRoundInject(counter promptcachesim.UnitCounter) (int, error) {
	const synthWorkerSessionID = "00000000-0000-4000-8000-000000000033"
	root := configlayout.FindModuleRoot()
	if root == "" {
		return 0, fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	block := inject.RenderWorkerRoundBlock(context.Background(), renderer, synthWorkerSessionID, inject.WorkerRoundFrame{
		Ordinal: 1,
		Charter: pc11ScriptedWorkerCharter(),
	})
	content := strings.TrimSpace(block.Header + "\n\n" + block.Messages)
	if block.Header == "" || content == "" {
		return 0, fmt.Errorf("render worker-round inject returned empty block")
	}
	return counter.Count(content)
}

func pc11ModReadHandleSeq(workload string, step int) int {
	cmdSeq := step - 1
	if workload == "restart_mid_session" && step > 151 {
		cmdSeq = step - 2
	}
	return cmdSeq
}

func pc11SelectModReadCap(workload string, step int, occ pc11ScriptedOccurrenceSizes) int {
	seq := pc11ModReadHandleSeq(workload, step)
	if seq >= 100 && occ.catModTurnCap3 > 0 {
		return occ.catModTurnCap3
	}
	if seq >= 10 && occ.catModTurnCap2 > 0 {
		return occ.catModTurnCap2
	}
	return occ.catModTurnCap
}

func pc11SelectModReadBinding(workload string, step int, occ pc11ScriptedOccurrenceSizes) int {
	seq := pc11ModReadHandleSeq(workload, step)
	if seq >= 100 && occ.catModTurnBinding3 > 0 {
		return occ.catModTurnBinding3
	}
	if seq >= 10 && occ.catModTurnBinding2 > 0 {
		return occ.catModTurnBinding2
	}
	return occ.catModTurnBinding
}

func pc11SelectModReadFitBinding(workload string, step int, occ pc11ScriptedOccurrenceSizes) int {
	seq := pc11ModReadHandleSeq(workload, step)
	if seq >= 100 && occ.catModTurnFitBinding3 > 0 {
		return occ.catModTurnFitBinding3
	}
	if seq >= 10 && occ.catModTurnFitBinding2 > 0 {
		return occ.catModTurnFitBinding2
	}
	return occ.catModTurnFitBinding
}

