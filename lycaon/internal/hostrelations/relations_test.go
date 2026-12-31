package hostrelations

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func process(pid int, owned bool, available bool) *hostprocess.CapturedProcess {
	p := &hostprocess.CapturedProcess{Process: hostprocess.Process{
		PID: pid, ParentPID: 1, Name: "server", Instance: "7:1", Executable: "/private/tool", UID: 501, Owned: owned,
		Stats: hostprocess.ProcessStats{State: "S", Started: time.Unix(1, 0), CPUTime: 1500 * time.Millisecond, ResidentBytes: 4096, Available: available},
	}}
	if owned {
		p.Launch = "launch"
	}
	return p
}

// source serves a session process and an external one, each with a socket, and
// a socket nobody could be named for.
func source(external bool, calls *int) *Source {
	mine, other := process(10, true, true), process(20, false, false)
	socket := func(port int, holder *hostprocess.CapturedProcess) hostprocess.PortHolder {
		return hostprocess.PortHolder{Socket: hostprocess.ListeningSocket{Protocol: "tcp", Address: netip.MustParseAddr("127.0.0.1"), Port: port}, Process: holder}
	}
	return &Source{
		SessionID: "session", External: external, Host: hostos.Host{},
		Capture: func(context.Context, string) (hostprocess.Capture, error) {
			*calls++
			return hostprocess.Capture{
				At: time.Unix(int64(*calls), 0), ProcessesComplete: true, ListenersComplete: true, OwnListenersComplete: true,
				Processes: []hostprocess.CapturedProcess{*mine, *other},
				Listeners: []hostprocess.PortHolder{socket(4000, mine), socket(5000, other), socket(6000, nil)},
			}, nil
		},
		Runs: func(string) map[string]string { return map[string]string{"launch": "job-1"} },
	}
}

func reading(columns ...string) recordrelations.Request {
	set := map[string]bool{}
	for _, column := range columns {
		set[column] = true
	}
	return recordrelations.Request{Columns: set}
}

// Only a call approved to control other processes sees any the session did not
// start, and their absence is not a gap.
func TestExternalProcessesNeedApproval(t *testing.T) {
	for _, external := range []bool{false, true} {
		calls := 0
		readers := &recordrelations.Readers{}
		Bind(readers, source(external, &calls))
		processes, gaps, err := readers.Processes(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "read processes", err)
		ports, portGaps, err := readers.ListeningPorts(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "read listening ports", err)
		if !external {
			if len(processes) != 1 || len(ports) != 1 || len(gaps)+len(portGaps) != 0 {
				t.Fatalf("without approval: %+v %+v, gaps %+v %+v", processes, ports, gaps, portGaps)
			}
			if *processes[0].Owned != 1 || *processes[0].JobId != "job-1" || *ports[0].JobId != "job-1" || *ports[0].Pid != 10 || *ports[0].Incarnation != "7:1" {
				t.Fatalf("session row lost its identity: %+v %+v", processes[0], ports[0])
			}
			continue
		}
		if len(processes) != 2 || *processes[1].Owned != 0 || processes[1].JobId != nil || len(ports) != 3 {
			t.Fatalf("with approval: %+v %+v", processes, ports)
		}
		if unknown := ports[2]; unknown.Pid != nil || unknown.Owned != nil || unknown.Incarnation != nil {
			t.Fatalf("an unnamed holder was described: %+v", unknown)
		}
	}
}

// A read says what is missing from what it may show: the session's own view
// names only its own gaps, an approved one those of the whole host.
func TestReadsReportTheGapsOfTheirOwnView(t *testing.T) {
	gap := func(relation string, count int64) []recordrelations.Incomplete {
		return []recordrelations.Incomplete{{Reason: recordrelations.ReasonUnobserved, Subject: relation, Count: count}}
	}
	for _, tc := range []struct {
		name                                    string
		capture                                 hostprocess.Capture
		processes, ports, allProcesses, allPort []recordrelations.Incomplete
	}{
		{"another program unread", hostprocess.Capture{Unread: 3, ProcessesComplete: true, OwnListenersComplete: true},
			nil, nil, gap("processes", 3), gap("listening_ports", 1)},
		{"the session's program unread", hostprocess.Capture{Unread: 1, OwnUnread: 1, ProcessesComplete: true, ListenersComplete: true},
			gap("processes", 1), gap("listening_ports", 1), gap("processes", 1), nil},
		{"the list is partial", hostprocess.Capture{ListenersComplete: true, OwnListenersComplete: true},
			nil, nil, gap("processes", 1), nil},
	} {
		for _, external := range []bool{false, true} {
			readers := &recordrelations.Readers{}
			Bind(readers, &Source{External: external, Runs: func(string) map[string]string { return nil }, Capture: func(context.Context, string) (hostprocess.Capture, error) { return tc.capture, nil }})
			_, processes, err := readers.Processes(t.Context(), recordrelations.Request{})
			testutil.FailErr(t, "read processes", err)
			_, ports, err := readers.ListeningPorts(t.Context(), recordrelations.Request{})
			testutil.FailErr(t, "read listening ports", err)
			wantProcesses, wantPorts := tc.processes, tc.ports
			if external {
				wantProcesses, wantPorts = tc.allProcesses, tc.allPort
			}
			if !slices.Equal(processes, wantProcesses) || !slices.Equal(ports, wantPorts) {
				t.Errorf("%s, external %t: gaps %+v and %+v, want %+v and %+v", tc.name, external, processes, ports, wantProcesses, wantPorts)
			}
		}
	}
}

// Whether the session started a process stays unknown where the host hides it,
// and only a statement that reads it is told.
func TestHiddenDescentLeavesOwnershipUnknown(t *testing.T) {
	hidden := process(30, false, true)
	hidden.DescentUnknown = true
	readers := &recordrelations.Readers{}
	Bind(readers, &Source{External: true, Runs: func(string) map[string]string { return nil }, Capture: func(context.Context, string) (hostprocess.Capture, error) {
		return hostprocess.Capture{ProcessesComplete: true, ListenersComplete: true, OwnUnread: 1, Processes: []hostprocess.CapturedProcess{*hidden}, Listeners: []hostprocess.PortHolder{{Process: hidden}}}, nil
	}})
	want := []recordrelations.Incomplete{{Reason: recordrelations.ReasonUnobserved, Subject: "owned", Count: 1}}
	processes, gaps, err := readers.Processes(t.Context(), reading("pid", "owned"))
	testutil.FailErr(t, "read processes", err)
	ports, portGaps, err := readers.ListeningPorts(t.Context(), reading("pid", "owned"))
	testutil.FailErr(t, "read listening ports", err)
	if len(processes) != 1 || processes[0].Owned != nil || len(ports) != 1 || ports[0].Pid == nil || ports[0].Owned != nil || !slices.Equal(gaps, want) || !slices.Equal(portGaps, want) {
		t.Fatalf("hidden descent: %+v %+v, gaps %+v %+v", processes, ports, gaps, portGaps)
	}
	if _, gaps, err = readers.Processes(t.Context(), reading("pid")); err != nil || len(gaps) != 0 {
		t.Fatalf("a statement that does not read it reports %+v (%v)", gaps, err)
	}
}

// A statement's relations share a capture; the next statement takes its own.
func TestOneCapturePerStatement(t *testing.T) {
	calls := 0
	readers := &recordrelations.Readers{}
	Bind(readers, source(false, &calls))
	for want := 1; want <= 2; want++ {
		ctx := recordrelations.WithStatementScope(t.Context())
		processes, _, err := readers.Processes(ctx, recordrelations.Request{})
		testutil.FailErr(t, "read processes", err)
		ports, _, err := readers.ListeningPorts(ctx, recordrelations.Request{})
		testutil.FailErr(t, "read listening ports", err)
		if calls != want || processes[0].CapturedAt != ports[0].CapturedAt {
			t.Fatalf("statement %d: %d captures, processes at %s, ports at %s", want, calls, processes[0].CapturedAt, ports[0].CapturedAt)
		}
	}
}

// A counter the platform withheld is null, and only a statement that reads it
// is told.
func TestWithheldCountersAreUnknown(t *testing.T) {
	calls := 0
	readers := &recordrelations.Readers{}
	Bind(readers, source(true, &calls))
	rows, gaps, err := readers.Processes(t.Context(), reading("pid", "cpu_ms"))
	testutil.FailErr(t, "read processes", err)
	if *rows[0].CpuMs != 1500 || rows[1].CpuMs != nil || rows[1].ResidentBytes != nil {
		t.Fatalf("counters = %+v", rows)
	}
	want := recordrelations.Incomplete{Reason: recordrelations.ReasonUnobserved, Subject: "cpu_ms", Count: 1}
	if len(gaps) != 1 || gaps[0] != want {
		t.Fatalf("gaps = %+v, want %+v", gaps, want)
	}
	if _, gaps, err = readers.Processes(t.Context(), reading("pid", "name")); err != nil || len(gaps) != 0 {
		t.Fatalf("a statement that reads no counter reports %+v (%v)", gaps, err)
	}
}

type silentMachine struct{ hostos.Host }

var errSilent = errors.New("not reported")

func (silentMachine) System(context.Context) (hostos.System, error) {
	return hostos.System{}, errSilent
}
func (silentMachine) Version(context.Context) (string, error)        { return "", errSilent }
func (silentMachine) Processors(context.Context, bool) (int, error)  { return 0, errSilent }
func (silentMachine) PhysicalMemory(context.Context) (uint64, error) { return 0, errSilent }

func TestSystemInfoReportsOnlyWhatThePlatformSupplies(t *testing.T) {
	for _, tc := range []struct {
		name  string
		host  Machine
		known bool
	}{{"supplied", hostos.Host{}, hostos.Host{}.Capabilities().Machine}, {"withheld", silentMachine{}, false}} {
		readers := &recordrelations.Readers{}
		Bind(readers, &Source{Host: tc.host})
		rows, gaps, err := readers.SystemInfo(t.Context(), reading("memory_bytes", "os_version"))
		testutil.FailErr(t, "read system info", err)
		if len(rows) != 1 || (rows[0].MemoryBytes != nil) != tc.known || (rows[0].OsVersion != nil) != tc.known || (len(gaps) == 0) != tc.known {
			t.Fatalf("%s: %+v with gaps %+v", tc.name, rows, gaps)
		}
	}
}

// markStrings sets every string a value can hold to the name of its field.
func markStrings(v reflect.Value, name string) {
	switch v.Kind() {
	case reflect.String:
		v.SetString("@" + name + "@")
	case reflect.Struct:
		for i := range v.NumField() {
			if field := v.Type().Field(i); field.IsExported() {
				markStrings(v.Field(i), name+"."+field.Name)
			}
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		markStrings(v.Index(0), name)
	default: // No other kind of these fields holds text.
	}
}

// Of everything the host knows about a process or a resource, only these
// fields reach a row: no path, command line, address of a service or reason.
func TestOnlyPublicHostFactsReachARow(t *testing.T) {
	var held hostprocess.CapturedProcess
	markStrings(reflect.ValueOf(&held).Elem(), "process")
	held.Owned = true
	var resource hostresources.State
	markStrings(reflect.ValueOf(&resource).Elem(), "resource")
	s := &Source{
		Capture: func(context.Context, string) (hostprocess.Capture, error) {
			return hostprocess.Capture{ListenersComplete: true, Processes: []hostprocess.CapturedProcess{held},
				Listeners: []hostprocess.PortHolder{{Process: &held}}}, nil
		},
		Runs: func(string) map[string]string { return nil },
		Resources: func(context.Context) (hostresources.Snapshot, error) {
			return hostresources.Snapshot{Resources: []hostresources.State{resource}}, nil
		},
	}
	readers := &recordrelations.Readers{}
	Bind(readers, s)
	processes, _, err := readers.Processes(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read processes", err)
	ports, _, err := readers.ListeningPorts(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read listening ports", err)
	resources, _, err := readers.HostResources(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read host resources", err)
	for _, tc := range []struct {
		rows any
		want []string
	}{
		{processes, []string{"process.Process.Instance", "process.Process.Name", "process.Process.Stats.State"}},
		{ports, []string{"process.Process.Instance"}},
		{resources, []string{"resource.Access", "resource.Connections.Mode", "resource.Family", "resource.HostSupport",
			"resource.ID", "resource.Label", "resource.Status"}},
	} {
		if got := markedFields(t, tc.rows); !slices.Equal(got, tc.want) {
			t.Errorf("%T shows %q, want %q", tc.rows, got, tc.want)
		}
	}
}

var fieldMark = regexp.MustCompile(`@([\w.]+)@`)

func markedFields(t *testing.T, rows any) []string {
	t.Helper()
	encoded, err := json.Marshal(rows)
	testutil.FailErr(t, "encode rows", err)
	var fields []string
	for _, match := range fieldMark.FindAllStringSubmatch(string(encoded), -1) {
		fields = append(fields, match[1])
	}
	slices.Sort(fields)
	return slices.Compact(fields)
}
