package oarproducers

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// NativeHTTPAvailable reports whether this recipient can invoke curl through command.
func NativeHTTPAvailable(auth hoststate.TurnAuthority) bool {
	return slices.Contains(auth.Offered, "command") && auth.Reader.Held()[toolcontract.ReachCommandNetworkEgress]
}

// GuestHTTPAvailable requires the bundled runtime on the same command surface.
func GuestHTTPAvailable(auth hoststate.TurnAuthority) bool {
	return NativeHTTPAvailable(auth) && auth.Reader.CommandPythonOffer().BundledAvailable
}

// RejectObservation sends the event through the same block-plane entry as its owner.
// Native curl binds http_request beneath command. Python reports its own guest facts.
func RejectObservation(ctx context.Context, bp *toolfeedback.BlockPlane, tool, profile, sessionID string, args map[string]any, reject *toolrejection.ToolReject) error {
	guest, _ := reject.Data["python_guest"].(bool)
	if reject.Code != "HTTP_REQUEST_FAILED" || tool != "command" || guest {
		return bp.RejectObservation(ctx, tool, profile, args, reject)
	}
	contract, ok := toolcontract.Lookup("http_request")
	if !ok {
		return fmt.Errorf("missing http_request contract")
	}
	def, err := toolcontract.ToolOperation("http_request", json.RawMessage(`{"type":"object"}`), contract)
	if err != nil {
		return err
	}
	const submitted = "curl https://example.com"
	inv := toolcontract.OperationInvocation{
		Kind: toolcontract.ProgramChildInvocation, ActorID: profile, SessionID: sessionID,
		Identity:      toolcontract.ExecutionIdentity{ProgramID: "program", NodeID: "node", ExecutionID: "http-child"},
		Scope:         toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope},
		CatalogDigest: toolcontract.LanguageCatalogDigest(), SourceUnitID: "submitted",
		Span: toolcontract.SourceSpan{EndByte: len(submitted), Line: 1, Column: 1},
	}
	command := def.Facts().Commands[0]
	mode := ""
	if len(command.Effects) > 0 {
		mode = command.Effects[0].Mode
	}
	bound, err := toolcontract.BindOperation(def, inv, "curl", mode, nil)
	if err != nil {
		return err
	}
	return bp.RejectNativeObservation(ctx, tool, profile, map[string]any{"command": submitted}, bound, reject)
}
