package validation

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/workflowdiag"
	"github.com/lycaon/lycaon/pkg/api"
)

// ValidateAllowedAgents checks every allowed_agents id exists in the agent registry.
func ValidateAllowedAgents(agents orchestration.AgentRegistry, allowed []string) []api.ComposeValidationError {
	if len(allowed) == 0 || agents == nil {
		return nil
	}
	roster := map[string]struct{}{}
	for _, p := range agents.List() {
		roster[p.ID] = struct{}{}
	}
	var out []api.ComposeValidationError
	for i, id := range allowed {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := roster[id]; !ok {
			out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("unknown_agent"),
				fmt.Sprintf("allowed_agents[%d]", i),
				map[string]any{"agent": id}))
		}
	}
	return out
}

// ValidateRulesPaths checks rules: entries resolve under bundled embed, checkout, or project overlay.
func ValidateRulesPaths(moduleRoot, projectDir string, rules []string) []api.ComposeValidationError {
	if len(rules) == 0 {
		return nil
	}
	var out []api.ComposeValidationError
	for i, rel := range rules {
		rel = strings.TrimSpace(rel)
		if rel == "" {
			continue
		}
		if !rulePathExists(moduleRoot, projectDir, rel) {
			out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("rules_path_missing"),
				fmt.Sprintf("rules[%d]", i),
				map[string]any{"path": rel}))
		}
	}
	return out
}

func rulePathExists(moduleRoot, projectDir, rel string) bool {
	relSlash := filepath.ToSlash(strings.TrimSpace(rel))
	if relSlash == "" || filepath.IsAbs(relSlash) || strings.HasPrefix(relSlash, "/") || strings.HasPrefix(relSlash, "\\") {
		return false
	}
	diskRel := filepath.Clean(filepath.FromSlash(relSlash))
	if diskRel == "." || !filepath.IsLocal(diskRel) {
		return false
	}
	if embedRel, ok := moduleConfigPathToEmbed(filepath.ToSlash(diskRel)); ok && config.Has(embedRel) {
		return true
	}
	type rootRel struct {
		root string
		rel  string
	}
	candidates := []rootRel{{root: strings.TrimSpace(moduleRoot), rel: diskRel}}
	if proj := strings.TrimSpace(projectDir); proj != "" {
		candidates = append(candidates,
			rootRel{root: proj, rel: filepath.Join(settingsoverlay.DirName(), filepath.Base(diskRel))},
			rootRel{root: proj, rel: diskRel},
		)
	}
	for _, c := range candidates {
		if c.root == "" || !filepath.IsLocal(c.rel) || c.rel == "." {
			continue
		}
		held, err := os.OpenRoot(c.root)
		if err != nil {
			continue
		}
		info, statErr := held.Lstat(c.rel)
		_ = held.Close()
		if statErr == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// moduleConfigPathToEmbed maps a checkout-relative config/… path to an embed Rel.
func moduleConfigPathToEmbed(rel string) (config.Rel, bool) {
	rel = strings.TrimPrefix(rel, "/")
	const prefix = "config/"
	if !strings.HasPrefix(rel, prefix) {
		return "", false
	}
	return config.Rel(strings.TrimPrefix(rel, prefix)), true
}
