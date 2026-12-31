package bgprocess

import (
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Whatever the stages observed, a read names each destination and refusal once
// with every count kept, shows no protected value, and leaves the job's own
// record as it was.
func TestConfinementReadsAreScreenedDistinctAndComplete(t *testing.T) {
	r := NewRegistry(DefaultConfig(), Hooks{})
	proj := projectionProjector()
	r.Output.SetCaptureProjector(proj)
	history := ProgramHistory{Boundary: confine.Boundary{Applied: true}, Report: confine.Report{Confined: true}, Settled: confine.SandboxRefusals{Witness: confine.WitnessKernel}}
	attempts, refused := 0, 0
	for _, host := range []string{"a.example", projectionSecret + ".example"} {
		for _, path := range []string{"/", "/" + projectionSecret} {
			for _, allowed := range []bool{true, false} {
				for repeat := range 2 {
					attempts += repeat + 1
					history.Network = append(history.Network, confine.EgressHost{Host: host, Port: 443, RequestPath: path, Allowed: allowed, Attempts: repeat + 1})
				}
			}
		}
	}
	for _, target := range []string{"/x/1", "/x/" + projectionSecret} {
		for _, process := range []string{"sh", projectionSecret} {
			refused += 3
			history.Settled.Refusals = append(history.Settled.Refusals,
				confine.SandboxRefusal{Operation: "file-write-create", Target: target, Process: process, Count: 1},
				confine.SandboxRefusal{Operation: "file-write-create", Target: target, Process: process, Count: 2})
		}
	}
	// Also include an entry whose literal text already equals the masked token so
	// masking-induced deduplication merges its count into the masked entry.
	screened, err := proj.Text(t.Context(), captureprojection.Scope{}, "secret", projectionSecret)
	testutil.FailErr(t, "screen secret token", err)
	maskedToken := screened.Value
	history.Network = append(history.Network, confine.EgressHost{Host: maskedToken + ".example", Port: 443, RequestPath: "/", Allowed: true, Attempts: 4})
	history.Settled.Refusals = append(history.Settled.Refusals, confine.SandboxRefusal{Operation: "file-write-create", Target: "/x/" + maskedToken, Process: "sh", Count: 5})
	handle, _ := runningProgram(t, r, history)
	before, err := r.Output.ReadRawOutput("session", handle, 0)
	testutil.FailErr(t, "read job", err)
	own := before.Confinement.Refusals().Refusals
	ownBefore := append([]confine.SandboxRefusal(nil), own...)

	tasks, err := r.Output.Confinements(t.Context(), "session", nil)
	testutil.FailErr(t, "read confinement", err)
	if len(tasks) != 1 || tasks[0].TaskID != handle {
		t.Fatalf("tasks = %+v", tasks)
	}
	type hostKey struct {
		host, path string
		allowed    bool
	}
	type refusalKey struct {
		op, target, process string
	}
	gotHosts := map[hostKey]int{}
	for _, host := range tasks[0].Network {
		if strings.Contains(host.Host, projectionSecret) || strings.Contains(host.RequestPath, projectionSecret) {
			t.Fatalf("destination %+v is unscreened", host)
		}
		k := hostKey{host: host.Host, path: host.RequestPath, allowed: host.Allowed}
		if _, dup := gotHosts[k]; dup {
			t.Fatalf("destination %+v is repeated", k)
		}
		gotHosts[k] = host.Attempts
	}
	maskedHost := maskedToken + ".example"
	maskedPath := "/" + maskedToken
	wantHosts := map[hostKey]int{
		{"a.example", "/", true}:         3,
		{"a.example", "/", false}:        3,
		{"a.example", maskedPath, true}:  3,
		{"a.example", maskedPath, false}: 3,
		{maskedHost, "/", true}:          7,
		{maskedHost, "/", false}:         3,
		{maskedHost, maskedPath, true}:   3,
		{maskedHost, maskedPath, false}:  3,
	}
	if !reflect.DeepEqual(gotHosts, wantHosts) {
		t.Fatalf("destinations = %+v, want %+v", gotHosts, wantHosts)
	}

	gotRefusals := map[refusalKey]int{}
	for _, refusal := range tasks[0].Report.SandboxRefusals {
		if strings.Contains(refusal.Target, projectionSecret) || strings.Contains(refusal.Process, projectionSecret) {
			t.Fatalf("refusal %+v is unscreened", refusal)
		}
		k := refusalKey{op: refusal.Operation, target: refusal.Target, process: refusal.Process}
		if _, dup := gotRefusals[k]; dup {
			t.Fatalf("refusal %+v is repeated", k)
		}
		gotRefusals[k] = refusal.Count
	}
	wantRefusals := map[refusalKey]int{
		{"file-write-create", "/x/1", "sh"}:                     3,
		{"file-write-create", "/x/1", maskedToken}:              3,
		{"file-write-create", "/x/" + maskedToken, "sh"}:        8,
		{"file-write-create", "/x/" + maskedToken, maskedToken}: 3,
	}
	if !reflect.DeepEqual(gotRefusals, wantRefusals) {
		t.Fatalf("refusals = %+v, want %+v", gotRefusals, wantRefusals)
	}
	_ = attempts
	_ = refused
	if tasks[0].Report.BoundaryRefusal == "" {
		t.Fatal("a refused destination names no boundary refusal")
	}
	after, err := r.Output.ReadRawOutput("session", handle, 0)
	testutil.FailErr(t, "read job again", err)
	if got := after.Confinement.Refusals().Refusals; !reflect.DeepEqual(got, ownBefore) {
		t.Fatalf("the read changed the job's refusals to %+v", got)
	}
}

// A read counts every connection of a job, whether its stage has settled, is
// still running or ran before the job existed.
func TestConfinementReadsCountConnectionsOfEveryStage(t *testing.T) {
	r := NewRegistry(DefaultConfig(), Hooks{})
	r.Output.SetCaptureProjector(projectionProjector())
	stage := func(name string) *recordingLease {
		return &recordingLease{hosts: []confine.EgressHost{{Host: name, Port: 443, Allowed: true, Attempts: 1}}, omitted: 2}
	}
	var history ProgramHistory
	before := stage("before.example")
	history.Settle(appliedStage(before), confine.SandboxRefusals{}, before.hosts)
	handle, _ := runningProgram(t, r, history)
	running := stage("running.example")
	settle := r.AttachProgramStage(t.Context(), "session", handle, appliedStage(running))
	read := func() TaskConfinement {
		tasks, err := r.Output.Confinements(t.Context(), "session", nil)
		testutil.FailErr(t, "read confinement", err)
		return tasks[0]
	}
	live := read()
	settle(confine.SandboxRefusals{}, running.hosts)
	if len(live.Network) != 2 || live.NetworkOmitted != 4 {
		t.Fatalf("network = %+v and %d omitted, want two destinations and four connections", live.Network, live.NetworkOmitted)
	}
	if settled := read(); !reflect.DeepEqual(settled, live) {
		t.Fatalf("settling the stage changed the read from %+v to %+v", live, settled)
	}
}

// A destination that several stages reached shows the reply to the latest
// attempt, in whichever order the stages end.
func TestADestinationShowsTheReplyToItsLatestAttempt(t *testing.T) {
	for _, latestEndsFirst := range []bool{false, true} {
		r := NewRegistry(DefaultConfig(), Hooks{})
		r.Output.SetCaptureProjector(projectionProjector())
		handle, _ := runningProgram(t, r, ProgramHistory{})
		var ends []func()
		for _, host := range []confine.EgressHost{
			{Host: "a.example", Port: 80, Allowed: true, Attempts: 2, Reply: 2, ResponseStatus: 500, Outcome: "response_received"},
			{Host: "a.example", Port: 80, Allowed: true, Attempts: 1, Reply: 3, Outcome: "connect_failed", DialError: "timeout"},
			{Host: "a.example", Port: 80, Allowed: true, Attempts: 1},
		} {
			lease := &recordingLease{hosts: []confine.EgressHost{host}}
			settle := r.AttachProgramStage(t.Context(), "session", handle, appliedStage(lease))
			ends = append(ends, func() { settle(confine.SandboxRefusals{}, lease.hosts) })
		}
		if latestEndsFirst {
			ends[0], ends[1] = ends[1], ends[0]
		}
		for ended := range len(ends) + 1 {
			tasks, err := r.Output.Confinements(t.Context(), "session", nil)
			testutil.FailErr(t, "read confinement", err)
			got := tasks[0].Network
			if len(got) != 1 || got[0].Attempts != 4 || got[0].ResponseStatus != 0 || got[0].Outcome != "connect_failed" || got[0].DialError != "timeout" {
				t.Fatalf("latest ends first %t, %d stages ended: network = %+v", latestEndsFirst, ended, got)
			}
			if ended < len(ends) {
				ends[ended]()
			}
		}
	}
}
