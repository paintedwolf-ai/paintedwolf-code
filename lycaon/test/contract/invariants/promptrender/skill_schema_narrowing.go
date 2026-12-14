package promptrender

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func schemaWithoutProperty(schema map[string]any, prop string) map[string]any {
	out := maps.Clone(schema)
	if props, ok := schema["properties"].(map[string]any); ok {
		cloned := maps.Clone(props)
		delete(cloned, prop)
		out["properties"] = cloned
	}
	if req, ok := schema["required"].([]any); ok {
		filtered := make([]any, 0, len(req))
		for _, item := range req {
			if s, ok := item.(string); !ok || s != prop {
				filtered = append(filtered, item)
			}
		}
		out["required"] = filtered
	}
	if req, ok := schema["required"].([]string); ok {
		filtered := make([]string, 0, len(req))
		for _, item := range req {
			if item != prop {
				filtered = append(filtered, item)
			}
		}
		out["required"] = filtered
	}
	return out
}

func verifyWarmColdSkillSchemaNarrowing(ctx context.Context, stock *Stock, loaded []skills.Skill, audit *SkillSurfaceAudit) error {
	var resourceSkills []skills.Skill
	var secretSkill *skills.Skill
	for i := range loaded {
		sk := &loaded[i]
		if sk.Name == "use-secrets-without-reading-them" {
			secretSkill = sk
		}
		if strings.TrimSpace(sk.Metadata["host_resources"]) != "" {
			resourceSkills = append(resourceSkills, *sk)
		}
	}
	if secretSkill == nil || len(resourceSkills) == 0 {
		return fmt.Errorf("missing credential or host-resource skills for schema projection")
	}
	askMeta, ok := stock.Schemas.ToolMeta("ask_user")
	if !ok {
		return fmt.Errorf("missing ask_user schema")
	}
	genMeta, ok := stock.Schemas.ToolMeta("secret_generate")
	if !ok {
		return fmt.Errorf("missing secret_generate schema")
	}
	verifyMeta, ok := stock.Schemas.ToolMeta("verify")
	if !ok {
		return fmt.Errorf("missing verify schema")
	}
	cmdMeta, ok := stock.Schemas.ToolMeta("command")
	if !ok {
		return fmt.Errorf("missing command schema")
	}

	wideAsk := toolschema.ProjectToolArgsSchema("ask_user", askMeta.ArgsSchema, toolschema.ProjectOptions{AskMode: false})
	narrowAsk := toolschema.ProjectToolArgsSchema("ask_user", askMeta.ArgsSchema, toolschema.ProjectOptions{AskMode: true})
	wideGen := toolschema.ProjectToolArgsSchema("secret_generate", genMeta.ArgsSchema, toolschema.ProjectOptions{})
	narrowGen := schemaWithoutProperty(wideGen, "variable")
	wideVerify := toolschema.ProjectToolArgsSchema("verify", verifyMeta.ArgsSchema, toolschema.ProjectOptions{})
	narrowVerify := map[string]any{"type": "object", "properties": map[string]any{"socks_proxy": map[string]any{"type": "boolean"}}}
	wideCmd := toolschema.ProjectToolArgsSchema("command", cmdMeta.ArgsSchema, toolschema.ProjectOptions{CommandReadOnly: false})
	narrowCmd := toolschema.ProjectToolArgsSchema("command", cmdMeta.ArgsSchema, toolschema.ProjectOptions{CommandReadOnly: true})

	toolSet := map[string]bool{
		"ask_user": true, "verify": true, "command": true,
		"secret_generate": true, "secret_list": true, "secret_revoke": true,
	}
	for _, p := range stock.Profiles {
		if p.ID == prompts.CoordinatorProfileID {
			for name, enabled := range p.Tools {
				if enabled {
					toolSet[name] = true
				}
			}
		}
	}
	for _, sk := range resourceSkills {
		for _, tool := range sk.AnyOfTools() {
			toolSet[tool] = true
		}
	}
	offered := sortedKeys(toolSet)
	prof := sandbox.ToolProfile{
		ID:             "narrow_probe",
		Tools:          toolSet,
		CommandEffects: toolcontract.CommandEffects(0xFF),
	}

	buildAuth := func(askWide, genWide, runnerWide bool) (hoststate.TurnAuthority, error) {
		askS, genS, verifyS, cmdS := narrowAsk, narrowGen, narrowVerify, narrowCmd
		if askWide {
			askS = wideAsk
		}
		if genWide {
			genS = wideGen
		}
		if runnerWide {
			verifyS = wideVerify
			cmdS = wideCmd
		}
		proj := map[string]map[string]any{
			"ask_user":        askS,
			"secret_generate": genS,
			"verify":          verifyS,
			"command":         cmdS,
		}
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  []sandbox.ToolProfile{prof},
			Schemas:   stock.Schemas,
			RootCount: 1,
			HasGit:    true,
			WebSearch: true,
		}, prompts.TurnProjection{
			ProfileID:        "narrow_probe",
			Offered:          readerDeclaredOffer([]sandbox.ToolProfile{prof}, "narrow_probe", offered, toolSet),
			ProjectedSchemas: proj,
			Declared:         true,
		})
		if err != nil {
			return hoststate.TurnAuthority{}, err
		}
		metas := make([]tools.ToolMeta, 0, len(offered))
		schemas := make(map[string]map[string]any, len(offered))
		for _, name := range offered {
			meta, hasMeta := stock.Schemas.ToolMeta(name)
			if !hasMeta {
				continue
			}
			argsSchema := meta.ArgsSchema
			if override, ok := proj[name]; ok {
				argsSchema = override
			}
			metas = append(metas, tools.ToolMeta{
				Name:        name,
				Description: meta.Description,
				ArgsSchema:  argsSchema,
			})
			schemas[name] = argsSchema
		}
		return hoststate.TurnAuthority{
			Metas:   metas,
			Schemas: schemas,
			Offered: offered,
			Reader:  reader,
			Digest:  fmt.Sprintf("narrow_probe:ask=%t:gen=%t:runner=%t", askWide, genWide, runnerWide),
		}, nil
	}

	type fieldCase struct {
		name           string
		askWide        bool
		genWide        bool
		runnerWide     bool
		wantAskSecret  bool
		wantNameSecret bool
	}
	cases := []fieldCase{
		{name: "both_wide", askWide: true, genWide: true, runnerWide: true, wantAskSecret: true, wantNameSecret: true},
		{name: "ask_only_var", askWide: true, genWide: false, runnerWide: true, wantAskSecret: true, wantNameSecret: true},
		{name: "gen_only_var", askWide: false, genWide: true, runnerWide: true, wantAskSecret: false, wantNameSecret: true},
		{name: "both_narrow", askWide: false, genWide: false, runnerWide: true, wantAskSecret: false, wantNameSecret: false},
	}

	auths := make(map[string]hoststate.TurnAuthority, len(cases))
	for _, tc := range cases {
		auth, err := buildAuth(tc.askWide, tc.genWide, tc.runnerWide)
		if err != nil {
			return err
		}
		auths[tc.name] = auth
	}
	wideRunnerAuth := auths["both_wide"]
	narrowRunnerAuth, err := buildAuth(false, false, false)
	if err != nil {
		return err
	}
	wideR := wideRunnerAuth.Reader
	narrowR := narrowRunnerAuth.Reader

	for _, wideFirst := range []bool{true, false} {
		orderCache := hoststate.NewRenderCache()
		readers := []prompts.Reader{wideR, narrowR}
		if !wideFirst {
			slices.Reverse(readers)
		}
		for _, sk := range resourceSkills {
			first := toolvocab.SkillToolsOfferedForReader(sk, readers[0])
			second := toolvocab.SkillToolsOfferedForReader(sk, readers[1])
			wide, narrow := first, second
			if !wideFirst {
				wide, narrow = second, first
			}
			if !wide {
				audit.Violations = append(audit.Violations, fmt.Sprintf("host resource skill %s was not admitted by wide schema (wideFirst=%t)", sk.Name, wideFirst))
			}
			if narrow {
				audit.Violations = append(audit.Violations, fmt.Sprintf("host resource skill %s admitted without runner resource fields (wideFirst=%t)", sk.Name, wideFirst))
			}
		}

		orderedCases := slices.Clone(cases)
		if !wideFirst {
			slices.Reverse(orderedCases)
		}
		for _, tc := range orderedCases {
			auth := auths[tc.name]
			vars, err := prompts.SkillVars(auth.Reader)
			if err != nil {
				return err
			}
			if got, _ := vars["can_ask_user_secret"].(bool); got != tc.wantAskSecret {
				audit.Violations = append(audit.Violations, fmt.Sprintf("warm/cold schema narrowing (%s, wideFirst=%t): can_ask_user_secret=%t, want %t", tc.name, wideFirst, got, tc.wantAskSecret))
			}
			if got, _ := vars["can_name_secret_variable"].(bool); got != tc.wantNameSecret {
				audit.Violations = append(audit.Violations, fmt.Sprintf("warm/cold schema narrowing (%s, wideFirst=%t): can_name_secret_variable=%t, want %t", tc.name, wideFirst, got, tc.wantNameSecret))
			}
			parts, err := renderSkillCached(ctx, orderCache, stock.Catalog.Revision, *secretSkill, vars)
			if err != nil {
				return err
			}
			freshParts, err := RenderSkill(ctx, *secretSkill, vars)
			if err != nil {
				return err
			}
			if !slices.Equal(parts, freshParts) {
				audit.Violations = append(audit.Violations, fmt.Sprintf("warm/cold schema narrowing (%s, wideFirst=%t): cached render diverged from isolated fresh render", tc.name, wideFirst))
			}
			sawManagedRefs := false
			for _, part := range parts {
				if strings.HasSuffix(part.Label, "/references/managed-references.md") {
					sawManagedRefs = true
				}
				label := fmt.Sprintf("narrowing %s (%s, wideFirst=%t)", part.Label, tc.name, wideFirst)
				viols := checkClaimsOnce(stock, label, part.Text, auth, "", "", toolvocabtest.SubjectSelfNow(), nil, nil, nil, false)
				audit.Violations = append(audit.Violations, viols...)
			}
			if !sawManagedRefs {
				audit.Violations = append(audit.Violations, fmt.Sprintf("warm/cold schema narrowing (%s, wideFirst=%t): references/managed-references.md was not rendered", tc.name, wideFirst))
			}
			audit.WarmColdNarrowingChecks++
		}
	}
	return nil
}
