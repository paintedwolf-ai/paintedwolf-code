package nativegen

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/modelstore"
)

type ReadinessState string
type RecoveryAction string

type Readiness struct {
	State         ReadinessState
	Action        RecoveryAction
	Detail        string
	Revision      string
	ContextTokens int
	process       *rpcProcess
}

// Availability carries startup facts when no runtime could be allocated.
type Availability struct {
	OfflineInstaller bool
	OfflineTier      string
	Store            *modelstore.Store
	Runtime          *Runtime
	Initial          Readiness
}

// Readiness does not wait for inference or read model payloads.
func (p *Runtime) Readiness() Readiness {
	if p == nil {
		return Readiness{State: "unavailable", Action: "reinstall"}
	}
	if p.lifetime.Err() != nil {
		return Readiness{State: "stopped", Action: "none"}
	}
	current := p.readiness.Load()
	if current == nil {
		return Readiness{State: "idle", Action: "retry"}
	}
	result := *current
	if result.process != nil {
		select {
		case <-result.process.done:
			if err := result.process.exitErr; errors.Is(err, modelstore.ErrInterruptedMLXRuntime) {
				return Readiness{State: "repair_required", Action: "repair", Detail: err.Error(), Revision: result.Revision}
			}
			return Readiness{State: "idle", Action: "retry"}
		default:
		}
	}
	return result
}

func (p *Runtime) publishReadiness(state ReadinessState, action RecoveryAction) {
	p.readiness.Store(&Readiness{State: state, Action: action})
}

func (p *Runtime) settleReadiness(err error) {
	if err == nil && p.loaded != nil {
		p.readiness.Store(&Readiness{
			State: "ready", Action: "none", Revision: p.loaded.process.lease.Manifest.Revision,
			ContextTokens: p.ContextWindow(), process: p.loaded.process,
		})
		return
	}
	result := Readiness{State: "unavailable", Action: "retry"}
	if err != nil {
		result.Detail = err.Error()
	}
	switch {
	case errors.Is(err, modelstore.ErrInterruptedMLXRuntime):
		result.State, result.Action = "repair_required", "repair"
	case errors.Is(err, ErrMemoryProbe):
		result.State = "unavailable"
	case errors.Is(err, inference.ErrCapacity):
		result.State = "insufficient_memory"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		result.State = "idle"
	case p.config.ModelStore != nil:
		selection, readErr := p.config.ModelStore.Selection()
		if readErr != nil || selection.Model == "" {
			break
		}
		status := p.config.ModelStore.Status(selection.Model, p.config.Backend)
		if status.State != modelstore.StateReady {
			result.State, result.Action = "repair_required", "repair"
			if p.seedModel() != selection.Model {
				result.Action = "retry"
			}
		}
	}
	p.readiness.Store(&result)
}

func (p *Runtime) ReportSelectionError(err error) {
	if errors.Is(err, inference.ErrCapacity) || errors.Is(err, modelstore.ErrInterruptedMLXRuntime) {
		p.settleReadiness(err)
		return
	}
	p.readiness.Store(&Readiness{State: "unavailable", Action: "retry", Detail: err.Error()})
}
