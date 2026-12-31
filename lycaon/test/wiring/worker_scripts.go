package wiring

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/pkg/api"
)

type QueuedWorkerScripts struct {
	mu               sync.Mutex
	queues           map[string][][]api.ToolCall
	active           map[string][]api.ToolCall
	step             map[string]int
	coordinatorReply string
	// DuringRound, when set, sees each request of a running worker's round.
	DuringRound func(ctx context.Context, jobID string)
}

func NewQueuedWorkerScripts() *QueuedWorkerScripts {
	return &QueuedWorkerScripts{
		queues: map[string][][]api.ToolCall{},
		active: map[string][]api.ToolCall{},
		step:   map[string]int{},
	}
}

func (q *QueuedWorkerScripts) Push(agentType string, script ...api.ToolCall) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.queues[agentType] = append(q.queues[agentType], script)
}

func (q *QueuedWorkerScripts) SetCoordinatorReply(reply string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.coordinatorReply = reply
}

func (q *QueuedWorkerScripts) Mock(h **Harness) *llmtest.KickDrivenMock {
	return llmtest.NewKickDrivenMock(llmtest.KickDrivenConfig{
		Fallback: func(ctx context.Context, _ llmtest.Snapshot) modelcall.Completion {
			jobID := workercontext.Job(ctx)
			if jobID == "" {
				q.mu.Lock()
				defer q.mu.Unlock()
				if list := q.queues["coordinator"]; len(list) > 0 {
					script := list[0]
					idx := q.step["coordinator"]
					if idx < len(script) {
						q.step["coordinator"] = idx + 1
						return modelcall.Completion{ToolCalls: []api.ToolCall{script[idx]}}
					}
					q.queues["coordinator"] = list[1:]
					q.step["coordinator"] = 0
					if reply := q.coordinatorReply; reply != "" {
						return modelcall.Completion{Content: reply}
					}
				}
				return modelcall.Completion{Content: "All obligations are complete."}
			}
			task, ok := (*h).Workers.Tasks.Get(jobID) //nolint:contextcheck // Get reads the store with its own context.
			if !ok || task == nil {
				return modelcall.Completion{Content: "Done."}
			}
			if q.DuringRound != nil {
				q.DuringRound(ctx, jobID)
			}
			q.mu.Lock()
			defer q.mu.Unlock()
			idx, hasStarted := q.step[jobID]
			if !hasStarted {
				q.step[jobID] = 0
				if list := q.queues[task.AgentType]; len(list) > 0 {
					q.active[jobID] = list[0]
					q.queues[task.AgentType] = list[1:]
				}
			}
			script := q.active[jobID]
			if idx >= len(script) {
				return modelcall.Completion{Content: "Done."}
			}
			call := script[idx]
			q.step[jobID] = idx + 1
			return modelcall.Completion{ToolCalls: []api.ToolCall{call}}
		},
	})
}
