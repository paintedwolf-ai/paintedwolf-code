package toolhost

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/curl"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// RegisterHTTP binds the HTTP owner that serves command requests.
func (r *Runtime) RegisterHTTP(deps httpaction.Deps) error {
	if r == nil || deps.Boundary == nil {
		return fmt.Errorf("HTTP registration requires a host and a sandbox boundary")
	}
	if r.Commands != nil {
		if r.Commands.pythonRunner != nil {
			if err := r.Commands.pythonRunner.registerHTTP(deps); err != nil {
				return err
			}
		}
		r.Commands.owners.http = deps
	}
	return nil
}

func (t programOwnerTools) httpOperation(mutations *mutation.Owners) (command.NativeOperation, error) {
	if t.http.Boundary == nil {
		return command.NativeOperation{}, nil
	}
	owner, err := curl.NewOwners(t.http, mutations)
	if err != nil {
		return command.NativeOperation{}, err
	}
	// curl's unsupported forms refuse rather than run an installed curl
	// outside the http_request owner.
	return command.NativeOperation{Tool: owner.Operation(), ClosedForms: true, SecretSlots: owner.SecretSlots(), SelectMode: func(_ context.Context, argv commandprogram.Fields) (string, bool) {
		return owner.SelectMode(argv)
	}, Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
		prepared, err := owner.Prepare(mutation.Program{Paths: frame}, request)
		if err != nil {
			return command.NativePrepared{}, err
		}
		return command.NativePrepared{Mode: prepared.Mode, Review: prepared.Review, LoopbackPorts: prepared.LoopbackPorts, Invoke: prepared.InvokeOwner}, nil
	}}, nil
}
