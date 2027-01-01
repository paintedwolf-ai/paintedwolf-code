// Package endpointprobe observes the endpoints that waiting queries name. A
// query alone sends nothing: only the watch of an admitted wait or subscription
// starts a series of probes, and the series ends with the last of them.
package endpointprobe

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/readiness"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

const (
	firstInterval = 250 * time.Millisecond
	lastInterval  = 2 * time.Second
	// maxConcurrent limits the probes of all sessions together.
	maxConcurrent = 4
)

// Ports are local ports that a session may connect to. All covers every port.
type Ports struct {
	All    bool
	Listed []uint16
}

func (p Ports) covers(port uint16) bool { return p.All || slices.Contains(p.Listed, port) }

func (p Ports) equal(o Ports) bool { return p.All == o.All && slices.Equal(p.Listed, o.Listed) }

// Reader is the session, or the worker in it, whose query names an endpoint.
type Reader struct {
	SessionID, RootSessionID, OwnerID, ProjectID, ProjectDir string
	// ToolCallID is the call that waits. A question about a host names it.
	ToolCallID string
	// Approved are the ports that the waiting call itself was approved for.
	Approved Ports
}

// Holder says who listens on a local port.
type Holder int

const (
	// HeldByOther is also the answer when the host cannot tell.
	HeldByOther Holder = iota
	HeldByNobody
	HeldByReader
)

// Config names what a prober asks of the host. Each answer is asked anew for
// every probe, so a permission that is taken back ends the series.
type Config struct {
	// Granted returns the ports that the reader's chat may connect to now.
	Granted func(Reader) Ports
	// Holder tells a reader's own listener from that of another program.
	Holder func(ctx context.Context, reader Reader, port uint16) Holder
	// Screen returns the text without protected values.
	Screen func(ctx context.Context, text string) (string, error)
	// Changed is called after an endpoint answered otherwise than before.
	Changed func(projectID, sessionID string)
}

// Prober runs one series of probes for each endpoint, reader and permission.
type Prober struct {
	slots chan struct{}

	mu      sync.Mutex
	config  Config
	running []*series
	started int64
}

// New returns a prober that observes nothing until Configure.
func New() *Prober { return &Prober{slots: make(chan struct{}, maxConcurrent)} }

// Configure connects the prober to the host.
func (p *Prober) Configure(config Config) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.config = config
}

// series is one run of probes. What an ended series still learns is dropped.
type series struct {
	target     target
	reader     Reader
	generation string
	stop       context.CancelFunc
	watches    map[string]bool

	// answer is the last one that established something.
	answer   readiness.Result
	observed time.Time
	refused  error
}

func (s *series) is(t target, reader Reader) bool {
	return s.target == t && s.reader.SessionID == reader.SessionID && s.reader.OwnerID == reader.OwnerID && s.reader.Approved.equal(reader.Approved)
}

type lookKey struct{}

// look is one evaluation of a watch: it collects the series that the query reads.
type look struct {
	prober  *Prober
	watchID string
	reader  Reader
	read    []*series
	refused error
}

// Begin makes the reads under ctx start the probes of their endpoints for
// watchID. The caller reports how the evaluation ended, and end returns the
// refusal of an endpoint that the reader may not reach.
func (p *Prober) Begin(ctx context.Context, watchID string, reader Reader) (_ context.Context, end func(error) error) {
	if watchID == "" {
		return ctx, func(err error) error { return err }
	}
	l := &look{prober: p, watchID: watchID, reader: reader}
	return context.WithValue(ctx, lookKey{}, l), func(err error) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		if l.refused != nil {
			return l.refused
		}
		if err == nil {
			// The query may read other endpoints than last time.
			p.leaveLocked(func(s *series, id string) bool { return id == watchID && !slices.Contains(l.read, s) })
		}
		return err
	}
}

// Release ends the series of every watch that live refuses.
func (p *Prober) Release(live func(watchID string) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.leaveLocked(func(_ *series, id string) bool { return !live(id) })
}

func (p *Prober) leaveLocked(leaves func(s *series, watchID string) bool) {
	p.running = slices.DeleteFunc(p.running, func(s *series) bool {
		for id := range s.watches {
			if leaves(s, id) {
				delete(s.watches, id)
			}
		}
		if len(s.watches) > 0 {
			return false
		}
		s.stop()
		return true
	})
}

// Rows reads what the session's series have observed. Under Begin it first
// starts the one that the read names.
func (p *Prober) Rows(ctx context.Context, sessionID string, req recordrelations.Request) ([]recordrelations.EndpointReadinessRow, []recordrelations.Incomplete, error) {
	named, hasTarget := req.Equal["target"].(string)
	l, _ := ctx.Value(lookKey{}).(*look)
	if !hasTarget {
		if l != nil {
			return nil, nil, &recordrelations.FilterRequiredError{Relation: recordrelations.EndpointReadiness, Column: "target"}
		}
		return p.observed(sessionID), nil, nil
	}
	method, _ := req.Equal["method"].(string)
	wanted, valid := parseTarget(named, method)
	if protocol, ok := req.Equal["protocol"].(string); !valid || ok && protocol != wanted.protocol {
		if l == nil {
			return nil, nil, nil
		}
		return nil, nil, l.refuse(projectpaths.RefuseOperandEarly("wait", "", named, "an http or https URL with protocol 'http' and method 'GET' or 'HEAD', or HOST:PORT on this machine with protocol 'tcp'"))
	}
	if l != nil {
		if err := l.join(ctx, wanted); err != nil {
			if toolrejection.AsToolReject(err) != nil {
				err = l.refuse(err)
			}
			return nil, nil, err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var rows []recordrelations.EndpointReadinessRow
	for _, s := range p.running {
		if s.target != wanted || s.reader.SessionID != sessionID || l != nil && !s.is(wanted, l.reader) {
			continue
		}
		if s.refused != nil && l != nil {
			l.refused = s.refused
			return nil, nil, s.refused
		}
		if !s.observed.IsZero() {
			// The query compares the column with its own spelling.
			rows = append(rows, s.row(named))
		}
	}
	if len(rows) == 0 {
		return nil, []recordrelations.Incomplete{{Reason: recordrelations.ReasonUnobserved, Count: 1}}, nil
	}
	return rows, nil, nil
}

func (p *Prober) observed(sessionID string) []recordrelations.EndpointReadinessRow {
	p.mu.Lock()
	defer p.mu.Unlock()
	var rows []recordrelations.EndpointReadinessRow
	for _, s := range p.running {
		if s.reader.SessionID != sessionID || s.observed.IsZero() {
			continue
		}
		name := s.target.address
		if s.target.protocol == protocolTCP {
			name = s.target.endpoint()
		}
		rows = append(rows, s.row(name))
	}
	return rows
}

func (l *look) refuse(err error) error {
	l.prober.mu.Lock()
	defer l.prober.mu.Unlock()
	l.refused = err
	return err
}

// join makes the watch one of those that the series for t serves.
func (l *look) join(ctx context.Context, t target) error {
	p := l.prober
	p.mu.Lock()
	config := p.config
	i := slices.IndexFunc(p.running, func(s *series) bool { return s.is(t, l.reader) })
	if i >= 0 {
		l.add(p.running[i])
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()
	if config.Screen == nil {
		return recordrelations.ErrNoReader
	}
	screened, err := config.Screen(ctx, t.address)
	if err != nil {
		return err
	}
	if screened != t.address {
		return toolrejection.RejectInvalidArguments(policycode.WaitProbeSecretUnsupported, map[string]any{"surface": "wait_probe"})
	}
	if _, err := config.reach(ctx, l.reader, t); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if i := slices.IndexFunc(p.running, func(s *series) bool { return s.is(t, l.reader) }); i >= 0 {
		l.add(p.running[i])
		return nil
	}
	p.started++
	running, stop := context.WithCancel(context.WithoutCancel(ctx))
	s := &series{target: t, reader: l.reader, generation: strconv.FormatInt(p.started, 10), stop: stop, watches: map[string]bool{}}
	p.running = append(p.running, s)
	l.add(s)
	go p.run(running, config, s)
	return nil
}

// add is called with the prober's lock held.
func (l *look) add(s *series) {
	s.watches[l.watchID] = true
	l.read = append(l.read, s)
}

// reach decides whether the reader may connect to the target now. dial is false
// for a local port that nobody listens on: no connection is needed to say so.
func (c Config) reach(ctx context.Context, reader Reader, t target) (dial bool, err error) {
	if !t.local || reader.Approved.covers(t.port) || c.Granted != nil && c.Granted(reader).covers(t.port) {
		return true, nil
	}
	if c.Holder != nil {
		switch c.Holder(ctx, reader, t.port) {
		case HeldByReader:
			return true, nil
		case HeldByNobody:
			return false, nil
		case HeldByOther:
		}
	}
	return false, &toolrejection.ToolReject{Code: policycode.SandboxTryLoopbackConnect, Data: map[string]any{"port": t.port}}
}

func (p *Prober) run(ctx context.Context, config Config, s *series) {
	interval := firstInterval
	for {
		p.probe(ctx, config, s)
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		interval = min(2*interval, lastInterval)
	}
}

func (p *Prober) probe(ctx context.Context, config Config, s *series) {
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	case <-ctx.Done():
		return
	}
	dial, err := config.reach(ctx, s.reader, s.target)
	answer := readiness.Result{Verdict: readiness.Silent}
	if dial && err == nil {
		answer, err = s.ask(ctx)
	}
	p.mu.Lock()
	known := answer.Verdict == readiness.Answered || answer.Verdict == readiness.Silent
	if ctx.Err() != nil || err == nil && !known {
		p.mu.Unlock()
		return
	}
	changed := err != nil && s.refused == nil || err == nil && (s.observed.IsZero() || s.answer != answer)
	if s.refused = err; err == nil {
		s.answer, s.observed = answer, time.Now().UTC()
	}
	p.mu.Unlock()
	if changed && config.Changed != nil {
		config.Changed(s.reader.ProjectID, s.reader.SessionID)
	}
}

// ask sends one probe. An error says that the reader may not reach the target.
func (s *series) ask(ctx context.Context) (readiness.Result, error) {
	command := confine.EgressCommand{
		SessionID: s.reader.SessionID, RootSessionID: s.reader.RootSessionID, ProjectID: s.reader.ProjectID,
		ProjectDir: s.reader.ProjectDir, ToolCallID: s.reader.ToolCallID, ActionID: "endpoint-probe-" + s.generation, Image: "wait",
	}
	defer confine.ForgetEgressAction(command.SessionID, command.ActionID)
	access := readiness.Access{Command: command, Loopback: func(port uint16) bool { return s.target.local && port == s.target.port }}
	if s.target.protocol == protocolTCP {
		return readiness.TCP(ctx, access, s.target.address, s.target.port), nil
	}
	answer := readiness.HTTP(ctx, access, s.target.method, s.target.address)
	if answer.Verdict == readiness.HostDenied {
		return answer, toolrejection.RejectInvalidArguments(policycode.HttpRequestHostDenied, map[string]any{"host": s.target.host()})
	}
	return answer, nil
}
