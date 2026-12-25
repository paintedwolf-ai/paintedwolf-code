// Package hostrelations reads the host and the session's place on it as rows of
// the records database.
package hostrelations

import (
	"context"
	"math"
	"sync"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// Source is one session's view of its host.
type Source struct {
	SessionID string
	// External admits processes and sockets the session did not start.
	External bool
	// Capture observes the host once.
	Capture func(ctx context.Context, session string) (hostprocess.Capture, error)
	// Runs maps each launch of the session to its recorded run.
	Runs func(session string) map[string]string
	Host Machine
	// Roots lists what the sandbox opens; false when it has no boundary.
	Roots func(ctx context.Context) ([]confine.SandboxRoot, bool)
	// Grants reports the session's standing on each capability.
	Grants func(ctx context.Context) ([]capabilitygrants.Standing, error)
	// Resources is the host-resource snapshot of the session.
	Resources func(ctx context.Context) (hostresources.Snapshot, error)

	host      perStatement[snapshot]
	roots     perStatement[sandbox]
	grants    perStatement[[]capabilitygrants.Standing]
	resources perStatement[hostresources.Snapshot]
}

// perStatement holds one observation for as long as its statement runs.
type perStatement[T any] struct {
	mu        sync.Mutex
	statement *recordrelations.StatementScope
	value     T
}

func (p *perStatement[T]) read(ctx context.Context, observe func(context.Context) (T, error)) (T, error) {
	scope := recordrelations.StatementScopeFrom(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	if scope != nil && scope == p.statement {
		return p.value, nil
	}
	value, err := observe(ctx)
	if err == nil {
		p.statement, p.value = scope, value
	}
	return value, err
}

// Machine is what the platform reports about itself.
type Machine interface {
	CatalogPlatform() hostos.CatalogPlatform
	System(ctx context.Context) (hostos.System, error)
	Version(ctx context.Context) (string, error)
	Processors(ctx context.Context, all bool) (int, error)
	PhysicalMemory(ctx context.Context) (uint64, error)
}

type snapshot struct {
	hostprocess.Capture
	runs map[string]string
}

// Bind attaches the relations this source reads.
func Bind(readers *recordrelations.Readers, s *Source) {
	readers.Processes = s.processes
	readers.ListeningPorts = s.listeningPorts
	readers.SystemInfo = s.systemInfo
	readers.SandboxRoots = s.sandboxRoots
	readers.Grants = s.capabilityGrants
	readers.HostResources = s.hostResources
}

// snapshot returns the statement's one capture, so its relations agree.
func (s *Source) snapshot(ctx context.Context) (snapshot, error) {
	return s.host.read(ctx, func(ctx context.Context) (snapshot, error) {
		capture, err := s.Capture(ctx, s.SessionID)
		if err != nil {
			return snapshot{}, err
		}
		// A run is recorded before its process starts, so every captured
		// launch already has its record.
		return snapshot{Capture: capture, runs: s.Runs(s.SessionID)}, nil
	})
}

func (c snapshot) run(p hostprocess.CapturedProcess) *string {
	if !p.Owned {
		return nil
	}
	handle := c.runs[string(p.Launch)]
	return known(handle, handle != "")
}

func (s *Source) processes(ctx context.Context, req recordrelations.Request) ([]recordrelations.ProcessesRow, []recordrelations.Incomplete, error) {
	c, err := s.snapshot(ctx)
	if err != nil {
		return nil, nil, err
	}
	gaps := missing{req: req}
	rows := []recordrelations.ProcessesRow{}
	for _, p := range c.Processes {
		if !p.Owned && !s.External {
			continue
		}
		row := recordrelations.ProcessesRow{
			Pid: int64(p.PID), Incarnation: p.Instance, Ppid: int64(p.ParentPID), Name: p.Name,
			State: known(p.Stats.State, p.Stats.State != ""), Owned: known(flag(p.Owned), !p.DescentUnknown), JobId: c.run(p),
			StartedAt:     known(timelayout.Format(p.Stats.Started), !p.Stats.Started.IsZero()),
			CpuMs:         known(p.Stats.CPUTime.Milliseconds(), p.Stats.Available),
			ResidentBytes: size(p.Stats.ResidentBytes, p.Stats.Available),
			CapturedAt:    timelayout.Format(c.At), RowUntrusted: true,
		}
		gaps.note("state", row.State == nil)
		gaps.note("owned", row.Owned == nil)
		gaps.note("started_at", row.StartedAt == nil)
		gaps.note("cpu_ms", row.CpuMs == nil)
		gaps.note("resident_bytes", row.ResidentBytes == nil)
		rows = append(rows, row)
	}
	if s.External {
		gaps.add("processes", int64(c.Unread))
		if !c.ProcessesComplete {
			gaps.add("processes", 1)
		}
	} else {
		gaps.add("processes", int64(c.OwnUnread))
	}
	return rows, gaps.found, nil
}

func (s *Source) listeningPorts(ctx context.Context, req recordrelations.Request) ([]recordrelations.ListeningPortsRow, []recordrelations.Incomplete, error) {
	c, err := s.snapshot(ctx)
	if err != nil {
		return nil, nil, err
	}
	gaps := missing{req: req}
	rows := []recordrelations.ListeningPortsRow{}
	for _, l := range c.Listeners {
		if !s.External && (l.Process == nil || !l.Process.Owned) {
			continue
		}
		row := recordrelations.ListeningPortsRow{
			Port: int64(l.Socket.Port), Protocol: string(l.Socket.Protocol), Address: l.Socket.Address.String(),
			CapturedAt: timelayout.Format(c.At),
		}
		if h := l.Process; h != nil {
			row.Pid, row.Incarnation, row.Owned, row.JobId = new(int64(h.PID)), &h.Instance, known(flag(h.Owned), !h.DescentUnknown), c.run(*h)
		}
		for _, column := range []string{"pid", "incarnation"} {
			gaps.note(column, l.Process == nil)
		}
		gaps.note("owned", row.Owned == nil)
		rows = append(rows, row)
	}
	if s.External && !c.ListenersComplete || !s.External && !c.OwnListenersComplete {
		gaps.add("listening_ports", 1)
	}
	return rows, gaps.found, nil
}

func (s *Source) systemInfo(ctx context.Context, req recordrelations.Request) ([]recordrelations.SystemInfoRow, []recordrelations.Incomplete, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	system, systemErr := s.Host.System(ctx)
	version, versionErr := s.Host.Version(ctx)
	processors, processorsErr := s.Host.Processors(ctx, false)
	memory, memoryErr := s.Host.PhysicalMemory(ctx)
	row := recordrelations.SystemInfoRow{
		Os:          string(s.Host.CatalogPlatform()),
		Arch:        known(system.Machine, systemErr == nil && system.Machine != ""),
		OsVersion:   known(version, versionErr == nil && version != ""),
		CpuCount:    known(int64(processors), processorsErr == nil && processors > 0),
		MemoryBytes: size(memory, memoryErr == nil && memory > 0),
	}
	gaps := missing{req: req}
	gaps.note("arch", row.Arch == nil)
	gaps.note("os_version", row.OsVersion == nil)
	gaps.note("cpu_count", row.CpuCount == nil)
	gaps.note("memory_bytes", row.MemoryBytes == nil)
	return []recordrelations.SystemInfoRow{row}, gaps.found, nil
}

// missing gathers the facts the platform did not supply, only for columns the
// statement reads.
type missing struct {
	req   recordrelations.Request
	found []recordrelations.Incomplete
}

func (m *missing) note(column string, absent bool) {
	if absent && m.req.Reads(column) {
		m.add(column, 1)
	}
}

func (m *missing) add(subject string, count int64) {
	if count == 0 {
		return
	}
	for i := range m.found {
		if m.found[i].Subject == subject {
			m.found[i].Count += count
			return
		}
	}
	m.found = append(m.found, recordrelations.Incomplete{Reason: recordrelations.ReasonUnobserved, Subject: subject, Count: count})
}

func known[T any](value T, ok bool) *T {
	if !ok {
		return nil
	}
	return &value
}

func size(value uint64, ok bool) *int64 {
	return known(int64(value), ok && value <= math.MaxInt64) //nolint:gosec // The bound is checked beside it.
}

func flag(set bool) int64 {
	if set {
		return 1
	}
	return 0
}
