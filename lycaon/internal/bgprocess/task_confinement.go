package bgprocess

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
)

// TaskConfinement is what one retained job's boundary allowed and refused,
// screened for reading.
type TaskConfinement struct {
	TaskID  string
	Network []confine.EgressHost
	// NetworkOmitted counts connections that Network does not name.
	NetworkOmitted int
	Report         confine.Report
	// Refusals is how many distinct refusals were reported, before screening
	// joins some of them, and nil when some were lost.
	Refusals *int
	// SettledProcesses counts processes the host ended with the job.
	SettledProcesses int
	// Unscreened says why the job's text could not be screened. Its text is
	// left out then; what the host counted stands.
	Unscreened error
}

// Confinements reads the session's retained jobs. It fails only when ctx ends.
func (r *Output) Confinements(ctx context.Context, sessionID string) ([]TaskConfinement, error) {
	var out []TaskConfinement
	for _, job := range r.jobs.outputJobs(sessionID, nil) {
		proc := job.proc
		r.jobs.mu.Lock()
		confinement, running := proc.confinementLocked(), !proc.hasExit
		reason, settled := proc.reason, proc.settledProcesses
		network, omitted := proc.destinationsLocked()
		projector := r.projector
		r.jobs.mu.Unlock()
		if running {
			reason, settled = "", 0
		}
		screen := taskScreen{projector: projector, scope: processCaptureScope(proc)}
		observed := confinement.RefusalContext(running, reason, settled)
		observed.MediatedNetwork = network
		refusal := confine.AttributeRefusal(confinement.Boundary, observed)
		if confinement.Boundary.Applied && !running {
			settled = confinement.MergedObservation(refusal.Observation).SettledProcesses
		}
		task := TaskConfinement{TaskID: job.ID, Network: network, NetworkOmitted: omitted, SettledProcesses: settled}
		refusals := confinement.Refusals()
		task.Refusals, task.Report = refusals.Counted(), confinement.Report.WithSandboxRefusals(refusals)
		task.Report.BoundaryRefusal = string(refusal.Attribution)
		if err := screen.confinement(ctx, &task); err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("read confinement of %s: %w", job.ID, err)
			}
			task.Unscreened, task.Network, task.Report.SandboxRefusals = err, nil, nil
		}
		// Masking can make two rows name the same thing, so it comes first.
		task.Network, task.Report.SandboxRefusals = foldNetwork(task.Network), foldRefusals(task.Report.SandboxRefusals)
		out = append(out, task)
	}
	return out, nil
}

// foldNetwork joins what several stages of one program observed of the same
// destination. The latest attempt's reply stands, whichever stage ended last.
func foldNetwork(hosts []confine.EgressHost) []confine.EgressHost {
	var out []confine.EgressHost
	for _, host := range hosts {
		i := slices.IndexFunc(out, func(seen confine.EgressHost) bool { return sameDestination(seen, host) })
		if i < 0 {
			out = append(out, host)
			continue
		}
		latest, earlier := host, out[i]
		if earlier.Reply > latest.Reply {
			latest, earlier = earlier, latest
		}
		latest.Attempts += earlier.Attempts
		latest.Detection = cmp.Or(latest.Detection, earlier.Detection)
		out[i] = latest
	}
	return out
}

func sameDestination(a, b confine.EgressHost) bool {
	return a.Host == b.Host && a.Port == b.Port && a.Transport == b.Transport &&
		a.RequestMethod == b.RequestMethod && a.RequestPath == b.RequestPath &&
		a.Allowed == b.Allowed && a.Inherited == b.Inherited
}

func foldRefusals(refusals []confine.SandboxRefusal) []confine.SandboxRefusal {
	var out []confine.SandboxRefusal
	for _, refusal := range refusals {
		i := slices.IndexFunc(out, func(seen confine.SandboxRefusal) bool {
			return seen.Operation == refusal.Operation && seen.Target == refusal.Target &&
				seen.Process == refusal.Process && seen.PeerRefusal == refusal.PeerRefusal
		})
		if i < 0 {
			out = append(out, refusal)
			continue
		}
		out[i].Count += refusal.Count
	}
	return out
}

// taskScreen masks protected values in text a program or its peers chose.
type taskScreen struct {
	projector *captureprojection.Projector
	scope     captureprojection.Scope
}

func (s taskScreen) confinement(ctx context.Context, task *TaskConfinement) error {
	for i := range task.Network {
		host := &task.Network[i]
		if err := s.text(ctx, "capture.process.network", &host.Host, &host.RequestMethod, &host.RequestPath, &host.DialError); err != nil {
			return err
		}
	}
	for i := range task.Report.SandboxRefusals {
		refusal := &task.Report.SandboxRefusals[i]
		if err := s.text(ctx, "capture.process.refusal", &refusal.Target, &refusal.Process, &refusal.Grant, &refusal.OwnSocketReference); err != nil {
			return err
		}
	}
	return nil
}

func (s taskScreen) text(ctx context.Context, label string, values ...*string) error {
	for _, value := range values {
		if strings.TrimSpace(*value) == "" {
			continue
		}
		if s.projector == nil {
			return captureprojection.ErrUnavailable
		}
		screened, err := s.projector.Text(ctx, s.scope, label, *value)
		if err != nil {
			return err
		}
		*value = screened.Value
	}
	return nil
}
