package watchkind

// WorkerEvent names what a worker watch event reports. workerEvents declares
// every kind once; worker watch conditions read its properties.
type WorkerEvent string

const (
	// WorkerEventState reports coordinator-level worker facts only.
	WorkerEventState WorkerEvent = "state"
	// WorkerEventTerminal reports a finished worker round.
	WorkerEventTerminal WorkerEvent = "terminal"
	// WorkerEventNotice reports a running worker's round notice.
	WorkerEventNotice WorkerEvent = "notice"
	// WorkerEventMessage reports a running worker's message that needs a reply.
	WorkerEventMessage WorkerEvent = "message"
)

type workerEventProperties struct {
	// settlesNextWorkerDone: the event names a worker the coordinator can act on.
	settlesNextWorkerDone bool
	// reportsFailure: the event carries the round's final outcome and status.
	reportsFailure bool
}

var workerEvents = map[WorkerEvent]workerEventProperties{
	WorkerEventState:    {},
	WorkerEventTerminal: {settlesNextWorkerDone: true, reportsFailure: true},
	WorkerEventNotice:   {settlesNextWorkerDone: true},
	WorkerEventMessage:  {settlesNextWorkerDone: true},
}

// WorkerEvents returns every declared worker event kind.
func WorkerEvents() []WorkerEvent {
	out := make([]WorkerEvent, 0, len(workerEvents))
	for k := range workerEvents {
		out = append(out, k)
	}
	return out
}

// SettlesNextWorkerDone reports whether the event can satisfy next_worker_done.
// An undeclared kind settles nothing.
func (k WorkerEvent) SettlesNextWorkerDone() bool { return workerEvents[k].settlesNextWorkerDone }

// ReportsFailure reports whether the event carries a round outcome that can
// satisfy worker_failed. An undeclared kind reports nothing.
func (k WorkerEvent) ReportsFailure() bool { return workerEvents[k].reportsFailure }
