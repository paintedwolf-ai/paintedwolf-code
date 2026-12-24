package bgprocess

import (
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Whatever the stages observed, a read names each destination and refusal once
// with every count kept, shows no protected value, and leaves the job's own
// record as it was.
func TestConfinementReadsAreScreenedDistinctAndComplete(t *testing.T) {
	r := NewRegistry(DefaultConfig(), Hooks{})
	r.Output.SetCaptureProjector(projectionProjector())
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
	handle, _ := runningProgram(t, r, history)
	before, err := r.Output.ReadRawOutput("session", handle, 0)
	testutil.FailErr(t, "read job", err)
	own := before.Confinement.Refusals().Refusals
	ownBefore := append([]confine.SandboxRefusal(nil), own...)

	tasks, err := r.Output.Confinements(t.Context(), "session", handle)
	testutil.FailErr(t, "read confinement", err)
	if len(tasks) != 1 || tasks[0].TaskID != handle {
		t.Fatalf("tasks = %+v", tasks)
	}
	seenHosts, seenRefusals := map[string]bool{}, map[string]bool{}
	for _, host := range tasks[0].Network {
		key := strings.Join([]string{host.Host, host.RequestPath, map[bool]string{true: "allowed"}[host.Allowed]}, " ")
		if seenHosts[key] || strings.Contains(key, projectionSecret) {
			t.Fatalf("destination %q is repeated or unscreened", key)
		}
		seenHosts[key] = true
		attempts -= host.Attempts
	}
	for _, refusal := range tasks[0].Report.SandboxRefusals {
		key := refusal.Target + " " + refusal.Process
		if seenRefusals[key] || strings.Contains(key, projectionSecret) {
			t.Fatalf("refusal %q is repeated or unscreened", key)
		}
		seenRefusals[key] = true
		refused -= refusal.Count
	}
	if attempts != 0 || refused != 0 {
		t.Fatalf("%d attempts and %d refusals are not in the read", attempts, refused)
	}
	if tasks[0].Report.BoundaryRefusal == "" {
		t.Fatal("a refused destination names no boundary refusal")
	}
	after, err := r.Output.ReadRawOutput("session", handle, 0)
	testutil.FailErr(t, "read job again", err)
	if got := after.Confinement.Refusals().Refusals; !reflect.DeepEqual(got, ownBefore) {
		t.Fatalf("the read changed the job's refusals to %+v", got)
	}
}
