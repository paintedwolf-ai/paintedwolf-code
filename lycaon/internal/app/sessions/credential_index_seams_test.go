package sessions

import (
	"context"
	"io/fs"
	"os"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/testutil"
)

// withCallID names the waiting call through its context, as production
// callers do.
func withCallID(ctx context.Context, callID string) context.Context {
	id := observability.CallIdentityFromContext(ctx)
	id.CallID = callID
	return observability.WithCallIdentity(ctx, id)
}

// stepLog collects settled step records from the index's step sink and still
// emits each through the production sink.
type stepLog struct {
	mu   sync.Mutex
	recs []credentialStepRecord
	on   func(credentialStepRecord)
}

func recordSteps(idx *credentialIndex) *stepLog {
	l := &stepLog{}
	idx.steps = func(ctx context.Context, rec credentialStepRecord) {
		l.mu.Lock()
		l.recs = append(l.recs, rec)
		on := l.on
		l.mu.Unlock()
		logCredentialStep(ctx, rec)
		if on != nil {
			on(rec)
		}
	}
	return l
}

// onRecord runs fn synchronously in the settling step for every later record.
func (l *stepLog) onRecord(fn func(credentialStepRecord)) {
	l.mu.Lock()
	l.on = fn
	l.mu.Unlock()
}

func (l *stepLog) snapshot() []credentialStepRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]credentialStepRecord(nil), l.recs...)
}

func (l *stepLog) await(t *testing.T, step string, match func(credentialStepRecord) bool) credentialStepRecord {
	t.Helper()
	var found credentialStepRecord
	testutil.WaitFor(t, step, func() bool {
		for _, rec := range l.snapshot() {
			if match(rec) {
				found = rec
				return true
			}
		}
		return false
	})
	return found
}

type phaseHook struct {
	phase observability.PrepPhase
	state observability.PhaseState
	fn    func(map[string]any)
}

// onPhase runs fn synchronously, on the logging goroutine, for every later
// "host phase" record of phase in state.
func (c *incidentLogCapture) onPhase(phase observability.PrepPhase, state observability.PhaseState, fn func(map[string]any)) {
	c.mu.Lock()
	c.phases = append(c.phases, phaseHook{phase: phase, state: state, fn: fn})
	c.mu.Unlock()
}

// phaseRecords returns captured "host phase" records of phase in state.
func (c *incidentLogCapture) phaseRecords(t *testing.T, phase observability.PrepPhase, state observability.PhaseState) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, rec := range c.records(t) {
		if rec["msg"] == "host phase" && rec["phase"] == phase.String() && rec["state"] == string(state) {
			out = append(out, rec)
		}
	}
	return out
}

// awaitPhase waits for a "host phase" record of phase in state that match
// accepts; a nil match accepts the first.
func (c *incidentLogCapture) awaitPhase(t *testing.T, step string, phase observability.PrepPhase, state observability.PhaseState, match func(map[string]any) bool) map[string]any {
	t.Helper()
	var found map[string]any
	testutil.WaitFor(t, step, func() bool {
		for _, rec := range c.phaseRecords(t, phase, state) {
			if match == nil || match(rec) {
				found = rec
				return true
			}
		}
		return false
	})
	return found
}

// walkFSHooks interposes test actions on the production walk operations.
// Each hook runs before the delegated operation and receives its operand.
type walkFSHooks struct {
	lstat     func(rel string)
	lstatPath func(abs string)
	openChild func(name string)
	readDir   func(rel string)
	readFile  func(rel string)
	// afterRead runs once rel's content was read, before it is observed.
	afterRead  func(rel string)
	afterProbe func(rootPath string)
	afterOpen  func(rootPath string)
}

func (h walkFSHooks) install(idx *credentialIndex) {
	base := idx.walkFS
	ops := base
	if h.lstat != nil {
		ops.lstat = func(root *os.Root, rel string) (fs.FileInfo, error) {
			h.lstat(rel)
			return base.lstat(root, rel)
		}
	}
	if h.lstatPath != nil {
		ops.lstatPath = func(abs string) (fs.FileInfo, error) {
			h.lstatPath(abs)
			return base.lstatPath(abs)
		}
	}
	if h.openChild != nil {
		ops.openChild = func(parent *os.Root, handle *os.File, name string) (*os.Root, *os.File, error) {
			h.openChild(name)
			return base.openChild(parent, handle, name)
		}
	}
	if h.readDir != nil {
		ops.readDir = func(rel string, dir *os.File, n int) ([]fs.DirEntry, error) {
			h.readDir(rel)
			return base.readDir(rel, dir, n)
		}
	}
	if h.readFile != nil || h.afterRead != nil {
		ops.readFile = func(rel string, parent *os.Root, name string, expect fs.FileInfo) ([]byte, fs.FileInfo, error) {
			if h.readFile != nil {
				h.readFile(rel)
			}
			raw, info, err := base.readFile(rel, parent, name, expect)
			if h.afterRead != nil && err == nil {
				h.afterRead(rel)
			}
			return raw, info, err
		}
	}
	if h.afterProbe != nil {
		ops.probe = func(rootPath string, anchor *pinnedRootAnchor, paths []string) bool {
			ok := base.probe(rootPath, anchor, paths)
			h.afterProbe(rootPath)
			return ok
		}
	}
	if h.afterOpen != nil {
		ops.openAnchor = func(rootPath string) *pinnedRootAnchor {
			anchor := base.openAnchor(rootPath)
			h.afterOpen(rootPath)
			return anchor
		}
	}
	idx.walkFS = ops
}

// progressRecorder records joined-job work as a foreground monitor would.
type progressRecorder struct {
	mu     sync.Mutex
	totals map[string][]int64
	on     func(jobID string, total int64)
}

func (r *progressRecorder) RecordCumulativeWork(jobID string, total int64) bool {
	r.mu.Lock()
	if r.totals == nil {
		r.totals = map[string][]int64{}
	}
	r.totals[jobID] = append(r.totals[jobID], total)
	on := r.on
	r.mu.Unlock()
	if on != nil {
		on(jobID, total)
	}
	return true
}

func (r *progressRecorder) jobs() map[string][]int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string][]int64, len(r.totals))
	for id, totals := range r.totals {
		out[id] = append([]int64(nil), totals...)
	}
	return out
}

// credentialWaitEntered returns a channel closed once a call waits on rootID;
// an empty rootID or callID matches any.
func credentialWaitEntered(t *testing.T, rootID, callID string) <-chan struct{} {
	t.Helper()
	entered := make(chan struct{})
	var once sync.Once
	captureRedactedLogs(t).onPhase(observability.PhaseCredentialWait, observability.PhaseStateEntered, func(rec map[string]any) {
		if (rootID == "" || rec["root_id"] == rootID) && (callID == "" || rec["call_id"] == callID) {
			once.Do(func() { close(entered) })
		}
	})
	return entered
}

// currentJobID names the root's current job as a joining waiter sees it.
func currentJobID(files *credentialFiles, projectID, rootID string) string {
	files.index.mu.Lock()
	defer files.index.mu.Unlock()
	root := files.index.roots[credentialRootKey(projectID, rootID)]
	if root == nil {
		return ""
	}
	return root.joinedJobID(root.trace.owner.jobSeq)
}

// joinRunningJob registers a progress recorder on the root's running job, as
// a waiting foreground call does.
func joinRunningJob(t *testing.T, files *credentialFiles, projectID, rootID string) (string, *progressRecorder) {
	t.Helper()
	jobID := currentJobID(files, projectID, rootID)
	if jobID == "" {
		t.Fatal("no running credential job to join")
	}
	files.index.mu.Lock()
	root := files.index.roots[credentialRootKey(projectID, rootID)]
	files.index.mu.Unlock()
	rec := &progressRecorder{}
	t.Cleanup(root.addProgressWaiter(jobID, rec))
	return jobID, rec
}

// phaseClock drives preparation monitors from a fake clock.
func phaseClock(c *testutil.FakeClock) observability.PhaseClock {
	return observability.PhaseClock{Now: c.Now, After: c.After}
}

// awaitPhaseCount waits for the nth "host phase" record of phase in state.
func (c *incidentLogCapture) awaitPhaseCount(t *testing.T, step string, phase observability.PrepPhase, state observability.PhaseState, n int) map[string]any {
	t.Helper()
	var found map[string]any
	testutil.WaitFor(t, step, func() bool {
		recs := c.phaseRecords(t, phase, state)
		if len(recs) < n {
			return false
		}
		found = recs[n-1]
		return true
	})
	return found
}

// phaseOwnerAttrs is the owner a "host phase" record names.
type phaseOwnerAttrs struct {
	rootID, callID, waitMode, joinedJobID string
	ownerJobSeq                           uint64
	ownerCallID, ownerRole                string
}

func ownerFromPhaseRecord(rec map[string]any) phaseOwnerAttrs {
	str := func(key string) string { v, _ := rec[key].(string); return v }
	seq, _ := rec["owner_job_seq"].(float64)
	return phaseOwnerAttrs{
		rootID: str("root_id"), callID: str("call_id"), waitMode: str("wait_mode"), joinedJobID: str("joined_job_id"),
		ownerJobSeq: uint64(seq), ownerCallID: str("owner_call_id"), ownerRole: str("owner_role"),
	}
}

// stalledStates forwards each stalled preparation state to ch.
func stalledStates(ch chan<- observability.PrepProgressState) func(observability.PrepProgressState) {
	return func(st observability.PrepProgressState) {
		if st.Stalled {
			ch <- st
		}
	}
}
