package nativegen

import (
	"context"
	"errors"
	"log/slog"
)

func headroomRefusal(phase, reason string, available, required uint64, underWarning bool) *liveLoadError {
	level := "normal"
	if underWarning {
		level = "warning"
	}
	return &liveLoadError{phase: phase, reason: reason, available: &available, required: required, pressure: level}
}

func withMemoryWindow(err error, window int) error {
	var capacity *liveLoadError
	if errors.As(err, &capacity) {
		capacity.window = window
	}
	return err
}

func atMemoryPhase(err error, phase string, required uint64) error {
	var capacity *liveLoadError
	if errors.As(err, &capacity) {
		capacity.phase = phase
		capacity.required = max(capacity.required, required)
	}
	return err
}

// Record the sample that refused allocation, before waiting changes the machine.
func (a *requestAdmission) logWait(ctx context.Context, p *Runtime, need *liveLoadError, reason error, warning *warningEnvelope) {
	key := need.phase + "/" + reason.Error()
	if a.lastWait == key {
		return
	}
	a.lastWait = key
	fields := []slog.Attr{
		slog.String("model", a.selection.Model), slog.String("revision", a.selection.Revision),
		slog.String("phase", need.phase), slog.String("reason", reason.Error()),
		slog.Bool("qualified_warning", warning != nil), slog.Int("output_allowance", a.maximum),
		slog.Uint64("host_capacity_bytes", p.config.HostMemory.Snapshot().CapacityBytes),
		slog.Uint64("device_capacity_bytes", p.config.DeviceMemory.Snapshot().CapacityBytes),
	}
	if a.prepared != nil {
		input := a.prepared.measurement.InputTokens
		minimum := input + a.maximum
		fields = append(fields, slog.Int("input_count", input), slog.Int("minimum_context", minimum))
	}
	if need.window > 0 {
		fields = append(fields, slog.Int("request_window", need.window))
	}
	if need.available != nil {
		fields = append(fields, slog.Uint64("available_after_margin_bytes", *need.available))
	}
	if need.required > 0 {
		fields = append(fields, slog.Uint64("required_incremental_bytes", need.required))
	}
	if need.pressure != "" {
		fields = append(fields, slog.String("pressure", need.pressure))
	}
	slog.LogAttrs(ctx, slog.LevelInfo, "native generation waiting for memory", fields...)
}
