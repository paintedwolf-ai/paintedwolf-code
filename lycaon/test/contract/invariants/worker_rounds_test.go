package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestWorkerJobsAreEnqueuedWithTheirRound(t *testing.T) {
	t.Parallel()
	const queue = `package worker
type Task struct{}
type WorkerQueue interface{ Enqueue(Task) (string, error) }
type SQLQueue struct{}
func (*SQLQueue) Enqueue(Task) (string, error) { return "", nil }
`
	const send = `package worker
func SendRound(queue interface{ Enqueue(Task) (string, error) }) { queue.Enqueue(Task{}) }
`
	const other = `package topology
import "github.com/lycaon/lycaon/internal/worker"
type mailbox struct{}
func (mailbox) Enqueue(string) {}
func valid() { mailbox{}.Enqueue("") }
`
	const command = "package main\nfunc main() {}\n"
	for name, control := range map[string]struct {
		send, other, command string
		want                 invariantstest.Outcome
		violations           int
	}{
		"only the sender enqueues": {send, other + "var _ worker.WorkerQueue\n", command, invariantstest.Passes, 0},
		"an interface, a store and a method value in other packages": {
			send, other + `
func viaInterface(queue worker.WorkerQueue) { queue.Enqueue(worker.Task{}) }
func viaValue(queue *worker.SQLQueue) { _ = queue.Enqueue }
`, `package main
import "github.com/lycaon/lycaon/internal/worker"
func main() { (&worker.SQLQueue{}).Enqueue(worker.Task{}) }
`, invariantstest.Violates, 3,
		},
		"the sender is gone": {strings.ReplaceAll(send, "SendRound", "renamed"), other + "var _ worker.WorkerQueue\n", command, invariantstest.MissesAnchor, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			corpus := invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/worker/queue.go":      queue,
				"lycaon/internal/worker/send_round.go": control.send,
				"lycaon/internal/topology/dispatch.go": control.other,
				"lycaon/cmd/engine/main.go":            control.command,
			})
			rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-jobs-are-enqueued-with-their-round")
			invariantstest.Expect(t, invariants.Evaluate(corpus, rule), control.want, control.violations)
		})
	}
}
