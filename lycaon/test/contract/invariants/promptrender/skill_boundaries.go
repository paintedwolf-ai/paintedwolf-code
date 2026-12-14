package promptrender

import (
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

type skillBoundaryAuth struct {
	label      string
	profileID  string
	mode       api.SessionMode
	posture    api.SessionPosture
	onlySkills []skills.Skill
	auth       hoststate.TurnAuthority
}

func profileHasProcessExecSurface(
	profiles []sandbox.ToolProfile,
	profileID string,
	sessionMode api.SessionMode,
	posture api.SessionPosture,
) bool {
	if sessionMode == api.SessionModeAsk {
		return false
	}
	if posture == "" {
		posture = api.SessionPostureBuild
	}
	narrowed, err := hoststate.NarrowProfilesForPosture(profiles, posture, false)
	if err != nil {
		return false
	}
	profileID = strings.TrimSpace(profileID)
	extExec, _ := toolcontract.NewCommandEffects(toolcontract.CommandExternalExec)
	for _, p := range narrowed {
		if p.ID != profileID {
			continue
		}
		if !p.CommandEffects.Allows(extExec) {
			return false
		}
		commandExec := p.ToolAllowed("command") && (p.CommandEffects == 0 || p.CommandEffects.Allows(extExec))
		return commandExec || p.ToolAllowed("terminal_open")
	}
	return false
}

// skillBoundaryAuthorities constructs reachable single-axis reader projections
// so every stock skill template branch has both boolean witnesses verified for
// claim accuracy.
func skillBoundaryAuthorities(stock *Stock, coordPairs []coordRep, loaded []skills.Skill) ([]skillBoundaryAuth, error) {
	var base hoststate.TurnAuthority
	for _, cp := range coordPairs {
		if cp.auth.ProgramTable != nil && cp.state.Posture == api.SessionPostureBuild && cp.state.RootCount == 1 {
			base = cp.auth
			break
		}
	}
	roProfiles, err := hoststate.NarrowProfilesForPosture(stock.Profiles, api.SessionPostureSpec, false)
	if err != nil {
		return nil, err
	}
	skillsByName := func(names ...string) []skills.Skill {
		if len(names) == 0 {
			return nil
		}
		var out []skills.Skill
		for _, sk := range loaded {
			if slices.Contains(names, sk.Name) {
				out = append(out, sk)
			}
		}
		return out
	}

	makeAuth := func(
		label, profileID string,
		posture api.SessionPosture,
		profiles []sandbox.ToolProfile,
		offered, deferred []string,
		schemaOverrides map[string]map[string]any,
		onlySkills []skills.Skill,
		rootCount int,
		hasGit, hasAnyGitRoot, onWorkerBranch, webSearch bool,
		scratchDir string,
	) (skillBoundaryAuth, error) {
		sortedOff := slices.Clone(offered)
		slices.Sort(sortedOff)
		schemas := make(map[string]map[string]any, len(sortedOff))
		metas := make([]tools.ToolMeta, 0, len(sortedOff))
		loadedMap := make(map[string]bool, len(sortedOff))
		for _, name := range sortedOff {
			loadedMap[name] = true
			meta, ok := stock.Schemas.ToolMeta(name)
			if !ok {
				continue
			}
			sch := meta.ArgsSchema
			if ov, hasOv := schemaOverrides[name]; hasOv {
				sch = ov
			}
			schemas[name] = sch
			metas = append(metas, tools.ToolMeta{Name: name, Description: meta.Description, ArgsSchema: sch})
		}
		postSchemas := make(map[string]map[string]any, len(deferred))
		for _, name := range deferred {
			if meta, ok := stock.Schemas.ToolMeta(name); ok {
				postSchemas[name] = meta.ArgsSchema
			}
		}
		plan := toolsurface.Compile(sortedOff, deferred)
		visible := append(slices.Clone(sortedOff), deferred...)
		r, rErr := prompts.NewReader(prompts.HostFacts{
			SessionMode:       string(api.SessionModeAgent),
			Profiles:          profiles,
			Schemas:           stock.Schemas,
			RootCount:         rootCount,
			HasGit:            hasGit,
			HasAnyGitRoot:     hasAnyGitRoot,
			OnWorkerBranch:    onWorkerBranch,
			WebSearch:         webSearch,
			SessionScratchDir: scratchDir,
		}, prompts.TurnProjection{
			ProfileID:        profileID,
			Plan:             readerLoadedPlan(plan, loadedMap),
			Offered:          readerLoadedOffer(plan, visible, loadedMap),
			ProjectedSchemas: schemas,
		})
		if rErr != nil {
			return skillBoundaryAuth{}, rErr
		}
		mergedSchemas := make(map[string]map[string]any, len(schemas)+len(postSchemas))
		maps.Copy(mergedSchemas, postSchemas)
		maps.Copy(mergedSchemas, schemas)
		reach := toolreach.Freeze(sortedOff, plan).WithSchemas(mergedSchemas)
		for _, prof := range profiles {
			if prof.ID == profileID {
				effectiveViews := make(map[string]bool, len(prof.RecallViewGrants))
				for view, granted := range prof.RecallViewGrants {
					if granted && !prof.RecallViewDenies[view] && prof.RecallViewAllowed(view) && (view == "held.call" || rootCount > 0) {
						effectiveViews[view] = true
					}
				}
				reach = reach.WithRecallViews(effectiveViews)
				break
			}
		}
		if base.ProgramTable != nil {
			reach = reach.WithProgramTable(base.ProgramTable)
		}
		return skillBoundaryAuth{
			label:      "skill-boundary:" + label,
			profileID:  profileID,
			mode:       api.SessionModeAgent,
			posture:    posture,
			onlySkills: onlySkills,
			auth: hoststate.TurnAuthority{
				Metas:           metas,
				Schemas:         schemas,
				PostLoadSchemas: postSchemas,
				Offered:         sortedOff,
				Plan:            plan,
				ProgramReach:    base.ProgramReach,
				ProgramTable:    base.ProgramTable,
				Reach:           reach,
				Reader:          r,
				Digest:          "skill-boundary:" + label,
			},
		}, nil
	}

	narrowContainerCmd := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command":      map[string]any{"type": "string"},
			"verification": map[string]any{"type": "boolean"},
			"capability_request": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host_resources":   map[string]any{"type": "array"},
					"credential_store": map[string]any{"type": "boolean"},
					"local_listen":     map[string]any{"type": "object"},
					"loopback_connect": map[string]any{"type": "object"},
				},
			},
		},
	}
	cmdMeta, _ := stock.Schemas.ToolMeta("command")
	verifyMeta, _ := stock.Schemas.ToolMeta("verify")
	narrowRoCmd := toolschema.ProjectToolArgsSchema("command", cmdMeta.ArgsSchema, toolschema.ProjectOptions{CommandReadOnly: true})

	withRecallViewPolicy := func(base []sandbox.ToolProfile, profileID string, grants, denies map[string]bool) []sandbox.ToolProfile {
		out := slices.Clone(base)
		for i := range out {
			if out[i].ID == profileID {
				out[i].RecallViewGrants = maps.Clone(grants)
				out[i].RecallViewDenies = maps.Clone(denies)
			}
		}
		return out
	}

	var out []skillBoundaryAuth
	specs := []struct {
		label, profileID       string
		posture                api.SessionPosture
		profiles               []sandbox.ToolProfile
		offered, deferred      []string
		overrides              map[string]map[string]any
		onlySkills             []skills.Skill
		roots                  int
		git, workerBranch, web bool
		scratch                string
	}{
		// A worker profile may defer command (tools: command: true); the matrix
		// covers deferred command with and without verify, leaving only schema
		// overrides and all-runners-deferred here.
		{"verify-only", prompts.CoordinatorProfileID, api.SessionPostureBuild, stock.Profiles, []string{"verify", "recall"}, nil, nil, skillsByName("prepare-a-release"), 1, true, false, false, ""},
		{"readonly-worker-branch", "implement", api.SessionPostureSpec, roProfiles, []string{"command", "recall", "complete_leg"}, nil, map[string]map[string]any{"command": narrowRoCmd}, nil, 1, true, true, false, ""},
		{"web-search-without-fetch", prompts.CoordinatorProfileID, api.SessionPostureBuild, stock.Profiles, []string{"web_search", "recall"}, nil, nil, nil, 1, true, false, true, ""},
		{"scan-summary-without-findings", prompts.CoordinatorProfileID, api.SessionPostureBuild, withRecallViews(stock.Profiles, prompts.CoordinatorProfileID, []string{"scan.summary"}, []string{"scan.list", "scan.findings", "scan.compare"}), []string{"recall"}, nil, nil, nil, 1, true, false, false, ""},
		{"scan-list-only", prompts.CoordinatorProfileID, api.SessionPostureBuild, withRecallViews(stock.Profiles, prompts.CoordinatorProfileID, []string{"scan.list"}, []string{"scan.summary", "scan.findings", "scan.compare"}), []string{"recall"}, nil, nil, nil, 1, true, false, false, ""},
		{"scan-findings-only", "explore_readonly", api.SessionPostureBuild, withRecallViews(stock.Profiles, "explore_readonly", []string{"scan.findings"}, []string{"scan.list", "scan.summary", "scan.compare"}), []string{"recall"}, nil, nil, nil, 1, true, false, false, ""},
		{"scan-without-compare", prompts.CoordinatorProfileID, api.SessionPostureBuild, withRecallViews(stock.Profiles, prompts.CoordinatorProfileID, []string{"scan.list", "scan.summary", "scan.findings"}, []string{"scan.compare"}), []string{"recall"}, nil, nil, nil, 1, true, false, false, ""},
		{"scan-zero-roots", prompts.CoordinatorProfileID, api.SessionPostureBuild, stock.Profiles, []string{"recall"}, nil, nil, nil, 0, false, false, false, ""},
		{"scan-deferred-recall", "explore_readonly", api.SessionPostureBuild, stock.Profiles, []string{"request_tools"}, []string{"recall"}, nil, nil, 1, true, false, false, ""},
		{"scan-request-tools-recall-denied", "explore_readonly", api.SessionPostureBuild, withRecallViews(stock.Profiles, "explore_readonly", nil, []string{"scan.list", "scan.summary", "scan.findings", "scan.compare"}), []string{"request_tools"}, []string{"command"}, nil, nil, 1, true, false, false, ""},
		{"scan-request-tools-generic-only", "explore_readonly", api.SessionPostureBuild, withRecallViews(stock.Profiles, "explore_readonly", nil, []string{"scan.list", "scan.summary", "scan.findings", "scan.compare"}), []string{"request_tools"}, []string{"recall"}, nil, nil, 1, true, false, false, ""},
		{"scan-request-tools-rootless-deferred", "explore_readonly", api.SessionPostureBuild, stock.Profiles, []string{"request_tools"}, []string{"recall"}, nil, nil, 0, false, false, false, ""},
		{"terminal-open-without-command", prompts.CoordinatorProfileID, api.SessionPostureBuild, stock.Profiles, []string{"terminal_open", "secret_generate", "secret_list", "ask_user"}, nil, nil, skillsByName("use-secrets-without-reading-them"), 1, true, false, false, ""},
		{"terminal-output-allowed", prompts.CoordinatorProfileID, api.SessionPostureBuild, withRecallViewPolicy(stock.Profiles, prompts.CoordinatorProfileID, map[string]bool{"terminal.output": true}, nil), []string{"terminal_open", "terminal_send", "terminal_snapshot", "terminal_close", "recall"}, nil, nil, skillsByName("verify-terminal-change"), 1, true, false, false, ""},
		{"terminal-output-absent-with-snapshot", prompts.CoordinatorProfileID, api.SessionPostureBuild, withRecallViewPolicy(stock.Profiles, prompts.CoordinatorProfileID, map[string]bool{}, nil), []string{"terminal_open", "terminal_send", "terminal_snapshot", "terminal_close", "recall"}, nil, nil, skillsByName("verify-terminal-change"), 1, true, false, false, ""},
		{"terminal-output-denied-over-grant-with-snapshot", prompts.CoordinatorProfileID, api.SessionPostureBuild, withRecallViewPolicy(stock.Profiles, prompts.CoordinatorProfileID, map[string]bool{"terminal.output": true}, map[string]bool{"terminal.output": true}), []string{"terminal_open", "terminal_send", "terminal_snapshot", "terminal_close", "recall"}, nil, nil, skillsByName("verify-terminal-change"), 1, true, false, false, ""},
		{"terminal-no-snapshot-with-output", prompts.CoordinatorProfileID, api.SessionPostureBuild, withRecallViewPolicy(stock.Profiles, prompts.CoordinatorProfileID, map[string]bool{"terminal.output": true}, nil), []string{"terminal_open", "terminal_send", "terminal_close", "recall"}, nil, nil, skillsByName("verify-terminal-change"), 1, true, false, false, ""},
		{"terminal-no-snapshot-no-output", prompts.CoordinatorProfileID, api.SessionPostureBuild, withRecallViewPolicy(stock.Profiles, prompts.CoordinatorProfileID, map[string]bool{"terminal.output": true}, map[string]bool{"terminal.output": true}), []string{"terminal_open", "terminal_send", "terminal_close", "recall"}, nil, nil, skillsByName("verify-terminal-change"), 1, true, false, false, ""},
		{"browser-without-command-stop", prompts.CoordinatorProfileID, api.SessionPostureBuild, stock.Profiles, []string{"command", "page_open", "page_snapshot", "page_act", "page_close", "capture_page", "measure_page", "render_view", "view_image", "view_video", "wait"}, nil, nil, nil, 1, true, false, false, ""},
		{"container-cmd-no-socks-or-writeroot", prompts.CoordinatorProfileID, api.SessionPostureBuild, stock.Profiles, []string{"command", "recall"}, nil, map[string]map[string]any{"command": narrowContainerCmd}, skillsByName("work-with-containers", "inspect-a-kafka-topic"), 1, true, false, false, ""},
		{"task-without-instruct-worker", prompts.CoordinatorProfileID, api.SessionPostureBuild, stock.Profiles, []string{"task", "recall", "update_progress"}, []string{"instruct_worker"}, nil, nil, 1, true, false, false, ""},
		{"deferred-command-verify-without-local-services", "implement", api.SessionPostureBuild, stock.Profiles, []string{"request_tools", "verify", "recall", "skills_read"}, []string{"command"}, map[string]map[string]any{"verify": withoutFields(verifyMeta.ArgsSchema, "capability_request.local_listen", "capability_request.loopback_connect")}, skillsByName("query-local-observability", "run-a-local-model", "test-stripe-webhooks"), 1, true, false, false, ""},
		{"deferred-runners", "implement", api.SessionPostureBuild, stock.Profiles, []string{"request_tools", "recall", "skills_read", "wait"}, []string{"command", "verify", "terminal_open", "render_view", "capture_page"}, nil, skillsByName("reach-a-network-service"), 1, true, false, false, ""},
	}
	for _, sp := range specs {
		sb, bErr := makeAuth(sp.label, sp.profileID, sp.posture, sp.profiles, sp.offered, sp.deferred, sp.overrides, sp.onlySkills, sp.roots, sp.git, sp.git, sp.workerBranch, sp.web, sp.scratch)
		if bErr != nil {
			return nil, bErr
		}
		out = append(out, sb)
	}
	secondaryGit, err := makeAuth(
		"secondary-git-without-command", prompts.CoordinatorProfileID, api.SessionPostureBuild, stock.Profiles,
		[]string{"source_history", "read", "recall"}, nil, nil, skillsByName("investigate-code-history"),
		2, false, true, false, false, "",
	)
	if err != nil {
		return nil, err
	}
	return append(out, secondaryGit), nil
}

// withoutFields copies schema without the named dotted property paths, as a
// pack overriding a tool schema declares it.
func withoutFields(schema map[string]any, paths ...string) map[string]any {
	out, _ := cloneSchemaValue(schema).(map[string]any)
	for _, p := range paths {
		node := out
		segs := strings.Split(p, ".")
		for i, seg := range segs {
			props, _ := node["properties"].(map[string]any)
			if props == nil {
				break
			}
			if i == len(segs)-1 {
				delete(props, seg)
				break
			}
			if node, _ = props[seg].(map[string]any); node == nil {
				break
			}
		}
	}
	return out
}

func cloneSchemaValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, child := range t {
			out[k] = cloneSchemaValue(child)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, child := range t {
			out[i] = cloneSchemaValue(child)
		}
		return out
	default:
		return v
	}
}

func withRecallViews(base []sandbox.ToolProfile, profileID string, grants, denies []string) []sandbox.ToolProfile {
	out := make([]sandbox.ToolProfile, len(base))
	for i, p := range base {
		if p.ID != profileID {
			out[i] = p
			continue
		}
		cp := p
		cp.RecallViewGrants = make(map[string]bool, len(p.RecallViewGrants)+len(grants))
		for k, v := range p.RecallViewGrants {
			cp.RecallViewGrants[k] = v
		}
		cp.RecallViewDenies = make(map[string]bool, len(p.RecallViewDenies)+len(denies))
		for k, v := range p.RecallViewDenies {
			cp.RecallViewDenies[k] = v
		}
		for _, v := range grants {
			cp.RecallViewGrants[v] = true
			delete(cp.RecallViewDenies, v)
		}
		for _, v := range denies {
			cp.RecallViewDenies[v] = true
			delete(cp.RecallViewGrants, v)
		}
		out[i] = cp
	}
	return out
}
