package workers

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// readingMock keeps what each request shows the coordinator.
type readingMock struct {
	*llmtest.KickDrivenMock
	mu    sync.Mutex
	shown []string
}

func (m *readingMock) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	m.keep(ctx, req)
	return m.KickDrivenMock.Complete(ctx, req)
}

func (m *readingMock) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	m.keep(ctx, req)
	return m.KickDrivenMock.Stream(ctx, req)
}

func (m *readingMock) keep(ctx context.Context, req modelcall.CompletionRequest) {
	if workercontext.Job(ctx) != "" {
		return
	}
	var text strings.Builder
	for _, msg := range req.Messages {
		text.WriteString(msg.Content + "\n")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.shown = append(m.shown, text.String())
}

// offered lists the results that the statements shown to the coordinator put
// into a relation. A statement with a place to fill in names none.
func (m *readingMock) offered(relation recordrelations.Name) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	statement := regexp.MustCompile(`INSERT INTO ` + string(relation) + `\((?:overlay_id|result_ref)[^)]*\) VALUES \('([^']*)'`)
	var out []string
	for _, text := range m.shown {
		for _, match := range statement.FindAllStringSubmatch(text, -1) {
			if id := match[1]; !strings.EqualFold(strings.Trim(id, "<>"), "result handle") && !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	return out
}

// The result that a statement shown to the coordinator names is the one that the
// relation takes, whatever a delivered round left behind.
func TestAShownResultIsTakenByEveryRelationItIsShownFor(t *testing.T) {
	const before, after = "package main\n", "package main\n\nvar Ready = true\n"
	changing := []recordrelations.Name{
		recordrelations.Landings, recordrelations.Rejections, recordrelations.Shelvings, recordrelations.ResultAcknowledgements,
	}
	for _, c := range []struct {
		name, agentType string
		repository      bool
		calls           []api.ToolCall
		writePaths      []string
		takes           []recordrelations.Name
	}{
		{name: "changes in a plain folder", agentType: "implementer", calls: []api.ToolCall{writes("main.go", after)}, writePaths: []string{"main.go"}, takes: changing},
		{name: "changes in a repository", agentType: "implementer", repository: true, calls: []api.ToolCall{writes("main.go", after)}, writePaths: []string{"main.go"}, takes: changing},
		{name: "a report without changes", agentType: "path-explorer", calls: []api.ToolCall{reads("main.go")}, takes: []recordrelations.Name{recordrelations.ResultAcknowledgements}},
	} {
		for _, relation := range changing {
			t.Run(c.name+"/"+string(relation), func(t *testing.T) {
				state := t.TempDir()
				wiring.CleanupBundledRuntime(t, filepath.Join(state, "config"))
				var h *wiring.Harness
				scripts := wiring.NewQueuedWorkerScripts()
				mock := &readingMock{KickDrivenMock: scripts.Mock(&h)}
				h = wiring.BuildForTestAt(t, state, wiring.WithLLMClient(mock), wiring.WithoutCoordinatorLoop())
				f := workerFlowOn(t, h, "shown-result", func(dir string) {
					(&workerFlow{t: t, dir: dir}).seed("main.go", before)
					if c.repository {
						gittest.InitCommit(t, dir, "start")
					}
				})
				f.scripts = scripts
				f.scripts.Push(c.agentType, append(slices.Clone(c.calls), delivers("complete", "Looked after main.go."))...)
				f.start("builder", c.agentType, "Look after main.go.", c.writePaths...)
				f.drain()
				result := f.result("builder", 1).ResultID

				f.coordinatorCalls(reads("main.go"))
				shown := mock.offered(relation)
				if !slices.Contains(c.takes, relation) {
					if len(shown) != 0 {
						t.Fatalf("%s is offered for %v, which has nothing to take", relation, shown)
					}
					return
				}
				if len(shown) != 1 {
					t.Fatalf("the coordinator is shown %v for %s, want the one result", shown, relation)
				}
				f.writesRecords(insertOf(relation, shown[0]))

				now := f.disposition("builder", result)
				switch relation {
				case recordrelations.ResultAcknowledgements:
					if now.AccountedAt == "" {
						t.Errorf("the result is not accounted for: %+v", now)
					}
				case recordrelations.Landings:
					f.wantChange("builder", result, workerrecords.ChangeLanded)
					f.wantPrimary("main.go", after)
				case recordrelations.Rejections:
					f.wantChange("builder", result, workerrecords.ChangeRejected)
					f.wantPrimary("main.go", before)
				case recordrelations.Shelvings:
					f.wantChange("builder", result, workerrecords.ChangeShelved)
					f.wantPrimary("main.go", before)
				}
			})
		}
	}
}

func insertOf(relation recordrelations.Name, result string) string {
	switch relation {
	case recordrelations.Landings:
		return "INSERT INTO landings(overlay_id) VALUES ('" + result + "')"
	case recordrelations.ResultAcknowledgements:
		return "INSERT INTO result_acknowledgements(result_ref) VALUES ('" + result + "')"
	default:
		return "INSERT INTO " + string(relation) + "(overlay_id, reason) VALUES ('" + result + "', 'Not now.')"
	}
}
