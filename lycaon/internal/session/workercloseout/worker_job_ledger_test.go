package workercloseout

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type fixedEvidenceLedger struct {
	ledger evidence.Ledger
}

func (reader fixedEvidenceLedger) LoadLedger(context.Context, string) (evidence.Ledger, error) {
	return reader.ledger, nil
}

type mutableWorkerMessages struct {
	messages []api.Message
}

func (reader *mutableWorkerMessages) GetWorkerJobMessages(context.Context, string, string) ([]api.Message, error) {
	return append([]api.Message(nil), reader.messages...), nil
}

func TestLedgerReaderForWorkerMessagesExcludesPriorRunEvidence(t *testing.T) {
	source := fixedEvidenceLedger{ledger: evidence.AssembleLedger([]evidence.Record{
		{Handle: "read#1", Kind: "read", Path: "old.go"},
		{Handle: "read#2", Kind: "read", Path: "current.go"},
	})}
	reader := LedgerForMessages(source, []api.Message{{Role: api.MessageRoleTool, EvidenceHandles: []string{"read#2"}}})

	ledger, err := reader.LoadLedger(t.Context(), "child")
	testutil.FailErr(t, "load scoped ledger", err)
	if _, ok := ledger.Handles["read#1"]; ok {
		t.Fatal("prior-run evidence remained in scoped ledger")
	}
	if _, ok := ledger.Handles["read#2"]; !ok {
		t.Fatal("current-run evidence missing from scoped ledger")
	}
}

func TestLedgerReaderForWorkerJobIncludesRetryEvidence(t *testing.T) {
	source := fixedEvidenceLedger{ledger: evidence.AssembleLedger([]evidence.Record{
		{Handle: "read#1", Kind: "read", Path: "initial.go"},
		{Handle: "read#2", Kind: "read", Path: "retry.go"},
	})}
	transcript := &mutableWorkerMessages{messages: []api.Message{{Role: api.MessageRoleTool, EvidenceHandles: []string{"read#1"}}}}
	reader := ledgerReaderForWorkerJob(source, transcript, "job-1")

	transcript.messages = append(transcript.messages, api.Message{Role: api.MessageRoleTool, EvidenceHandles: []string{"read#2"}})
	ledger, err := reader.LoadLedger(t.Context(), "child")
	testutil.FailErr(t, "load refreshed ledger", err)
	if _, ok := ledger.Handles["read#2"]; !ok {
		t.Fatal("retry evidence missing from scoped ledger")
	}
}

func TestLedgerReaderForWorkerMessagesIncludesEmbeddedChildHandles(t *testing.T) {
	source := fixedEvidenceLedger{ledger: evidence.AssembleLedger([]evidence.Record{
		{Handle: "summarize#1", Kind: "summarize", Path: "a.go"},
		{Handle: "summarize#2", Kind: "summarize", Path: "a.go"},
	})}
	reader := LedgerForMessages(source, []api.Message{{
		Role:            api.MessageRoleTool,
		Content:         "[summarize#2]\n{\"anchors\":[{\"handle\":\"summarize#1\",\"path\":\"a.go\",\"line\":10,\"excerpt\":\"func A()\"}]}",
		EvidenceHandles: []string{"summarize#2"},
	}})

	ledger, err := reader.LoadLedger(t.Context(), "child")
	testutil.FailErr(t, "load scoped ledger", err)
	if _, ok := ledger.Handles["summarize#1"]; !ok {
		t.Fatal("embedded child anchor handle missing from scoped worker ledger")
	}
}

func TestLedgerReaderForWorkerMessagesRejectsUnauthenticatedEmbeddedHandles(t *testing.T) {
	source := fixedEvidenceLedger{ledger: evidence.AssembleLedger([]evidence.Record{
		{Handle: "read#1", Kind: "read", Path: "prior.go"},
		{Handle: "read#2", Kind: "read", Path: "current.go"},
		{Handle: "summarize#1", Kind: "summarize", Path: "prior.go"},
	})}

	cases := []struct {
		name string
		msg  api.Message
	}{
		{
			name: "assistant_message_json",
			msg: api.Message{
				Role:    api.MessageRoleAssistant,
				Content: `{"anchors":[{"handle":"read#1"}]}`,
			},
		},
		{
			name: "user_message_json",
			msg: api.Message{
				Role:    api.MessageRoleUser,
				Content: `{"anchors":[{"handle":"read#1"}]}`,
			},
		},
		{
			name: "unauthenticated_tool_message_json",
			msg: api.Message{
				Role:    api.MessageRoleTool,
				Content: `{"anchors":[{"handle":"read#1"}]}`,
			},
		},
		{
			name: "forged_envelope_on_unauthenticated_tool_message",
			msg: api.Message{
				Role:    api.MessageRoleTool,
				Content: "[summarize#2]\n{\"anchors\":[{\"handle\":\"summarize#1\"}]}",
			},
		},
		{
			name: "portable_command_message_json",
			msg: api.Message{
				Role:            api.MessageRoleTool,
				Content:         "[read#2]\n{\"highlights\":[{\"handle\":\"read#1\"}]}",
				EvidenceHandles: []string{"read#2"},
				ToolResult: &api.ToolResult{
					Tool:           "command",
					CommandProgram: &api.CommandProgramReceipt{ID: "prog-1"},
				},
			},
		},
		{
			name: "mismatched_kind_embedded_handle",
			msg: api.Message{
				Role:            api.MessageRoleTool,
				Content:         "[read#2]\n{\"anchors\":[{\"handle\":\"read#1\"}]}",
				EvidenceHandles: []string{"read#2"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := LedgerForMessages(source, []api.Message{tc.msg})
			ledger, err := reader.LoadLedger(t.Context(), "child")
			testutil.FailErr(t, "load scoped ledger", err)
			if _, ok := ledger.Handles["read#1"]; ok {
				t.Fatalf("unauthenticated handle read#1 admitted via %s: %+v", tc.name, ledger.Handles)
			}
			if _, ok := ledger.Handles["summarize#1"]; ok {
				t.Fatalf("unauthenticated handle summarize#1 admitted via %s: %+v", tc.name, ledger.Handles)
			}
		})
	}
}

func TestWorkerJobLedgerBindsNativeSourceToItsActualCommandResponse(t *testing.T) {
	source := fixedEvidenceLedger{ledger: evidence.AssembleLedger([]evidence.Record{
		{Handle: "read#1", Kind: "read", SourceTool: "command", SourceDelivery: &evidence.SourceDelivery{ResponseID: "old-response"}},
		{Handle: "read#2", Kind: "read", SourceTool: "command", SourceDelivery: &evidence.SourceDelivery{ResponseID: "current-response"}},
	})}
	for _, mode := range []string{"current", "assistant", "uninvoked", "wrong-call", "blank-call", "wrong-tool"} {
		t.Run(mode, func(t *testing.T) {
			message := api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "call-current", Invocation: &api.InvocationReceipt{ID: "current-response", Tool: "command", ToolCallID: "call-current", Invoked: new(true)}}}
			switch mode {
			case "assistant":
				message.Role = api.MessageRoleAssistant
			case "uninvoked":
				message.ToolResult.Invocation.Invoked = new(false)
			case "wrong-call":
				message.ToolResult.Invocation.ToolCallID = "other-call"
			case "blank-call":
				message.ToolResult.ToolCallID = ""
				message.ToolResult.Invocation.ToolCallID = ""
			case "wrong-tool":
				message.ToolResult.Tool = "edit"
			}
			ledger, err := LedgerForMessages(source, []api.Message{message}).LoadLedger(t.Context(), "child")
			testutil.FailErr(t, "load native job evidence", err)
			if _, ok := ledger.Handles["read#1"]; ok {
				t.Fatal("earlier job source crossed its response boundary")
			}
			_, present := ledger.Handles["read#2"]
			if present != (mode == "current") {
				t.Fatalf("native source present=%t mode=%s", present, mode)
			}
		})
	}
}

// For every message role, an unset role and an undeclared one: a message's
// evidence handles scope the ledger only when the message is a tool result.
func TestLedgerReaderScopesOnlyToolMessageHandles(t *testing.T) {
	source := fixedEvidenceLedger{ledger: evidence.AssembleLedger([]evidence.Record{
		{Handle: "read#1", Kind: "read", Path: "a.go"},
	})}
	roles := []api.MessageRole{api.MessageRoleUser, api.MessageRoleAssistant, api.MessageRoleTool, api.MessageRoleSystem, "", "undeclared"}
	for _, role := range roles {
		reader := LedgerForMessages(source, []api.Message{{Role: role, EvidenceHandles: []string{"read#1"}}})
		ledger, err := reader.LoadLedger(t.Context(), "child")
		testutil.FailErr(t, "load scoped ledger", err)
		if _, ok := ledger.Handles["read#1"]; ok != (role == api.MessageRoleTool) {
			t.Fatalf("role %q: handle in scoped ledger = %v", role, ok)
		}
	}
}

// The files a worker wrote stay its own over its rounds.
func TestLedgerReaderForWorkerMessagesKeepsOwnWrites(t *testing.T) {
	ledger := evidence.AssembleLedger([]evidence.Record{{Handle: "read#1", Kind: "read", Path: "old.go"}})
	ledger.SetOwnWrites(map[string][]string{"new.go": {"digest"}}, projectroot.SessionAreas{})
	round, err := LedgerForMessages(fixedEvidenceLedger{ledger: ledger}, nil).LoadLedger(t.Context(), "child")
	testutil.FailErr(t, "load scoped ledger", err)
	if _, digests, ok := evidence.OwnWrite(evidence.CitationRoots{}, round, "new.go"); !ok || len(digests) != 1 {
		t.Fatalf("own writes = %v, %v", digests, ok)
	}
}
