package page

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type stubPortInventory struct {
	table hostprocess.PortHolderTable
	err   error
}

func (s stubPortInventory) PortHolders(context.Context, string, lineage.ListenerQuery) (hostprocess.PortHolderTable, error) {
	return s.table, s.err
}

func startStubRunningProgram(t *testing.T, reg *bgprocess.Registry, sessionID, lineageID string) string {
	t.Helper()
	block := make(chan struct{})
	handle, err := reg.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID:   sessionID,
		CommandLine: "stub-server",
		History:     bgprocess.ProgramHistory{Lineages: []string{lineageID}},
		Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			select {
			case <-ctx.Done():
			case <-block:
			}
			return bgprocess.ProgramJobResult{}, nil
		},
	})
	testutil.FailErr(t, "start stub program", err)
	t.Cleanup(func() {
		close(block)
		_, _ = reg.Lifecycle.Stop(sessionID, handle, bgprocess.TerminationStoppedByAgent)
	})
	return handle
}

func TestRequireCaptureProcess_optionalWhenEmpty(t *testing.T) {
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess"}}
	if err := requireCaptureProcess(t.Context(), nil, tc, "http://127.0.0.1:1/", ""); err != nil {
		testutil.FailErr(t, "requireCaptureProcess failed", err)
	}
}

func TestRequireCaptureProcess_missingHandle(t *testing.T) {
	reg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess"}}
	err := requireCaptureProcess(t.Context(), reg, tc, "http://127.0.0.1:1/", "missing-handle")
	rej := &toolrejection.ToolReject{}
	ok := errors.As(err, &rej)
	if !ok || rej.Code != policycode.CaptureProcessNotRunning {
		t.Fatalf("got %#v", err)
	}
}

type pageListenerToolCase struct {
	name    string
	handler tools.ToolHandler
	args    func(url string) map[string]any
}

func makePageListenerToolCases(reg *bgprocess.Registry, pages *pagesession.Registry, handle string) []pageListenerToolCase {
	return []pageListenerToolCase{
		{
			name:    "capture_page",
			handler: CaptureHandler(nil, reg, nil),
			args: func(url string) map[string]any {
				return map[string]any{"url": url, "process_handle": handle}
			},
		},
		{
			name:    "page_open",
			handler: OpenHandler(nil, pages, reg, nil),
			args: func(url string) map[string]any {
				return map[string]any{"url": url, "process_handle": handle}
			},
		},
		{
			name:    "measure_page",
			handler: MeasureHandler(nil, pages, reg),
			args: func(url string) map[string]any {
				return map[string]any{"url": url, "process_handle": handle, "selectors": []string{"body"}}
			},
		},
	}
}

func TestPageToolsVerifyLineageListeners(t *testing.T) {
	reg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(t.Context()) })
	pages := pagesession.NewRegistry(pagesession.DefaultConfig())
	t.Cleanup(func() { pages.Close(t.Context()) })
	handle := startStubRunningProgram(t, reg, "sess", "lin-ours")

	ours := &hostprocess.CapturedProcess{
		Process: hostprocess.Process{PID: 1001, Owned: true},
		Launch:  "lin-ours",
	}
	foreign := &hostprocess.CapturedProcess{
		Process: hostprocess.Process{PID: 2002, Name: "secret-ssh-tunnel", Owned: false},
	}

	orig := defaultPortInventory
	t.Cleanup(func() { defaultPortInventory = orig })
	toolCases := makePageListenerToolCases(reg, pages, handle)

	t.Run("foreign on ipv4 ours on ipv6 refuses without leaking foreign details", func(t *testing.T) {
		defaultPortInventory = func() hostprocess.PortInventory {
			return stubPortInventory{table: hostprocess.PortHolderTable{
				Complete: true,
				Holders: []hostprocess.PortHolder{
					{Socket: hostprocess.ListeningSocket{Protocol: lineage.ProtocolTCP, Address: netip.MustParseAddr("127.0.0.1"), Port: 8090}, Process: foreign},
					{Socket: hostprocess.ListeningSocket{Protocol: lineage.ProtocolTCP, Address: netip.MustParseAddr("::1"), Port: 8090, IPv6Only: true}, Process: ours},
				},
			}}
		}
		for _, tool := range toolCases {
			t.Run(tool.name, func(t *testing.T) {
				tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess"}}
				tc.Local.LoopbackConnectGranted, tc.Local.LoopbackConnectPorts = true, []uint16{8090}
				_, err := tool.handler(t.Context(), tool.args("http://localhost:8090/"), tc)
				var rej *toolrejection.ToolReject
				if !errors.As(err, &rej) || rej.Code != policycode.CaptureProcessPortConflict {
					t.Fatalf("got %v, want %s", err, policycode.CaptureProcessPortConflict)
				}
				if rej.Data["port"] != "8090" || rej.Data["holder_kind"] != string(hostprocess.HolderForeignProcess) {
					t.Fatalf("unexpected conflict data: %+v", rej.Data)
				}
				if rej.Data["answer_addresses"] != "[::1]" {
					t.Fatalf("expected answer_addresses=[::1] for first way out, got %+v", rej.Data)
				}
				for k, v := range rej.Data {
					if s, ok := v.(string); ok && (s == "secret-ssh-tunnel" || s == "2002") {
						t.Fatalf("foreign process detail leaked in %s=%q", k, s)
					}
				}
			})
		}
	})

	t.Run("unreadable listener notes warning and proceeds without refusal", func(t *testing.T) {
		defaultPortInventory = func() hostprocess.PortInventory {
			return stubPortInventory{err: errors.New("kernel table unreadable")}
		}
		for _, tool := range toolCases {
			t.Run(tool.name, func(t *testing.T) {
				out := &tools.ToolInvocationOut{}
				tc := tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: "sess"},
					Effects:  tools.InvocationEffects{Out: out},
				}
				tc.Local.LoopbackConnectGranted, tc.Local.LoopbackConnectPorts = true, []uint16{8090}
				_, err := tool.handler(t.Context(), tool.args("http://127.0.0.1:8090/"), tc)
				var rej *toolrejection.ToolReject
				if !errors.As(err, &rej) || rej.Code != policycode.BrowserUnavailable {
					t.Fatalf("got %v, want %s (proceeding past unreadable listener)", err, policycode.BrowserUnavailable)
				}
				if !out.Facts.HasCode(policycode.CaptureListenerUnreadable) {
					t.Fatalf("expected %s feedback on ToolInvocationOut, got %+v", policycode.CaptureListenerUnreadable, out.Facts.Codes)
				}
			})
		}
	})
}

func TestPageToolsUnreadableAndExternalHolders(t *testing.T) {
	reg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(t.Context()) })
	pages := pagesession.NewRegistry(pagesession.DefaultConfig())
	t.Cleanup(func() { pages.Close(t.Context()) })
	handle := startStubRunningProgram(t, reg, "sess", "lin-ours")

	ours := &hostprocess.CapturedProcess{
		Process: hostprocess.Process{PID: 1001, Owned: true},
		Launch:  "lin-ours",
	}
	foreign := &hostprocess.CapturedProcess{
		Process: hostprocess.Process{PID: 2002, Name: "secret-ssh-tunnel", Owned: false},
	}

	orig := defaultPortInventory
	t.Cleanup(func() { defaultPortInventory = orig })
	toolCases := makePageListenerToolCases(reg, pages, handle)

	t.Run("external service holds port while ours listens nowhere omits owned_addresses", func(t *testing.T) {
		defaultPortInventory = func() hostprocess.PortInventory {
			return stubPortInventory{table: hostprocess.PortHolderTable{
				Complete: true,
				Holders: []hostprocess.PortHolder{
					{Socket: hostprocess.ListeningSocket{Protocol: lineage.ProtocolTCP, Address: netip.MustParseAddr("127.0.0.1"), Port: 8090}, Process: foreign},
				},
			}}
		}
		for _, tool := range toolCases {
			t.Run(tool.name, func(t *testing.T) {
				tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess"}}
				tc.Local.LoopbackConnectGranted, tc.Local.LoopbackConnectPorts = true, []uint16{8090}
				_, err := tool.handler(t.Context(), tool.args("http://127.0.0.1:8090/"), tc)
				var rej *toolrejection.ToolReject
				if !errors.As(err, &rej) || rej.Code != policycode.CaptureProcessPortConflict {
					t.Fatalf("got %v, want %s", err, policycode.CaptureProcessPortConflict)
				}
				if _, hasOwned := rej.Data["owned_addresses"]; hasOwned {
					t.Fatalf("expected no owned_addresses when ours listens nowhere, got %+v", rej.Data)
				}
				if _, hasAnswer := rej.Data["answer_addresses"]; hasAnswer {
					t.Fatalf("expected no answer_addresses when ours listens nowhere, got %+v", rej.Data)
				}
			})
		}
	})

	t.Run("unreadable lower-specificity holder beside exact ours proceeds with notice", func(t *testing.T) {
		defaultPortInventory = func() hostprocess.PortInventory {
			return stubPortInventory{table: hostprocess.PortHolderTable{
				Complete: true,
				Holders: []hostprocess.PortHolder{
					{Socket: hostprocess.ListeningSocket{Protocol: lineage.ProtocolTCP, Address: netip.MustParseAddr("0.0.0.0"), Port: 5000}, Process: nil},
					{Socket: hostprocess.ListeningSocket{Protocol: lineage.ProtocolTCP, Address: netip.MustParseAddr("127.0.0.1"), Port: 5000}, Process: ours},
				},
			}}
		}
		for _, tool := range toolCases {
			t.Run(tool.name, func(t *testing.T) {
				out := &tools.ToolInvocationOut{}
				tc := tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: "sess"},
					Effects:  tools.InvocationEffects{Out: out},
				}
				tc.Local.LoopbackConnectGranted, tc.Local.LoopbackConnectPorts = true, []uint16{5000}
				_, err := tool.handler(t.Context(), tool.args("http://127.0.0.1:5000/"), tc)
				var rej *toolrejection.ToolReject
				if !errors.As(err, &rej) || rej.Code != policycode.BrowserUnavailable {
					t.Fatalf("got %v, want %s (proceeding past shadowed unreadable holder)", err, policycode.BrowserUnavailable)
				}
				if !out.Facts.HasCode(policycode.CaptureListenerUnreadable) {
					t.Fatalf("expected %s notice on ToolInvocationOut, got %+v", policycode.CaptureListenerUnreadable, out.Facts.Codes)
				}
			})
		}
	})

	t.Run("unreadable higher-specificity holder beside ours refuses", func(t *testing.T) {
		defaultPortInventory = func() hostprocess.PortInventory {
			return stubPortInventory{table: hostprocess.PortHolderTable{
				Complete: true,
				Holders: []hostprocess.PortHolder{
					{Socket: hostprocess.ListeningSocket{Protocol: lineage.ProtocolTCP, Address: netip.MustParseAddr("127.0.0.1"), Port: 5000}, Process: nil},
					{Socket: hostprocess.ListeningSocket{Protocol: lineage.ProtocolTCP, Address: netip.MustParseAddr("0.0.0.0"), Port: 5000}, Process: ours},
				},
			}}
		}
		for _, tool := range toolCases {
			t.Run(tool.name, func(t *testing.T) {
				tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess"}}
				tc.Local.LoopbackConnectGranted, tc.Local.LoopbackConnectPorts = true, []uint16{5000}
				_, err := tool.handler(t.Context(), tool.args("http://127.0.0.1:5000/"), tc)
				var rej *toolrejection.ToolReject
				if !errors.As(err, &rej) || rej.Code != policycode.CaptureProcessPortConflict {
					t.Fatalf("got %v, want %s", err, policycode.CaptureProcessPortConflict)
				}
				if rej.Data["holder_unreadable"] != true {
					t.Fatalf("expected holder_unreadable=true, got %+v", rej.Data)
				}
			})
		}
	})
}
