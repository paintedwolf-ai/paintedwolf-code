package approvalstate

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
)

func TestPortGrantRuntimeViewSemantics(t *testing.T) {
	t.Parallel()
	grants := map[string][]hitl.LocalPort{}
	source := func(session, _ string) []hitl.LocalPort {
		return grants[session]
	}

	listenRT := NewSandboxPortGrantRuntime()
	listenRT.SetPortGrantsSource(source, PortDirectionListen)
	connectRT := NewSandboxPortGrantRuntime()
	connectRT.SetPortGrantsSource(source, PortDirectionConnect)

	if granted, _ := listenRT.SessionPortsForProject("chat", ""); granted {
		t.Fatal("empty runtime reports a listen grant")
	}
	if granted, _ := connectRT.SessionPortsForProject("chat", ""); granted {
		t.Fatal("empty runtime reports a connect grant")
	}

	// Listen-only grant is visible only on the listen view.
	grants["chat"] = []hitl.LocalPort{{Port: 8000, Listen: true}}
	if granted, ports := listenRT.SessionPortsForProject("chat", ""); !granted || len(ports) != 1 || ports[0] != 8000 {
		t.Fatalf("listen grant: granted=%v ports=%v", granted, ports)
	}
	if granted, _ := connectRT.SessionPortsForProject("chat", ""); granted {
		t.Fatal("listen-only grant leaked into connect view")
	}

	// Combined + second port unions cleanly in sorted order.
	grants["chat"] = append(grants["chat"], hitl.LocalPort{Port: 9000, Listen: true, Connect: true})
	if granted, ports := listenRT.SessionPortsForProject("chat", ""); !granted || len(ports) != 2 || ports[0] != 8000 || ports[1] != 9000 {
		t.Fatalf("union of listen grants: granted=%v ports=%v", granted, ports)
	}
	if granted, ports := connectRT.SessionPortsForProject("chat", ""); !granted || len(ports) != 1 || ports[0] != 9000 {
		t.Fatalf("connect view: granted=%v ports=%v", granted, ports)
	}

	// One unrestricted grant (port 0) covers any port for its direction only.
	grants["chat"] = append(grants["chat"], hitl.LocalPort{AnyPort: true, Listen: true})
	if granted, ports := listenRT.SessionPortsForProject("chat", ""); !granted || ports != nil {
		t.Fatalf("unnarrowed listen grant: granted=%v ports=%v", granted, ports)
	}
	if granted, ports := connectRT.SessionPortsForProject("chat", ""); !granted || len(ports) != 1 || ports[0] != 9000 {
		t.Fatalf("unnarrowed listen leaked into connect: granted=%v ports=%v", granted, ports)
	}

	// Other session trees are untouched.
	if granted, _ := listenRT.SessionPortsForProject("other", ""); granted {
		t.Fatal("grant leaked across session trees")
	}
}

func TestPortGrantRuntimeGuards(t *testing.T) {
	t.Parallel()
	rt := NewSandboxPortGrantRuntime()
	key := mustAskKey(t, PortAskKey, PortGrantKey([]uint16{8000}))

	action, _ := rt.Begin("chat", key, "call1")
	if action != SandboxAskMint {
		t.Fatalf("first ask should mint, got %v", action)
	}
	rt.RegisterPending("chat", key, "cp1")
	if action, id := rt.Begin("chat", key, "call2"); action != SandboxAskJoin || id != "cp1" {
		t.Fatalf("concurrent ask should join cp1, got %v %q", action, id)
	}
	rt.FinishCheckpoint("chat", key, "cp1")
	if action, _ := rt.Begin("chat", key, "call3"); action != SandboxAskMint {
		t.Fatalf("settled key should mint, got %v", action)
	}
	if action, _ := rt.Begin("chat", key, "call4"); action != SandboxAskMint {
		t.Fatalf("cleared deny-set should mint, got %v", action)
	}
	if action, _ := rt.Begin("chat", key, "call4"); action != SandboxAskSkipToolCall {
		t.Fatalf("duplicate tool call should skip, got %v", action)
	}
}

func TestPortGrantKey(t *testing.T) {
	t.Parallel()
	if got := PortGrantKey(nil); got != "any" {
		t.Fatalf("nil ports key %q", got)
	}
	if got := PortGrantKey([]uint16{9000, 8000}); got != "8000,9000" {
		t.Fatalf("sorted key %q", got)
	}
}
