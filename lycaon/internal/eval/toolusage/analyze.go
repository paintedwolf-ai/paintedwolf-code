package toolusage

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/logview"
	"github.com/lycaon/lycaon/internal/toolreach"
)

// AnalyzeCapture builds a profile from decoded capture rows.
func AnalyzeCapture(ctx context.Context, mode, captureDir string, sessions []logview.SessionRecord, llm []logview.LLMRecord) Profile {
	tree := logview.BuildSessionTree(sessions, llm)
	p := Profile{
		SchemaVersion:        SchemaVersion,
		Mode:                 mode,
		CaptureDir:           captureDir,
		Runs:                 1,
		ToolCalls:            map[string]int{},
		ToolCallsByAgentType: map[string]map[string]int{},
		ToolCallsBySurface:   map[string]map[string]int{},
		ProgramCommands:      map[string]int{},
	}
	p.Model, p.ProviderID = coordinatorModel(tree)
	pathReads := map[string]int{}
	for _, agent := range tree.Agents {
		agentType := orDash(agent.AgentType)
		surface := orDash(agent.Surface)
		if agent.IsCoordinator() {
			p.TaskSuccess.CoordinatorSeen = true
		}
		events := agent.ToolEvents()
		analyzeVisualCalls(&p.Visual, events)
		for _, event := range events {
			name := strings.TrimSpace(event.Name)
			if name == "" {
				continue
			}
			p.ToolCalls[name]++
			incNested(p.ToolCallsByAgentType, agentType, name)
			incNested(p.ToolCallsBySurface, surface, name)
			if name != toolreach.ProgramTool {
				continue
			}
			for _, stage := range programStages(ctx, event.Args) {
				p.ProgramCommands[stage.command]++
				switch stage.kind {
				case stageRead:
					p.Read.TotalReads += len(stage.paths)
					if stage.whole {
						p.Read.WholeFileReads += len(stage.paths)
					} else {
						p.Read.ScopedReads += len(stage.paths)
					}
					for _, path := range stage.paths {
						pathReads[path]++
					}
				case stageSearch:
					p.Search.GrepCalls++
				case stageFind:
					p.Search.FindCalls++
				case stageOther:
				}
			}
		}
		for _, turn := range agent.Turns {
			if turn.Usage != nil {
				p.TokenSpend.PromptTokens += turn.Usage.PromptTokens
				p.TokenSpend.CompletionTokens += turn.Usage.CompletionTokens
				p.Cache.CacheReadInputTokens += turn.Usage.CacheReadInputTokens
				p.Cache.CacheCreationInputTokens += turn.Usage.CacheCreationInputTokens
			} else {
				p.TokenSpend.MissingUsageCalls++
			}
		}
		switch agent.Outcome.Status {
		case logview.StatusComplete:
			if !agent.IsCoordinator() {
				p.TaskSuccess.WorkersComplete++
			}
		case logview.StatusFailed:
			if !agent.IsCoordinator() {
				p.TaskSuccess.WorkersFailed++
			}
		case logview.StatusPartial:
			if !agent.IsCoordinator() {
				p.TaskSuccess.WorkersPartial++
			}
		case logview.StatusUnknown, logview.StatusBlocked, logview.StatusRunning:
		}
	}
	p.TaskSuccess.AgentsTotal = len(tree.Agents)
	for _, count := range pathReads {
		if count > 1 {
			p.Read.ReReadPaths++
		}
	}
	if p.Read.TotalReads > 0 {
		p.Read.WholeFileRatio = float64(p.Read.WholeFileReads) / float64(p.Read.TotalReads)
	}
	if len(pathReads) > 0 {
		p.Read.ReReadRatio = float64(p.Read.ReReadPaths) / float64(len(pathReads))
	}
	p.Cache.HitRate = cacheHitRate(p.TokenSpend.PromptTokens, p.Cache.CacheReadInputTokens)
	return normalizeProfile(p)
}

// Prefer an agent-surface call over auxiliary calls attached to its session.
func coordinatorModel(tree *logview.SessionTree) (string, string) {
	var fallback *logview.LLMRecord
	for _, agent := range tree.Agents {
		if !agent.IsCoordinator() {
			continue
		}
		for i := range agent.Turns {
			turn := &agent.Turns[i]
			if turn.Model == "" {
				continue
			}
			if turn.Surface != "" {
				return turn.Model, turn.ProviderID
			}
			if fallback == nil {
				fallback = turn
			}
		}
	}
	if fallback != nil {
		return fallback.Model, fallback.ProviderID
	}
	return "", ""
}

func cacheHitRate(prompt, cacheRead int) float64 {
	if prompt <= 0 {
		return 0
	}
	// Captures normalize input tokens inclusively; cache hits are a subset.
	return float64(min(prompt, max(0, cacheRead))) / float64(prompt)
}

func incNested(m map[string]map[string]int, outer, inner string) {
	if m[outer] == nil {
		m[outer] = map[string]int{}
	}
	m[outer][inner]++
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(unknown)"
	}
	return s
}
